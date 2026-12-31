package supervisor

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/wake"
)

type e2eForge struct {
	mu             sync.Mutex
	revision       map[string]string
	stalled        map[string]bool
	removed        map[string]bool
	reads          map[string]int
	text           map[string]string
	reviews        map[string][]feedback
	starts         []string
	threadStarts   []string
	posts          int
	hideSlack      bool
	advanceOnStart map[string]string
	commentsOnly   map[string]bool
}

func newE2EForge() *e2eForge {
	return &e2eForge{
		revision: map[string]string{"sample/service": head, e2eSecondary: head},
		stalled:  map[string]bool{}, removed: map[string]bool{}, reads: map[string]int{},
		text: map[string]string{
			"102.1":       "<@U2> Could you review the changes in https://github.com/sample/service/pull/31 when you have a moment?",
			"103.1":       "<@U2> Please review https://github.com/sample/secondary/pull/31",
			e2eOrdinaryTS: "<@U2> How is your morning going?",
			"105.1":       "<@U2> Please review this when you can",
			"106.1":       "<@U2> Please review #31 and #32",
		},
		reviews:        map[string][]feedback{},
		advanceOnStart: map[string]string{},
		commentsOnly:   map[string]bool{},
	}
}

func (f *e2eForge) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r.URL.Path == "/start" {
		raw, err := io.ReadAll(io.LimitReader(r.Body, 512))
		path := string(raw)
		if err == nil && filepath.Dir(path) == filepath.Join(e2eReviewRoot, "threads") {
			f.threadStarts = append(f.threadStarts, path)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		repo := "sample/service"
		if strings.Contains(path, "/sample/secondary/") {
			repo = e2eSecondary
		}
		if err != nil || filepath.Base(path) != "pr-31-"+f.revision[repo] {
			http.Error(w, "unexpected checkout", 400)
			return
		}
		f.starts = append(f.starts, repo+"@"+f.revision[repo])
		if next := f.advanceOnStart[repo]; next != "" {
			// A synthetic reviewer contributes through its enrolled guest.
			// The provider exposes the new head without a per-attempt receipt.
			f.revision[repo], f.hideSlack = next, true
			delete(f.advanceOnStart, repo)
			w.WriteHeader(204)
			return
		}
		review := feedback{ID: int64(len(f.starts)), Commit: f.revision[repo], Submitted: time.Now().UTC(), State: "APPROVED"}
		if f.commentsOnly[repo] {
			review.State = "COMMENTED"
		}
		review.User.Login = "reader"
		f.reviews[repo] = append(f.reviews[repo], review)
		w.WriteHeader(204)
		return
	}
	var req providerRequest
	if r.URL.Path != "/provider" || json.NewDecoder(r.Body).Decode(&req) != nil {
		http.Error(w, "unexpected bridge", 400)
		return
	}
	u, err := url.Parse(req.URL)
	if err != nil || u.Host != "slack.com" && u.Host != "api.github.com" {
		http.Error(w, "unexpected provider", 400)
		return
	}
	f.reads[u.Path]++
	status, body := f.response(req, u)
	raw, err := json.Marshal(body)
	if err != nil {
		http.Error(w, "bad fixture response", 500)
		return
	}
	_ = json.NewEncoder(w).Encode(providerResponse{Status: status, Body: raw, Remaining: "1000"})
}

func (f *e2eForge) response(req providerRequest, u *url.URL) (int, any) {
	var body any
	switch u.Path {
	case "/api/auth.test":
		body = map[string]any{"ok": true, "team_id": "T1", "user_id": "U2"}
	case "/api/conversations.info":
		body = map[string]any{"ok": true, "channel": map[string]any{"id": "C1", "is_member": true}}
	case "/api/conversations.history", "/api/conversations.replies":
		rows := []message{}
		for _, ts := range []string{"106.1", "105.1", e2eOrdinaryTS, "103.1", "102.1"} {
			if f.text[ts] != "" && (u.Path == "/api/conversations.history" && !f.hideSlack || u.Query().Get("ts") == ts) {
				rows = append(rows, message{Ts: ts, User: "U1", Text: f.text[ts]})
			}
		}
		body = map[string]any{"ok": true, "messages": rows}
	case "/api/chat.postMessage":
		f.posts++
		return 403, nil
	case "/graphql":
		body = map[string]any{"data": map[string]any{"viewer": map[string]string{"login": "reader"}}}
	default:
		if req.Method != "GET" || !strings.HasPrefix(u.Path, "/repos/") {
			return 404, nil
		}
		for repo, revision := range f.revision {
			route := "/repos/" + repo
			id := 10
			if repo == e2eSecondary {
				id = 11
			}
			var row remotePR
			n := 1
			row.Number, row.State, row.User.Login, row.Head.SHA, row.Base.SHA, row.ChangedFiles = 31, "open", "writer", revision, base, &n
			row.Head.Ref, row.Head.Repo.Name, row.Head.Repo.ID = "feature/review", repo, uint64(id)
			row.Body = "Reviewers: @reader"
			if f.removed[repo] {
				row.Body = "Reviewers: @other"
			}
			switch u.Path {
			case route:
				return 200, map[string]any{"id": id, "full_name": repo}
			case route + "/pulls":
				return 200, []remotePR{}
			case route + "/pulls/31":
				if f.stalled[repo] {
					return 503, nil
				}
				return 200, row
			case route + "/pulls/31/reviews":
				return 200, append([]feedback{}, f.reviews[repo]...)
			case route + "/issues/31/comments", route + "/pulls/31/comments":
				return 200, []any{}
			}
		}
		return 404, nil
	}
	return 200, body
}

func (f *e2eForge) launchLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.starts...)
}

func (f *e2eForge) threadLaunchLog() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.threadStarts...)
}

type e2eRelay struct {
	mu           sync.Mutex
	batch        wake.Batch
	changed      chan struct{}
	entered      chan wake.Batch
	allowed      chan struct{}
	interrupted  chan struct{}
	acknowledged int
	reads        int
}

func newE2ERelay() *e2eRelay {
	return &e2eRelay{changed: make(chan struct{}), entered: make(chan wake.Batch, 16), allowed: make(chan struct{}, 16), interrupted: make(chan struct{}, 1),
		batch: wake.Batch{Version: wake.Version, Epoch: strings.Repeat("a", 64), Items: []wake.Item{}}}
}

func (h *e2eRelay) offer(items ...wake.Item) wake.Batch {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.batch.Items = append([]wake.Item{}, items...)
	close(h.changed)
	h.changed = make(chan struct{})
	return h.batch
}

func (h *e2eRelay) counts() (int, int) {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reads, h.acknowledged
}

func (h *e2eRelay) serve(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == "GET" && r.URL.Path == "/v1/dirty":
		h.mu.Lock()
		h.reads++
		batch, changed := h.batch, h.changed
		h.mu.Unlock()
		if len(batch.Items) == 0 {
			select {
			case <-r.Context().Done():
				return
			case <-changed:
				h.mu.Lock()
				batch = h.batch
				h.mu.Unlock()
			case <-time.After(500 * time.Millisecond):
			}
		}
		_ = json.NewEncoder(w).Encode(batch)
	case r.Method == "POST" && r.URL.Path == "/v1/ack":
		var batch wake.Batch
		if json.NewDecoder(r.Body).Decode(&batch) != nil {
			http.Error(w, "invalid ACK", 400)
			return
		}
		select {
		case h.entered <- batch:
		case <-r.Context().Done():
			return
		}
		select {
		case <-h.allowed:
		case <-r.Context().Done():
			select {
			case h.interrupted <- struct{}{}:
			default:
			}
			return
		}
		h.mu.Lock()
		h.acknowledged++
		h.mu.Unlock()
		w.WriteHeader(204)
	default:
		http.NotFound(w, r)
	}
}

func (h *e2eRelay) incoming(t *testing.T, want wake.Batch) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
	defer cancel()
	select {
	case got := <-h.entered:
		if got.Version != want.Version || got.Epoch != want.Epoch || len(got.Items) != len(want.Items) {
			t.Fatalf("unexpected ACK %+v", got)
		}
		for i, item := range got.Items {
			target := want.Items[i]
			if item.Key != target.Key || item.Generation != target.Generation || !item.FirstPending.Equal(target.FirstPending) {
				t.Fatalf("unexpected item in ACK %+v", item)
			}
		}
	case <-ctx.Done():
		t.Fatal("relay did not receive an ACK")
	}
}

func (x *reconcileE2E) relay(h *e2eRelay, members ...string) []wake.Item {
	x.t.Helper()
	server := httptest.NewUnstartedServer(http.HandlerFunc(h.serve))
	server.TLS = &tls.Config{ClientAuth: tls.RequireAnyClientCert, MinVersion: tls.VersionTLS12}
	server.StartTLS()
	x.t.Cleanup(server.Close)
	cert := server.TLS.Certificates[0]
	key, err := x509.MarshalPKCS8PrivateKey(cert.PrivateKey)
	if err != nil {
		x.t.Fatal(err)
	}
	for name, block := range map[string]*pem.Block{
		"cert.pem": {Type: "CERTIFICATE", Bytes: cert.Certificate[0]},
		"key.pem":  {Type: "PRIVATE KEY", Bytes: key},
	} {
		if err := os.WriteFile(filepath.Join(x.root, name), pem.EncodeToMemory(block), 0600); err != nil {
			x.t.Fatal(err)
		}
	}
	c := githubConfig{Enabled: true, URL: server.URL, CA: filepath.Join(x.root, "cert.pem"), Cert: filepath.Join(x.root, "cert.pem"), Key: filepath.Join(x.root, "key.pem")}
	var items []wake.Item
	for _, repo := range []string{x.policy.Repo, e2eSecondary} {
		route := githubRoute{Observer: "offline", RepositoryID: int64(x.config.Repositories[repo].ID), InstallationID: 20,
			Repository: repo, Readers: map[string]int64{}}
		for _, handle := range members {
			if pin, ok := x.config.Members[handle].Readers[repo]; ok {
				route.Members = append(route.Members, handle)
				route.Readers[handle] = int64(pin.Installation)
			}
		}
		if len(route.Members) == 0 {
			x.t.Fatal("idle relay route", repo)
		}
		c.Routes = append(c.Routes, route)
		items = append(items, wake.Item{Key: wake.Key{Observer: route.Observer, InstallationID: route.InstallationID, RepositoryID: route.RepositoryID,
			Number: 31, Kind: wake.PR}, Generation: 1, FirstPending: time.Now().UTC()})
	}
	// A zero budget proves scheduled reconciliation remains independently
	// effective in tests using the relay only as durable intake.
	if len(members) == 1 {
		for _, id := range []int64{30, 31} {
			c.Budgets = append(c.Budgets, struct {
				Installation int64 `json:"installation_id"`
				Limit        int   `json:"requests_per_hour"`
			}{id, 1000})
		}
	}
	x.write("github-wake.json", c)
	return items
}

func e2eSubject(id uint64) assignment.Subject {
	return assignment.Subject{Kind: assignment.PR, Number: 31, Repo: assignment.RepoKey{Host: "github.com", ID: id}}
}

func (x *reconcileE2E) writeProcessGate(phase string) func() bool {
	path := filepath.Join(x.root, phase)
	return func() bool {
		raw, err := os.ReadFile(path)
		return err == nil && string(raw) == phase
	}
}

func compareE2EStarts(t *testing.T, got []string, revisions ...string) {
	t.Helper()
	if len(got) != len(revisions) {
		t.Fatalf("fixture launch count = %d, want %d (%v)", len(got), len(revisions), got)
	}
	for i, rev := range revisions {
		if got[i] != fmt.Sprintf("sample/service@%s", rev) {
			t.Fatalf("unexpected launch %v at index %d", got[i], i)
		}
	}
}
