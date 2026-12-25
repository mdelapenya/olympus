package factory

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestGitHubRegistrationCallbackAndReuse(t *testing.T) {
	t.Run("organization", func(t *testing.T) {
		testRegistration(t, "--github-org", "Organization", "https://github.com/organizations/example/settings/apps/new")
	})
	t.Run("personal", func(t *testing.T) {
		testRegistration(t, "--github-user", "User", "https://github.com/settings/apps/new")
	})
}
func testRegistration(t *testing.T, option, accountType, endpoint string) {
	team, workspace, deps := onboardFixture(t)
	runCLI(t, deps, []string{"setup", team, option, "example", "--slack-workspace=T123", "--slack-channel=C123"}, 0, "Wrote factory.json with upstream revision "+setupTestPin+"\n", "")
	template, err := os.ReadFile("../../github/manifests/example.json")
	if err != nil {
		t.Fatal(err)
	}
	templatePath := filepath.Join(deps.FactoryRoot, "github", "manifests")
	if err := os.Mkdir(templatePath, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(templatePath, "example.json"), template, 0o600); err != nil {
		t.Fatal(err)
	}
	privateKey, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	key := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(privateKey)})
	entered, release := make(chan struct{}), make(chan struct{})
	deps.HTTPClient = &http.Client{Transport: onboardTransport(func(req *http.Request) (*http.Response, error) {
		if req.Method != "POST" || req.URL.String() != "https://api.github.com/app-manifests/test-code/conversions" ||
			req.Header.Get("User-Agent") != "olympus" || req.Header.Get("Authorization") != "" {
			t.Errorf("unexpected conversion request: %v", req)
		}
		close(entered)
		select {
		case <-release:
		case <-req.Context().Done():
			return nil, req.Context().Err()
		}
		body, _ := json.Marshal(map[string]any{"slug": "example-builder", "id": 123, "owner": map[string]string{"login": "EXAMPLE", "type": accountType}, "pem": string(key), "client_secret": "discard-me"})
		return &http.Response{StatusCode: 201, Body: io.NopCloser(strings.NewReader(string(body)))}, nil
	})}
	s := Service{FactoryRoot: deps.FactoryRoot, Runner: deps.Runner, HTTPClient: deps.HTTPClient, GitHubApprovalTimeout: time.Second}
	approvalContext := make(chan context.Context, 1)
	s.GitHubListen = func(ctx context.Context, network, address string) (net.Listener, error) {
		approvalContext <- ctx
		return (&net.ListenConfig{}).Listen(ctx, network, address)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	p, err := s.Plan(ctx, team, "builder", PlanInput{Repo: "service", Workspace: workspace})
	if err != nil {
		t.Fatal(err)
	}
	credentials := filepath.Join(filepath.Dir(team), "credentials")
	if err := os.Mkdir(credentials, 0o700); err != nil {
		t.Fatal(err)
	}
	announced := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		app, err := s.ProvisionGitHub(ctx, p, credentials, func(start string) error { announced <- start; return nil })
		if err == nil && (app.AppID != 123 || app.Slug != p.GitHubApp || app.Repository != p.Repository) {
			t.Errorf("unexpected registration: %+v", app)
		}
		done <- err
	}()
	var start string
	select {
	case start = <-announced:
	case err := <-done:
		t.Fatalf("registration failed before approval: %v", err)
	case <-time.After(5 * time.Second):
		t.Fatal("registration did not announce URL")
	}
	address, err := url.Parse(start)
	if err != nil || address.Hostname() != "127.0.0.1" {
		t.Fatalf("unexpected approval URL %q", start)
	}
	browser := &http.Client{Timeout: 3 * time.Second}
	fetch := func(address, host string, status int) string {
		t.Helper()
		req, err := http.NewRequest(http.MethodGet, address, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		resp, err := browser.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil || resp.StatusCode != status || resp.Header.Get("Cache-Control") != "no-store" {
			t.Fatalf("unexpected response %d: %s (%v)", resp.StatusCode, body, err)
		}
		return string(body)
	}
	if !strings.HasPrefix(p.GitHubRegistration, endpoint+"?") {
		t.Fatal(p.GitHubRegistration)
	}
	if body := html.UnescapeString(fetch(start, "", 200)); !strings.Contains(body, endpoint+"?state=") ||
		!strings.Contains(body, `"redirect_url"`) || !strings.Contains(body, `"default_permissions"`) {
		t.Fatalf("unexpected manifest form: %s", body)
	}
	callback := "http://" + address.Host + "/callback?code=test-code&state="
	fetch(callback+"incorrect", "", 404)
	callback += address.Query().Get("state")
	fetch(callback, "other.invalid", 404)
	if _, err := s.ProvisionGitHub(ctx, p, credentials, nil); err == nil || !strings.Contains(err.Error(), "locked") {
		t.Fatalf("expected contention error, got %v", err)
	}
	resp := make(chan int, 1)
	go func() {
		r, err := browser.Get(callback)
		if err != nil {
			resp <- 0
			return
		}
		defer r.Body.Close()
		resp <- r.StatusCode
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("conversion never started")
	}
	fetch(callback, "", 404)
	approval := <-approvalContext
	<-approval.Done()
	fetch(callback, "", 404)
	close(release)
	if status := <-resp; status != 200 {
		t.Fatalf("callback status: %d", status)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(credentials, "builder-apps")
	data, err := os.ReadFile(filepath.Join(state, "github.json"))
	if err != nil || string(data) != "{\"appId\":123,\"slug\":\"example-builder\",\"repository\":\"example/service\"}\n" {
		t.Fatalf("unexpected metadata %s (%v)", data, err)
	}
	if info, err := os.Stat(filepath.Join(state, "github.pem")); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("key permissions: %v (%v)", info, err)
	}
	args := []string{"provision-github", team, "--repo=service", "builder", "--workspace", workspace, "--credentials-dir", credentials}
	runCLI(t, deps, args, 0, "Install the GitHub App on only example/service at https://github.com/apps/example-builder/installations/new\n", "")
	runCLI(t, deps, append(args, "--apply"), 1, "", "factory: "+unknownOption("--apply").Error()+"\n")
	if err := os.Remove(filepath.Join(state, "github.json")); err != nil {
		t.Fatal(err)
	}
	runCLI(t, deps, args, 1, "", "factory: A GitHub key exists without app metadata. Inspect the incomplete registration.\n")
	if err := os.Remove(filepath.Join(state, "github.pem")); err != nil {
		t.Fatal(err)
	}
	s.GitHubListen = nil
	s.GitHubApprovalTimeout = 10 * time.Millisecond
	if _, err := s.ProvisionGitHub(ctx, p, credentials, func(string) error { return nil }); err == nil ||
		err.Error() != "GitHub approval timed out. Check app settings before retrying." {
		t.Fatalf("unexpected approval timeout: %v", err)
	}
	cancelled, stop := context.WithCancel(ctx)
	defer stop()
	s.GitHubApprovalTimeout = time.Second
	if _, err := s.ProvisionGitHub(cancelled, p, credentials, func(string) error { stop(); return nil }); err == nil ||
		err.Error() != "GitHub approval canceled. Check app settings before retrying." {
		t.Fatalf("unexpected cancellation: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(state, "github.lock")); !os.IsNotExist(err) {
		t.Fatalf("registration left its lock: %v", err)
	}
}

func TestGitHubRegistrationRejectsInvalidExchange(t *testing.T) {
	p := EnrollmentPlan{GitHubApp: "example-builder", Organization: "example", Repository: "example/service"}
	dir := t.TempDir()
	key, metadata := filepath.Join(dir, "github.pem"), filepath.Join(dir, "github.json")
	for _, tc := range []struct {
		name     string
		status   int
		response string
	}{
		{"redirect", 302, "discard-me"},
		{"malformed PEM", 201, `{"id":123,"slug":"example-builder","owner":{"login":"example","type":"Organization"},"pem":"-----BEGIN RSA PRIVATE KEY-----\ndiscard-me"}`},
		{"invalid ID", 201, `{"id":9007199254740992,"slug":"example-builder","owner":{"login":"example","type":"Organization"},"pem":"discard-me"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := Service{HTTPClient: &http.Client{Transport: onboardTransport(func(req *http.Request) (*http.Response, error) {
				if req.URL.Host != "api.github.com" {
					t.Fatalf("followed redirect to %s", req.URL.Host)
				}
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": {"https://other.invalid/"}}, Body: io.NopCloser(strings.NewReader(tc.response))}, nil
			})}}
			_, err := s.exchangeGitHubManifest(context.Background(), p, "test-code", key, metadata)
			if err == nil || err.Error() != "GitHub registration did not finish. Check app settings before retrying." {
				t.Fatalf("unexpected exchange error: %v", err)
			}
			for _, path := range []string{key, metadata} {
				if _, err := os.Lstat(path); !os.IsNotExist(err) {
					t.Fatalf("rejected response persisted %s (stat error %v)", path, err)
				}
			}
		})
	}
}

type bodyReadListener struct {
	net.Listener
	draining chan struct{}
}

func (l bodyReadListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err
	}
	return &bodyReadConn{Conn: conn, draining: l.draining}, nil
}

type bodyReadConn struct {
	net.Conn
	draining    chan struct{}
	readHeaders bool
}

func (c *bodyReadConn) Read(p []byte) (int, error) {
	if c.readHeaders && c.draining != nil {
		close(c.draining)
		c.draining = nil
	}
	c.readHeaders = true
	return c.Conn.Read(p)
}

func TestGitHubRegistrationClosesIncompleteRequest(t *testing.T) {
	root, err := canonicalPath(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	templateDir := filepath.Join(root, "factory", "github", "manifests")
	if err := os.MkdirAll(templateDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(templateDir, "example.json"), []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	credentials := filepath.Join(root, "credentials")
	if err := os.Mkdir(credentials, 0o700); err != nil {
		t.Fatal(err)
	}
	p := EnrollmentPlan{Name: "builder", FactoryRoot: filepath.Join(root, "factory"), Root: filepath.Join(root, "team"), Workspace: filepath.Join(root, "workspace")}
	for _, mount := range []string{p.Root, p.Workspace} {
		if err := os.Mkdir(mount, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	draining := make(chan struct{})
	s := Service{GitHubListen: func(ctx context.Context, network, address string) (net.Listener, error) {
		listener, err := (&net.ListenConfig{}).Listen(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return bodyReadListener{Listener: listener, draining: draining}, nil
	}}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	start := make(chan string, 1)
	done := make(chan error, 1)
	go func() {
		_, err := s.ProvisionGitHub(ctx, p, credentials, func(address string) error { start <- address; return nil })
		done <- err
	}()
	var address *url.URL
	select {
	case raw := <-start:
		address, err = url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
	case err := <-done:
		t.Fatalf("registration failed before approval: %v", err)
	case <-time.After(3 * time.Second):
		t.Fatal("registration did not start")
	}
	conn, err := net.DialTimeout("tcp4", address.Host, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "POST /callback HTTP/1.1\r\nHost: "+address.Host+"\r\nContent-Length: 100\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	select {
	case <-draining:
	case <-time.After(3 * time.Second):
		t.Fatal("server did not try to read the incomplete request body")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), "approval canceled") {
			t.Fatalf("unexpected cancellation result: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("incomplete request body blocked registration shutdown")
	}
	if _, err := os.Lstat(filepath.Join(credentials, "builder-apps", "github.lock")); !os.IsNotExist(err) {
		t.Fatalf("registration left its lock: %v", err)
	}
}
