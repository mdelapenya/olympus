package supervisor

import (
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/wake"
)

// Each step represents one request, including requests that must fail.
type githubTLSStep func(http.ResponseWriter, *http.Request)

func githubTLSFixture(t *testing.T, root string, steps ...githubTLSStep) {
	t.Helper()
	now := time.Now()
	issue := func(id int64, usage x509.ExtKeyUsage, parent *x509.Certificate, signer ed25519.PrivateKey) tls.Certificate {
		t.Helper()
		pub, priv, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		c := &x509.Certificate{
			SerialNumber: big.NewInt(id), Subject: pkix.Name{CommonName: "fixture"},
			NotBefore: now.Add(-time.Hour), NotAfter: now.Add(time.Hour),
			KeyUsage: x509.KeyUsageDigitalSignature, BasicConstraintsValid: true,
		}
		if parent == nil {
			c.IsCA = true
			c.KeyUsage |= x509.KeyUsageCertSign
			parent, signer = c, priv
		} else {
			c.ExtKeyUsage = []x509.ExtKeyUsage{usage}
			if usage == x509.ExtKeyUsageServerAuth {
				c.IPAddresses = []net.IP{net.ParseIP("127.0.0.1"), net.IPv6loopback}
			}
		}
		der, err := x509.CreateCertificate(rand.Reader, c, parent, pub, signer)
		if err != nil {
			t.Fatal(err)
		}
		leaf, err := x509.ParseCertificate(der)
		if err != nil {
			t.Fatal(err)
		}
		return tls.Certificate{Certificate: [][]byte{der}, PrivateKey: priv, Leaf: leaf}
	}
	ca := issue(1, 0, nil, nil)
	server := issue(2, x509.ExtKeyUsageServerAuth, ca.Leaf, ca.PrivateKey.(ed25519.PrivateKey))
	client := issue(3, x509.ExtKeyUsageClientAuth, ca.Leaf, ca.PrivateKey.(ed25519.PrivateKey))
	pool := x509.NewCertPool()
	pool.AddCert(ca.Leaf)
	var count atomic.Int32
	s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		i := int(count.Add(1)) - 1
		if i >= len(steps) || r.TLS == nil || len(r.TLS.VerifiedChains) == 0 || !r.TLS.PeerCertificates[0].Equal(client.Leaf) {
			t.Errorf("unexpected request %d: %s %s", i, r.Method, r.URL)
			w.WriteHeader(http.StatusForbidden)
			return
		}
		steps[i](w, r)
	}))
	s.TLS = &tls.Config{Certificates: []tls.Certificate{server}, ClientAuth: tls.RequireAndVerifyClientCert, ClientCAs: pool}
	s.StartTLS()
	t.Cleanup(func() {
		s.Close()
		if got := int(count.Load()); got != len(steps) {
			t.Errorf("got %d requests, want %d", got, len(steps))
		}
	})
	write := func(name, kind string, data []byte) string {
		t.Helper()
		path := filepath.Join(root, name)
		if err := os.WriteFile(path, pem.EncodeToMemory(&pem.Block{Type: kind, Bytes: data}), 0600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(client.PrivateKey)
	if err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"enabled": true, "url": s.URL,
		"ca_file":   write("ca.pem", "CERTIFICATE", ca.Leaf.Raw),
		"cert_file": write("client.pem", "CERTIFICATE", client.Leaf.Raw),
		"key_file":  write("key.pem", "PRIVATE KEY", keyDER),
		"routes": []any{map[string]any{
			"observer": "test", "installation_id": 11, "repository_id": 22, "repository": policy().Repo,
			"members": []string{"first", "second"}, "reading_installations": map[string]int64{"first": 33, "second": 33},
		}},
		"budgets": []any{map[string]int{"installation_id": 33, "requests_per_hour": 120}},
	}
	if err := privatejson.Write(filepath.Join(root, "github-wake.json"), cfg, 0600); err != nil {
		t.Fatal(err)
	}
}

func githubTLSBatch() wake.Batch {
	item := wake.Item{Key: wake.Key{Observer: "test", InstallationID: 11, RepositoryID: 22, Kind: wake.Issue, Number: 12},
		Generation: 51, FirstPending: time.Now().UTC().Add(-time.Minute)}
	pr := item
	pr.Kind, pr.Number, pr.Generation = wake.PR, 31, 52
	return wake.Batch{Version: wake.Version, Epoch: strings.Repeat("a", 64), Items: []wake.Item{item, pr}}
}

func githubTLSGet(t *testing.T, after string, batch wake.Batch) githubTLSStep {
	return func(w http.ResponseWriter, r *http.Request) {
		query, err := url.ParseQuery(r.URL.RawQuery)
		want := url.Values{"after": {after}}
		if after == "" && r.URL.RawQuery == "" {
			want = url.Values{}
		}
		if err != nil || r.Method != "GET" || r.URL.Path != "/v1/dirty" || !reflect.DeepEqual(query, want) {
			t.Errorf("unexpected poll %s %s, want after %q", r.Method, r.URL, after)
		}
		w.Header().Set("Content-Type", "application/json")
		if err := json.NewEncoder(w).Encode(batch); err != nil {
			t.Error(err)
		}
	}
}

func githubTLSPending(t *testing.T, pending map[string]githubWork, items []wake.Item) {
	t.Helper()
	if len(pending) != 2*len(items) {
		t.Errorf("got %d pending subscriptions, want %d", len(pending), 2*len(items))
	}
	for _, member := range []string{"first", "second"} {
		for _, item := range items {
			got := pending[key(member, item.Key)]
			if got.Member != member || got.Item != item || got.Repository != policy().Repo {
				t.Errorf("expected subscription for %s to %+v, got %+v", member, item, got)
			}
		}
	}
}

func githubTLSAck(t *testing.T, root string, batch wake.Batch, pending []wake.Item, status int) githubTLSStep {
	return func(w http.ResponseWriter, r *http.Request) {
		var got wake.Batch
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if r.Method != "POST" || r.URL.RequestURI() != "/v1/ack" || dec.Decode(&got) != nil || dec.Decode(new(any)) != io.EOF || !reflect.DeepEqual(got, batch) {
			t.Errorf("unexpected ACK %s %s %+v, want %+v", r.Method, r.URL, got, batch)
		}
		// Check the disk from the relay side before allowing the ACK to complete.
		var disk githubState
		path := filepath.Join(root, "github-inbox.json")
		if err := readPrivate(path, &disk); err != nil {
			t.Error(err)
		}
		if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0600 {
			t.Errorf("unexpected inbox mode: %v %v", info, err)
		}
		if disk.Epoch != batch.Epoch {
			t.Errorf("disk epoch %q, want %q", disk.Epoch, batch.Epoch)
		}
		githubTLSPending(t, disk.Pending, pending)
		for _, item := range batch.Items {
			for _, member := range []string{"first", "second"} {
				if disk.High[key(member, item.Key)] != item.Generation {
					t.Errorf("missing generation %d for %s before ACK", item.Generation, member)
				}
			}
		}
		w.WriteHeader(status)
	}
}

func githubTLSOpen(t *testing.T, root string) *githubInbox {
	t.Helper()
	groups, err := loadGroups(root)
	if err != nil {
		t.Fatal(err)
	}
	h, err := openGithubInbox(root, groups)
	if err != nil || h == nil {
		t.Fatalf("open inbox: %v", err)
	}
	t.Cleanup(h.client.CloseIdleConnections)
	return h
}

func TestGithubTLSReplayAndPagination(t *testing.T) {
	root := daemonFixture(t)
	first := githubTLSBatch()
	first.Next = "opaque+/=?& #"
	second := githubTLSBatch()
	second.Items = second.Items[:1]
	second.Items[0].Kind = wake.PR
	second.Items[0].Number = 44
	second.Items[0].Generation = 53
	all := append(first.Items, second.Items...)
	tail := wake.Batch{Version: wake.Version, Epoch: first.Epoch, Items: []wake.Item{}}
	githubTLSFixture(t, root,
		githubTLSGet(t, "", first), githubTLSAck(t, root, first, first.Items, http.StatusServiceUnavailable),
		githubTLSGet(t, "", first), githubTLSAck(t, root, first, first.Items, http.StatusNoContent),
		githubTLSGet(t, first.Next, second), githubTLSAck(t, root, second, all, http.StatusNoContent),
		githubTLSGet(t, "", tail))
	h := githubTLSOpen(t, root)
	if next, err := h.poll(t.Context(), ""); err == nil || next != "" {
		t.Fatalf("failed ACK advanced poll: %q %v", next, err)
	}
	h.client.CloseIdleConnections()
	h = githubTLSOpen(t, root)
	githubTLSPending(t, h.state.Pending, first.Items)
	for member, f := range h.members {
		if (len(f.githubWake) > 0) != (member != "third") {
			t.Errorf("unexpected replay signal for %s", member)
		}
	}
	next, err := h.poll(t.Context(), "")
	if err != nil || next != first.Next {
		t.Fatalf("replay: %q %v", next, err)
	}
	next, err = h.poll(t.Context(), next)
	if err != nil || next != "" {
		t.Fatalf("page two: %q %v", next, err)
	}
	if next, err = h.poll(t.Context(), next); err != nil || next != "" {
		t.Fatalf("empty page: %q %v", next, err)
	}
	githubTLSPending(t, githubTLSOpen(t, root).state.Pending, all)
}

func TestGithubTLSEpochChange(t *testing.T) {
	root := daemonFixture(t)
	old := githubTLSBatch()
	fresh := githubTLSBatch()
	fresh.Epoch = strings.Repeat("b", 64)
	fresh.Items = fresh.Items[:1]
	fresh.Items[0].Generation = 1
	want := []wake.Item{fresh.Items[0], old.Items[1]}
	githubTLSFixture(t, root,
		githubTLSGet(t, "", old), githubTLSAck(t, root, old, old.Items, http.StatusNoContent),
		githubTLSGet(t, "", fresh), githubTLSAck(t, root, fresh, want, http.StatusNoContent))
	h := githubTLSOpen(t, root)
	for _, epoch := range []string{old.Epoch, fresh.Epoch} {
		if _, err := h.poll(t.Context(), ""); err != nil {
			t.Fatal(err)
		}
		for member, f := range h.members {
			select {
			case <-f.wake:
			default:
				t.Errorf("no reconciliation for %s on epoch %s", member, epoch)
			}
		}
	}
	h = githubTLSOpen(t, root)
	githubTLSPending(t, h.state.Pending, want)
	if h.state.Epoch != fresh.Epoch || len(h.state.High) != 2 {
		t.Errorf("unexpected epoch or stale high marks: %q %v", h.state.Epoch, h.state.High)
	}
}

func TestGithubTLSUntrustedServer(t *testing.T) {
	root := daemonFixture(t)
	githubTLSFixture(t, root)
	// Trust only the client leaf. No HTTP request may reach the relay.
	leaf, err := os.ReadFile(filepath.Join(root, "client.pem"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "ca.pem"), leaf, 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := githubTLSOpen(t, root).poll(t.Context(), ""); err == nil {
		t.Fatal("accepted untrusted server")
	}
}

func TestGithubTLSRefuseRedirect(t *testing.T) {
	for _, method := range []string{"GET", "POST"} {
		t.Run(method, func(t *testing.T) {
			root := daemonFixture(t)
			b := githubTLSBatch()
			var steps []githubTLSStep
			if method == "POST" {
				steps = append(steps, githubTLSGet(t, "", b))
			}
			steps = append(steps, func(w http.ResponseWriter, r *http.Request) {
				if r.Method != method {
					t.Errorf("got %s, want %s", r.Method, method)
				}
				http.Redirect(w, r, "/forbidden", http.StatusTemporaryRedirect)
			})
			githubTLSFixture(t, root, steps...)
			if _, err := githubTLSOpen(t, root).poll(t.Context(), ""); err == nil {
				t.Fatal("accepted redirect")
			}
		})
	}
}

func TestGithubTLSNoAck(t *testing.T) {
	for _, name := range []string{"version", "unauthorized", "write failure"} {
		t.Run(name, func(t *testing.T) {
			root := daemonFixture(t)
			b := githubTLSBatch()
			switch name {
			case "version":
				b.Version++
			case "unauthorized":
				b.Items[1].RepositoryID++
			}
			githubTLSFixture(t, root, githubTLSGet(t, "", b))
			h := githubTLSOpen(t, root)
			if name == "write failure" {
				// Force the atomic rename to fail even under a privileged test runner.
				if err := os.Mkdir(h.path, 0700); err != nil {
					t.Fatal(err)
				}
			}
			if _, err := h.poll(t.Context(), ""); err == nil {
				t.Fatal("poll unexpectedly succeeded")
			}
			if name != "write failure" && len(h.state.Pending) != 0 {
				t.Fatal("partially accepted invalid batch")
			}
		})
	}
}
