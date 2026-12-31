package relay

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/mdelapenya/olympus/internal/wake"
)

const maxDelivery = 25 << 20

var (
	guidRE  = regexp.MustCompile(`^[a-f0-9]{8}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{4}-[a-f0-9]{12}$`)
	eventRE = regexp.MustCompile(`^[a-z][a-z0-9_]{0,127}$`)
)

// Fixed windows bound work without accumulating state for untrusted IDs.
type window struct {
	mu    sync.Mutex
	start time.Time
	used  int
}

func (w *window) allow(n int) bool {
	w.mu.Lock()
	defer w.mu.Unlock()
	if time.Since(w.start) >= time.Minute {
		w.start = time.Now()
		w.used = 0
	}
	if w.used >= n {
		return false
	}
	w.used++
	return true
}

func mac(key, body []byte) (digest [32]byte) {
	h := hmac.New(sha256.New, key)
	h.Write(body)
	h.Sum(digest[:0])
	return
}

func single(r *http.Request, k string) string {
	values := r.Header.Values(k)
	if len(values) != 1 {
		return ""
	}
	return values[0]
}

func (s *Server) webhookRequest(w http.ResponseWriter, r *http.Request) {
	w.WriteHeader(s.ingress(w, r))
}

func (s *Server) ingress(w http.ResponseWriter, r *http.Request) int {
	ctx := r.Context()
	observer, ok := strings.CutPrefix(r.URL.Path, "/github/")
	keys := s.secrets[observer]
	if !ok || len(keys) == 0 || r.URL.EscapedPath() != r.URL.Path {
		return 404
	}
	if r.Method != "POST" {
		return 405
	}
	if !s.global.allow(1200) {
		return 429
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return 429
	}
	event := single(r, "X-GitHub-Event")
	guid := strings.ToLower(single(r, "X-GitHub-Delivery"))
	if !eventRE.MatchString(event) || !guidRE.MatchString(guid) || len(r.Header.Values("Content-Encoding")) != 0 || len(r.Header.Values("X-Hub-Signature-256")) > 1 {
		return 400
	}
	sig, ok := strings.CutPrefix(single(r, "X-Hub-Signature-256"), "sha256=")
	if !ok || len(sig) != 64 {
		return 401
	}
	supplied, err := hex.DecodeString(sig)
	if err != nil {
		return 401
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxDelivery))
	var tooBig *http.MaxBytesError
	if errors.As(err, &tooBig) {
		return 413
	}
	if err != nil {
		return 400
	}
	valid := false
	for _, key := range keys {
		digest := mac(key, body)
		valid = hmac.Equal(digest[:], supplied) || valid
	}
	if !valid {
		return 401
	}

	obj := object(body)
	if len(obj) == 0 {
		return 400
	}
	switch event {
	case "ping":
		var zen string
		if json.Unmarshal(obj["zen"], &zen) != nil || strings.TrimSpace(zen) == "" {
			return 400
		}
		return 204
	case "issues", "issue_comment", "pull_request", "pull_request_review", "pull_request_review_comment":
	default:
		log.Print("ignored webhook")
		return 204
	}
	k, ok := target(observer, event, obj)
	if !ok {
		return 400
	}
	destinations := s.destinations[route{observer, k.InstallationID, k.RepositoryID}]
	if len(destinations) == 0 {
		log.Print("webhook route missing")
		return 503
	}
	if !s.limits[installation{observer, k.InstallationID}].allow(600) {
		return 429
	}
	d := wake.Delivery{Key: k, GUID: guid, Digest: mac(s.digest, body), Hosts: destinations}
	if ctx.Err() != nil {
		return 503
	}
	err = s.store.Accept(ctx, d)
	if errors.Is(err, wake.ErrConflict) {
		log.Print("webhook receipt conflict")
		return 409
	}
	if err != nil {
		return 503
	}
	s.mu.Lock()
	close(s.changed)
	s.changed = make(chan struct{})
	s.mu.Unlock()
	return 202
}

type fields map[string]json.RawMessage

// Inspect only routing objects. GitHub may add unrelated fields. Duplicate
// names and case variants must never combine two objects into one route.
func object(raw []byte) fields {
	if !utf8.Valid(raw) || !json.Valid(raw) {
		return nil
	}
	d := json.NewDecoder(bytes.NewReader(raw))
	if t, _ := d.Token(); t != json.Delim('{') {
		return nil
	}
	m := fields{}
	for d.More() {
		t, err := d.Token()
		name, ok := t.(string)
		if err != nil || !ok || len(m) >= 1024 || m[name] != nil || strings.ToLower(name) != name {
			return nil
		}
		var v json.RawMessage
		if d.Decode(&v) != nil {
			return nil
		}
		m[name] = v
	}
	return m
}

func target(observer, event string, o fields) (wake.Key, bool) {
	k := wake.Key{Observer: observer}
	var action string
	if json.Unmarshal(o["action"], &action) != nil || strings.TrimSpace(action) == "" ||
		json.Unmarshal(object(o["installation"])["id"], &k.InstallationID) != nil || k.InstallationID <= 0 ||
		json.Unmarshal(object(o["repository"])["id"], &k.RepositoryID) != nil || k.RepositoryID <= 0 {
		return k, false
	}
	var item fields
	switch event {
	case "issues", "issue_comment":
		item = object(o["issue"])
		if o["pull_request"] != nil {
			return k, false
		}
		k.Kind = wake.Issue
		if link := item["pull_request"]; link != nil {
			if event != "issue_comment" || object(link) == nil {
				return k, false
			}
			k.Kind = wake.PR
		}
	case "pull_request", "pull_request_review", "pull_request_review_comment":
		item = object(o["pull_request"])
		if o["issue"] != nil {
			return k, false
		}
		// A fork's head repository may differ. Only the base is authoritative.
		if base := item["base"]; base != nil {
			var id int64
			if json.Unmarshal(object(object(base)["repo"])["id"], &id) != nil || id != k.RepositoryID {
				return k, false
			}
		}
		k.Kind = wake.PR
	default:
		return k, false
	}
	comment := event == "issue_comment" || event == "pull_request_review_comment"
	review := event == "pull_request_review"
	if comment != (o["comment"] != nil) || review != (o["review"] != nil) ||
		comment && object(o["comment"]) == nil || review && object(o["review"]) == nil {
		return k, false
	}
	if json.Unmarshal(item["number"], &k.Number) != nil || k.Number <= 0 {
		return k, false
	}
	if raw := o["number"]; raw != nil {
		var number int
		if json.Unmarshal(raw, &number) != nil || number != k.Number {
			return k, false
		}
	}
	return k, true
}
