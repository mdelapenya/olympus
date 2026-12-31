package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/wake"
)

type stub struct {
	wake.Store
	accepted []wake.Delivery
	err      error
	acked    []wake.Item
	ackHost  string
	items    []wake.Item
	reads    []string
	pending  chan struct{}
}

func (f *stub) Accept(_ context.Context, d wake.Delivery) error {
	f.accepted = append(f.accepted, d)
	return f.err
}
func (f *stub) Ack(_ context.Context, h string, items []wake.Item) error {
	f.acked = items
	f.ackHost = h
	return f.err
}
func (f *stub) Pending(_ context.Context, h, after string, n int) ([]wake.Item, string, error) {
	if n != wake.PageSize || h != "a" {
		return nil, "", errors.New("bad query")
	}
	f.reads = append(f.reads, after)
	if f.pending != nil {
		close(f.pending)
		f.pending = nil
	}
	if after != "" {
		return nil, "", f.err
	}
	return slices.Clone(f.items), "", f.err
}

func check(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func write(t *testing.T, b []byte) string {
	path := filepath.Join(t.TempDir(), "fixture")
	check(t, os.WriteFile(path, b, 0600))
	return path
}

func identity(t *testing.T, id int64) (tls.Certificate, []byte, []byte, string) {
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	check(t, err)
	c := &x509.Certificate{SerialNumber: big.NewInt(id), Subject: pkix.Name{CommonName: fmt.Sprint(id)}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour), IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)}}
	der, err := x509.CreateCertificate(rand.Reader, c, c, pub, key)
	check(t, err)
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	check(t, err)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	check(t, err)
	return cert, certPEM, keyPEM, fmt.Sprintf("%x", sha256.Sum256(der))
}

func load(t *testing.T, c config) (*Server, error) {
	b, err := json.Marshal(c)
	check(t, err)
	s, _, err := Load(write(t, b))
	return s, err
}

func fixture(t *testing.T) (*Server, *stub, config, tls.Certificate, tls.Certificate) {
	_, leaf, key, _ := identity(t, 1)
	current, ca, _, fp := identity(t, 2)
	old, oldCA, _, _ := identity(t, 3)
	routes := []route{{"sky", 1, 2}}
	c := config{DSN: "fixture", Webhook: "127.0.0.1:1234", Consumer: "127.0.0.1:1235", Cert: write(t, leaf), Key: write(t, key), CA: write(t, append(ca, oldCA...)), Digest: write(t, bytes.Repeat([]byte("d"), 32)),
		Observers: []observer{{"sky", write(t, bytes.Repeat([]byte("s"), 32)), write(t, bytes.Repeat([]byte("p"), 32))}},
		Hosts:     []*host{{"a", fp, strings.Repeat("a", 64), routes}, {"b", strings.Repeat("f", 64), strings.Repeat("b", 64), routes}}}
	s, err := load(t, c)
	check(t, err)
	f := &stub{}
	s.store = f
	return s, f, c, current, old
}

func TestRejectUnsafeBindings(t *testing.T) {
	for _, bad := range []func(*config){
		func(c *config) { c.Observers[0].Previous = c.Digest },
		func(c *config) { c.Hosts[0].Epoch = c.Hosts[1].Epoch },
		func(c *config) { c.Hosts[0].Fingerprint = c.Hosts[1].Fingerprint },
		func(c *config) { c.Hosts[0].Name = c.Hosts[1].Name },
		func(c *config) { c.Hosts[0].Routes = append(c.Hosts[0].Routes, c.Hosts[0].Routes...) },
		func(c *config) { c.Hosts[0].Routes[0].InstallationID = 0 },
		func(c *config) { c.Hosts[0].Routes[0].Observer = "unknown" },
		func(c *config) { check(t, os.Chmod(c.Key, 0644)) },
	} {
		_, _, c, _, _ := fixture(t)
		bad(&c)
		if _, err := load(t, c); err == nil {
			t.Error("accepted invalid binding")
		}
	}
}

const base = `{"action":"edited","installation":{"id":1},"repository":{"id":2},`
const issue = base + `"issue":{"number":7}}`
const guid = "adcdef01-1234-5678-abcd-000000000000"

func signed(event, body string, key []byte) *http.Request {
	r := httptest.NewRequest("POST", "/github/sky", strings.NewReader(body))
	r.Header.Set("X-GitHub-Delivery", strings.ToUpper(guid))
	r.Header.Set("X-GitHub-Event", event)
	h := hmac.New(sha256.New, key)
	h.Write([]byte(body))
	r.Header.Set("X-Hub-Signature-256", "sha256="+hex.EncodeToString(h.Sum(nil)))
	return r
}

func webhook(t *testing.T, s *Server, r *http.Request, want int) {
	t.Helper()
	w := httptest.NewRecorder()
	s.webhookRequest(w, r)
	if w.Code != want || w.Body.Len() != 0 {
		t.Fatalf("got %d want %d", w.Code, want)
	}
}

func TestEventFanout(t *testing.T) {
	s, f, _, _, _ := fixture(t)
	for _, tc := range []struct{ event, payload, kind string }{
		{"issues", issue, wake.Issue},
		{"issue_comment", base + `"issue":{"number":7},"comment":{}}`, wake.Issue},
		{"issue_comment", base + `"issue":{"number":7,"pull_request":{}},"comment":{}}`, wake.PR},
		{"pull_request", base + `"number":7,"pull_request":{"number":7}}`, wake.PR},
		{"pull_request_review", base + `"pull_request":{"number":7},"review":{}}`, wake.PR},
		{"pull_request_review_comment", base + `"pull_request":{"number":7},"comment":{}}`, wake.PR},
	} {
		f.accepted = nil
		for _, key := range s.secrets["sky"] {
			webhook(t, s, signed(tc.event, tc.payload, key), 202)
		}
		if len(f.accepted) != 2 {
			t.Fatal(tc.event)
		}
		d := f.accepted[0]
		if d.Key != (wake.Key{Observer: "sky", InstallationID: 1, RepositoryID: 2, Kind: tc.kind, Number: 7}) || d.GUID != guid || !slices.Equal(d.Hosts, []string{"a", "b"}) || d.Digest != f.accepted[1].Digest || d.Digest != mac(s.digest, []byte(tc.payload)) {
			t.Fatal(tc.event)
		}
	}
}

func TestIngressRejectionsAndRetry(t *testing.T) {
	s, f, _, _, _ := fixture(t)
	key := s.secrets["sky"][0]
	for _, tc := range []struct {
		event, payload string
		code           int
	}{
		{"ping", `{"zen":"ok"}`, 204}, {"push", `{"ref":"main"}`, 204},
		{"ping", issue, 400},
		{"issues", "{", 400}, {"issues", base + `"issue":{"number":0}}`, 400},
		{"issues", base + `"repository":{"id":2},"issue":{"number":7}}`, 400},
		{"issues", base + `"issue":{"number":7,"pull_request":{}}}`, 400},
		{"issue_comment", issue, 400}, {"pull_request_review", issue, 400},
		{"pull_request", base + `"number":8,"pull_request":{"number":7}}`, 400},
		{"pull_request", base + `"pull_request":{"number":7,"base":{"repo":{"id":3}}}}`, 400},
		{"issues", strings.Replace(issue, "2", "3", 1), 503},
	} {
		webhook(t, s, signed(tc.event, tc.payload, key), tc.code)
	}
	r := signed("issues", issue, key)
	r.Body = io.NopCloser(strings.NewReader(issue + " "))
	webhook(t, s, r, 401)
	r = signed("issues", "{", s.digest)
	webhook(t, s, r, 401)
	for _, header := range []string{"X-GitHub-Event", "X-GitHub-Delivery", "X-Hub-Signature-256"} {
		r := signed("issues", issue, key)
		r.Header.Add(header, r.Header.Get(header))
		webhook(t, s, r, 400)
	}
	r = signed("issues", issue, key)
	r.Body = io.NopCloser(bytes.NewReader(make([]byte, maxDelivery+1)))
	webhook(t, s, r, 413)
	if len(f.accepted) != 0 {
		t.Fatal("invalid event reached store")
	}
	f.err = errors.New("uncertain commit")
	webhook(t, s, signed("issues", issue, key), 503)
	f.err = nil
	webhook(t, s, signed("issues", issue, key), 202)
	if len(f.accepted) != 2 || f.accepted[0].Digest != f.accepted[1].Digest {
		t.Fatal("unstable retry")
	}
	f.err = wake.ErrConflict
	webhook(t, s, signed("issues", issue, key), 409)
	s.limits[installation{"sky", 1}].used = 600
	webhook(t, s, signed("issues", issue, key), 429)
}
