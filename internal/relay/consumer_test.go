package relay

import (
	"bytes"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/wake"
)

func item() wake.Item {
	return wake.Item{Key: wake.Key{Observer: "sky", InstallationID: 1, RepositoryID: 2, Kind: wake.PR, Number: 7}, Generation: 3, FirstPending: time.Now()}
}

func TestMTLSAndRevocation(t *testing.T) {
	s, f, c, current, old := fixture(t)
	f.items = []wake.Item{item()}
	listener := s.listener(true)
	srv := httptest.NewUnstartedServer(listener.Handler)
	srv.TLS = listener.TLSConfig
	srv.Config.ErrorLog = listener.ErrorLog
	srv.StartTLS()
	defer srv.Close()

	client := func(certs ...tls.Certificate) *http.Client {
		roots := x509.NewCertPool()
		roots.AddCert(s.cert.Leaf)
		tr := &http.Transport{TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: certs}}
		t.Cleanup(tr.CloseIdleConnections)
		return &http.Client{Transport: tr, Timeout: 3 * time.Second}
	}
	url := srv.URL + "/v1/dirty"
	if res, err := client().Get(url); err == nil {
		res.Body.Close()
		t.Fatal("missing certificate accepted")
	}
	good, bad := client(current), client(old)
	get := func(cl *http.Client, code int) []byte {
		t.Helper()
		res, err := cl.Get(url)
		check(t, err)
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		check(t, err)
		if res.StatusCode != code || code == 403 && len(b) != 0 {
			t.Fatalf("GET status %d, want %d", res.StatusCode, code)
		}
		return b
	}
	ack := func(cl *http.Client, b []byte, code int) {
		t.Helper()
		res, err := cl.Post(srv.URL+"/v1/ack", "application/json", bytes.NewReader(b))
		check(t, err)
		res.Body.Close()
		if res.StatusCode != code {
			t.Fatalf("ACK status %d, want %d", res.StatusCode, code)
		}
	}
	get(bad, 403)
	body := get(good, 200)
	var b wake.Batch
	check(t, json.Unmarshal(body, &b))
	if b.Epoch != c.Hosts[0].Epoch || b.Version != wake.Version || len(b.Items) != 1 || b.Items[0].FirstPending.Location() != time.UTC {
		t.Fatal("wrong batch")
	}
	ack(bad, body, 403)
	s.fence()
	get(good, 403)
	ack(good, body, 403)
	if len(f.acked) != 0 {
		t.Fatal("revoked ACK reached store")
	}
}

func request(cert tls.Certificate, path string, body []byte) *http.Request {
	method := "GET"
	if body != nil {
		method = "POST"
	}
	r := httptest.NewRequest(method, "https://relay"+path, bytes.NewReader(body))
	r.TLS.VerifiedChains = [][]*x509.Certificate{{cert.Leaf}}
	return r
}

func TestPollFencedWhileWaiting(t *testing.T) {
	s, f, _, cert, _ := fixture(t)
	started := make(chan struct{})
	f.pending = started
	done := make(chan int, 1)
	go func() {
		w := httptest.NewRecorder()
		s.consume(w, request(cert, "/v1/dirty", nil))
		done <- w.Code
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("poll never started")
	}
	s.fence()
	select {
	case code := <-done:
		if code != 403 {
			t.Fatalf("status %d", code)
		}
	case <-time.After(time.Second):
		t.Fatal("revocation failed to interrupt poll")
	}
}

func TestPollWrapAndACL(t *testing.T) {
	s, f, _, cert, _ := fixture(t)
	poll := func(path string, code int) string {
		t.Helper()
		w := httptest.NewRecorder()
		s.consume(w, request(cert, path, nil))
		if w.Code != code || code != 200 && w.Body.Len() != 0 {
			t.Fatalf("GET %d want %d", w.Code, code)
		}
		return w.Body.String()
	}
	poll("/v1/dirty?host=b", 400)
	poll("/v1/dirty?after=x&after=y", 400)
	if body := poll("/v1/dirty?after=x%2By", 200); !strings.Contains(body, `"items":[]`) || len(f.reads) != 2 || f.reads[0] != "x+y" || f.reads[1] != "" {
		t.Fatal("failed to wrap")
	}
	f.items = []wake.Item{item(), item()}
	f.items[1].RepositoryID = 9
	poll("/v1/dirty", 403)
	f.err = errors.New("offline")
	poll("/v1/dirty", 503)
	cert.Leaf.NotAfter = time.Now().Add(-time.Hour)
	poll("/v1/dirty", 403)
}

func TestCommitWakesWaitingPoll(t *testing.T) {
	s, f, _, cert, _ := fixture(t)
	started := make(chan struct{})
	f.pending = started
	done := make(chan *httptest.ResponseRecorder, 1)
	go func() {
		w := httptest.NewRecorder()
		s.consume(w, request(cert, "/v1/dirty", nil))
		done <- w
	}()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("poll never started")
	}
	s.mu.Lock()
	f.items = []wake.Item{item()}
	s.mu.Unlock()
	webhook(t, s, signed("issues", issue, s.secrets["sky"][0]), 202)
	select {
	case w := <-done:
		if w.Code != 200 || !strings.Contains(w.Body.String(), `"generation":3`) {
			t.Fatal("missed committed item")
		}
	case <-time.After(time.Second):
		t.Fatal("poll did not wake on commit")
	}
}

func TestACKValidatesEntireBatch(t *testing.T) {
	s, f, c, cert, _ := fixture(t)
	b := wake.Batch{Version: wake.Version, Epoch: c.Hosts[0].Epoch, Items: []wake.Item{item()}, Next: "opaque"}
	ack := func(body []byte, want int) {
		t.Helper()
		w := httptest.NewRecorder()
		s.consume(w, request(cert, "/v1/ack", body))
		if w.Code != want {
			t.Fatalf("ACK %d want %d", w.Code, want)
		}
	}
	encode := func(v wake.Batch) []byte { raw, err := json.Marshal(v); check(t, err); return raw }
	invalid := b
	invalid.Epoch = c.Hosts[1].Epoch
	ack(encode(invalid), 403)
	invalid = b
	invalid.Items = append(invalid.Items, item())
	invalid.Items[1].InstallationID++
	ack(encode(invalid), 403)
	invalid.Items[1].Generation = 0
	ack(encode(invalid), 400)
	invalid.Items = make([]wake.Item, 101)
	for i := range invalid.Items {
		invalid.Items[i] = item()
	}
	ack(encode(invalid), 400)
	raw := encode(b)
	ack(bytes.Replace(raw, []byte(`"version":1`), []byte(`"version":2`), 1), 400)
	ack(bytes.Replace(raw, []byte(`"number":7`), []byte(`"number":6,"number":7`), 1), 400)
	if f.ackHost != "" {
		t.Fatal("invalid batch reached store")
	}
	f.err = errors.New("offline")
	ack(raw, 503)
	f.err = nil
	ack(raw, 204)
	ack(raw, 204)
	if f.ackHost != "a" || len(f.acked) != 1 || f.acked[0].Generation != 3 {
		t.Fatal("ACK lost host or generation")
	}
}
