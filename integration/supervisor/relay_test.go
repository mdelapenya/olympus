package supervisor_test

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
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/doltstore"
	"github.com/mdelapenya/olympus/internal/relay"
	"github.com/mdelapenya/olympus/internal/wake"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/dolt"
	"github.com/testcontainers/testcontainers-go/wait"
)

func relayCertificate(t *testing.T, name string) ([]byte, []byte) {
	t.Helper()
	pub, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	c := &x509.Certificate{
		Subject: pkix.Name{CommonName: name}, SerialNumber: big.NewInt(1),
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.IPv4(127, 0, 0, 1)},
	}
	der, err := x509.CreateCertificate(rand.Reader, c, c, pub, key)
	if err != nil {
		t.Fatal(err)
	}
	pk, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	return pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}),
		pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: pk})
}

func TestRelayDolt(t *testing.T) {
	ctx := t.Context()
	db, err := dolt.Run(ctx, "dolthub/dolt-sql-server:2.9.1@sha256:faab64857f646e482eb0fc3d17250f5ad99f3f4a59fdaccd39360bc734f0e610", dolt.WithDatabase("review"), dolt.WithUsername("fixture"), dolt.WithPassword("fixture"),
		tc.WithEnv(map[string]string{"DOLT_ROOT_HOST": "%"}), tc.WithWaitStrategy(wait.ForLog("Dolt init process done. Ready for connections.")),
		tc.WithHostConfigModifier(func(cfg *container.HostConfig) {
			loopback := []network.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1")}}
			cfg.PortBindings = network.PortMap{network.MustParsePort("3306/tcp"): loopback, network.MustParsePort("33060/tcp"): loopback}
		}))
	tc.CleanupContainer(t, db)
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	check(err)

	dir := t.TempDir()
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		check(os.WriteFile(path, data, 0600))
		return path
	}
	serverCert, serverKey := relayCertificate(t, "relay")
	clientCert, clientKey := relayCertificate(t, "host")
	identity, err := tls.X509KeyPair(clientCert, clientKey)
	check(err)
	roots := x509.NewCertPool()
	if !roots.AppendCertsFromPEM(serverCert) {
		t.Fatal("invalid relay certificate")
	}
	client := &http.Client{Timeout: 12 * time.Second, Transport: &http.Transport{
		TLSClientConfig: &tls.Config{RootCAs: roots, Certificates: []tls.Certificate{identity}},
	}}
	defer client.CloseIdleConnections()

	// Serve binds its own sockets. Hold both addresses until it can start.
	reserve := func() net.Listener {
		t.Helper()
		l, err := net.Listen("tcp", "127.0.0.1:0")
		check(err)
		t.Cleanup(func() { l.Close() })
		return l
	}
	pub, priv := reserve(), reserve()
	secret := bytes.Repeat([]byte("s"), 32)
	epoch := strings.Repeat("a", 64)
	cfg, err := json.Marshal(map[string]any{
		"dsn":          db.MustConnectionString(ctx),
		"webhook_addr": pub.Addr().String(), "consumer_addr": priv.Addr().String(),
		"cert_file": write("server.crt", serverCert), "key_file": write("server.key", serverKey),
		"client_ca_file":  write("host.crt", clientCert),
		"digest_key_file": write("digest", bytes.Repeat([]byte("d"), 32)),
		"observers":       []map[string]string{{"name": "sky", "secret_file": write("secret", secret)}},
		"hosts": []map[string]any{{
			"name": "host", "epoch": epoch, "fingerprint": fmt.Sprintf("%x", sha256.Sum256(identity.Certificate[0])),
			"routes": []map[string]any{{"observer": "sky", "installation_id": 1, "repository_id": 2}},
		}},
	})
	check(err)
	srv, dsn, err := relay.Load(write("relay.json", cfg))
	check(err)
	store, err := doltstore.Open(ctx, dsn)
	check(err)
	defer func() { check(store.Close()) }()
	check(pub.Close())
	check(priv.Close())
	run, cancel := context.WithCancel(ctx)
	done := make(chan error, 1)
	go func() { done <- srv.Serve(run, store) }()
	defer func() {
		cancel()
		check(<-done)
	}()

	// Both sockets are bound before Serve accepts connections.
	ready, stop := context.WithTimeout(ctx, 5*time.Second)
	defer stop()
	for {
		conn, err := (&net.Dialer{}).DialContext(ready, "tcp", priv.Addr().String())
		if err == nil {
			check(conn.Close())
			break
		}
		if !errors.Is(err, syscall.ECONNREFUSED) {
			t.Fatal(err)
		}
		select {
		case <-ready.Done():
			t.Fatal(err)
		case <-time.After(10 * time.Millisecond):
		}
	}

	request := func(method, url string, body []byte, guid string, want int) []byte {
		t.Helper()
		req, err := http.NewRequestWithContext(ctx, method, url, bytes.NewReader(body))
		check(err)
		if guid != "" {
			mac := hmac.New(sha256.New, secret)
			mac.Write(body)
			req.Header.Set("X-GitHub-Delivery", guid)
			req.Header.Set("X-GitHub-Event", "issues")
			req.Header.Set("X-Hub-Signature-256", fmt.Sprintf("sha256=%x", mac.Sum(nil)))
		}
		resp, err := client.Do(req)
		check(err)
		defer resp.Body.Close()
		if resp.StatusCode != want {
			t.Fatalf("%s %s: got %d, want %d", method, url, resp.StatusCode, want)
		}
		data, err := io.ReadAll(resp.Body)
		check(err)
		return data
	}
	deliver := func(id int) {
		t.Helper()
		body := fmt.Appendf(nil, `{"action":"edited","installation":{"id":1},"repository":{"id":2},"issue":{"number":7,"title":"edit %d"}}`, id)
		request("POST", "https://"+pub.Addr().String()+"/github/sky", body, fmt.Sprintf("adcdef01-1234-5678-abcd-%012d", id), 202)
	}
	consumer := "https://" + priv.Addr().String() + "/v1/"
	poll := func(generation int64) wake.Batch {
		t.Helper()
		var b wake.Batch
		check(json.Unmarshal(request("GET", consumer+"dirty", nil, "", 200), &b))
		if b.Version != wake.Version || b.Epoch != epoch || b.Next != "" || b.Items == nil {
			t.Fatalf("unexpected batch: %+v", b)
		}
		if generation == 0 {
			if len(b.Items) != 0 {
				t.Fatalf("want empty queue, got %+v", b.Items)
			}
			return b
		}
		key := wake.Key{Observer: "sky", InstallationID: 1, RepositoryID: 2, Kind: wake.Issue, Number: 7}
		if len(b.Items) != 1 || b.Items[0].Key != key || b.Items[0].Generation != generation || b.Items[0].FirstPending.IsZero() {
			t.Fatalf("want generation %d, got %+v", generation, b.Items)
		}
		return b
	}
	ack := func(b wake.Batch) {
		t.Helper()
		data, err := json.Marshal(b)
		check(err)
		request("POST", consumer+"ack", data, "", 204)
	}

	deliver(1)
	first := poll(1)
	deliver(1)
	poll(1)
	deliver(2)
	second := poll(2)
	ack(first)
	poll(2)
	deliver(1)
	replay := poll(2)
	if replay.Items[0] != second.Items[0] {
		t.Fatal("stale ACK or redelivery changed the pending item")
	}
	ack(replay)
	deliver(2)
	poll(0)
}
