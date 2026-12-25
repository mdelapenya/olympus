package factory

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"html"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync/atomic"
	"time"
)

type GitHubRegistration struct {
	AppID      int64  `json:"appId"`
	Slug       string `json:"slug"`
	Repository string `json:"repository"`
}

var githubManifestCode = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

func (p EnrollmentPlan) registrationURL() string {
	if p.Personal {
		return "https://github.com/settings/apps/new"
	}
	return "https://github.com/organizations/" + p.Organization + "/settings/apps/new"
}

func (s Service) provisionGitHubCLI(ctx context.Context, args []string, values map[string]string, out io.Writer) error {
	if app, set := values["--github-app"]; set && app == "" {
		return errors.New("Use a short engineer handle and lowercase GitHub App slug.")
	}
	p, err := s.Plan(ctx, args[0], args[1], PlanInput{Repo: values["--repo"], Workspace: values["--workspace"], App: values["--github-app"]})
	if err != nil {
		return err
	}
	app, err := s.ProvisionGitHub(ctx, p, values["--credentials-dir"], func(url string) error {
		return writeOutput(out, "Approve GitHub App registration at "+url+"\n")
	})
	if err != nil {
		return err
	}
	return writeOutput(out, "Install the GitHub App on only "+p.Repository+" at https://github.com/apps/"+app.Slug+"/installations/new\n")
}

func (s Service) ProvisionGitHub(ctx context.Context, p EnrollmentPlan, directory string, announce func(string) error) (GitHubRegistration, error) {
	var app GitHubRegistration
	credentials, err := PrivateCredentialDirectory(directory, p)
	if err != nil {
		return app, err
	}
	if !githubName.MatchString(p.Name) {
		return app, errors.New("Use a short engineer handle and lowercase GitHub App slug.")
	}
	state := filepath.Join(credentials, p.Name+"-apps")
	if err = privateEnrollmentDir(state, p); err != nil {
		return app, err
	}
	lock := filepath.Join(state, "github.lock")
	if err = os.Mkdir(lock, 0o700); err != nil {
		return app, errors.New("App provisioning is locked. Inspect the active operator session before clearing the lock.")
	}
	defer os.Remove(lock)

	metadata, key := filepath.Join(state, "github.json"), filepath.Join(state, "github.pem")
	if !outsideMounts(metadata, p.mounts()) || !outsideMounts(key, p.mounts()) {
		return app, errors.New("Keep all private inputs outside sandbox workspaces.")
	}
	if _, err = os.Lstat(metadata); !errors.Is(err, os.ErrNotExist) {
		if err != nil {
			return app, err
		}
		data, err := readEnrollmentFile(metadata, true)
		if err != nil {
			return app, err
		}
		if _, err = readEnrollmentFile(key, true); err != nil {
			return app, err
		}
		if json.Unmarshal(data, &app) != nil || !validAppID(app.AppID) || app.Slug != p.GitHubApp || app.Repository != p.Repository {
			return GitHubRegistration{}, errors.New("GitHub enrollment does not match the saved app.")
		}
		return app, nil
	}
	if _, err = os.Lstat(key); !errors.Is(err, os.ErrNotExist) {
		return app, errors.New("A GitHub key exists without app metadata. Inspect the incomplete registration.")
	}
	return s.registerGitHub(ctx, p, key, metadata, announce)
}

func (s Service) registerGitHub(ctx context.Context, p EnrollmentPlan, key, metadata string, announce func(string) error) (GitHubRegistration, error) {
	var manifest Metadata
	if err := readEnrollmentJSON(filepath.Join(p.FactoryRoot, "github", "manifests", "example.json"), &manifest); err != nil || manifest == nil {
		return GitHubRegistration{}, errors.New("Could not read the GitHub App manifest.")
	}
	var nonceBytes [32]byte
	if _, err := rand.Read(nonceBytes[:]); err != nil {
		return GitHubRegistration{}, errors.New("Could not generate GitHub approval state.")
	}
	nonce := hex.EncodeToString(nonceBytes[:])
	deadline := s.GitHubApprovalTimeout
	if deadline <= 0 {
		deadline = 10 * time.Minute
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	approval, stopApproval := context.WithTimeout(ctx, deadline)
	defer stopApproval()
	approvalDeadline, _ := approval.Deadline()
	listen := s.GitHubListen
	if listen == nil {
		listen = (&net.ListenConfig{}).Listen
	}
	listener, err := listen(approval, "tcp4", "127.0.0.1:0")
	if err != nil {
		return GitHubRegistration{}, errors.New("Could not listen for GitHub approval.")
	}
	defer listener.Close()
	base := "http://" + listener.Addr().String()
	repoURL := "https://github.com/" + p.Repository
	for field, value := range map[string]any{"name": p.GitHubApp, "url": repoURL, "hook_attributes": map[string]any{"url": repoURL, "active": false}, "redirect_url": base + "/callback"} {
		manifest[field], _ = json.Marshal(value)
	}
	payload, _ := json.Marshal(manifest)
	action := p.registrationURL() + "?state=" + nonce
	form := `<!doctype html><title>Register GitHub App</title><form method="post" action="` + html.EscapeString(action) + `"><input type="hidden" name="manifest" value="` + html.EscapeString(string(payload)) + `"><button>Register GitHub App</button></form>`

	type result struct {
		app GitHubRegistration
		err error
	}
	results := make(chan result, 1)
	var callbackClaimed atomic.Bool
	server := &http.Server{
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       20 * time.Second,
		WriteTimeout:      20 * time.Second,
		BaseContext:       func(net.Listener) context.Context { return ctx },
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			w.Header().Set("Referrer-Policy", "no-referrer")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			q, queryErr := url.ParseQuery(r.URL.RawQuery)
			if queryErr != nil || r.Method != http.MethodGet || r.Host != listener.Addr().String() ||
				(r.URL.IsAbs() && (r.URL.Scheme != "http" || r.URL.Host != r.Host)) ||
				len(q["state"]) != 1 || q.Get("state") != nonce {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			if r.URL.EscapedPath() == "/start" {
				w.Header().Set("Content-Type", "text/html; charset=utf-8")
				_, _ = io.WriteString(w, form)
				return
			}
			code := q.Get("code")
			if r.URL.EscapedPath() != "/callback" || len(q["code"]) != 1 || !githubManifestCode.MatchString(code) ||
				ctx.Err() != nil || !time.Now().Before(approvalDeadline) || !callbackClaimed.CompareAndSwap(false, true) {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			app, err := s.exchangeGitHubManifest(ctx, p, code, key, metadata)
			if err != nil {
				w.WriteHeader(http.StatusBadGateway)
				_, _ = io.WriteString(w, "GitHub App registration failed. Check the CLI.")
			} else {
				w.Header().Set("Content-Type", "text/plain; charset=utf-8")
				_, _ = io.WriteString(w, "GitHub App registered. Return to the CLI to install it.")
			}
			results <- result{app, err}
		}),
	}
	serveErrors := make(chan error, 1)
	go func() { serveErrors <- server.Serve(listener) }()
	defer func() {
		cancel()
		shutdown, stop := context.WithTimeout(context.Background(), time.Second)
		defer stop()
		if err := server.Shutdown(shutdown); err != nil {
			_ = server.Close()
		}
	}()
	if err := announce(base + "/start?state=" + nonce); err != nil {
		return GitHubRegistration{}, err
	}
	select {
	case <-approval.Done():
		if ctx.Err() == nil && callbackClaimed.CompareAndSwap(false, true) {
			return GitHubRegistration{}, errors.New("GitHub approval timed out. Check app settings before retrying.")
		}
		// An admitted callback owns the exchange and its separate deadline.
	case outcome := <-results:
		return outcome.app, outcome.err
	case <-serveErrors:
		return GitHubRegistration{}, errors.New("Could not listen for GitHub approval.")
	}
	select {
	case outcome := <-results:
		return outcome.app, outcome.err
	case <-ctx.Done():
		return GitHubRegistration{}, errors.New("GitHub approval canceled. Check app settings before retrying.")
	case <-serveErrors:
		return GitHubRegistration{}, errors.New("Could not listen for GitHub approval.")
	}

}

func (s Service) exchangeGitHubManifest(ctx context.Context, p EnrollmentPlan, code, key, metadata string) (GitHubRegistration, error) {
	var app GitHubRegistration
	failure := errors.New("GitHub registration did not finish. Check app settings before retrying.")
	exchange, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(exchange, http.MethodPost, "https://api.github.com/app-manifests/"+code+"/conversions", nil)
	if err != nil {
		return app, failure
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", "olympus")
	client := http.Client{}
	if s.HTTPClient != nil {
		client = *s.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return app, failure
	}
	defer resp.Body.Close()
	var reply struct {
		ID        int64
		Slug, PEM string
		Owner     struct{ Login, Type string }
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadata+1))
	if err != nil || len(data) > maxMetadata || resp.StatusCode < 200 || resp.StatusCode >= 300 ||
		json.Unmarshal(data, &reply) != nil || !validAppID(reply.ID) || reply.Slug != p.GitHubApp ||
		reply.Owner.Type != githubAccountType(p.Personal) || !strings.EqualFold(reply.Owner.Login, p.Organization) || !validManifestPEM(reply.PEM) || ctx.Err() != nil {
		return app, failure
	}
	app = GitHubRegistration{AppID: reply.ID, Slug: reply.Slug, Repository: p.Repository}
	encoded, _ := json.Marshal(app)
	if storeAppState(key, []byte(reply.PEM)) != nil || storeAppState(metadata, append(encoded, '\n')) != nil {
		return GitHubRegistration{}, failure
	}
	return app, nil
}

func validManifestPEM(value string) bool {
	if !strings.HasPrefix(value, "-----BEGIN RSA PRIVATE KEY-----") && !strings.HasPrefix(value, "-----BEGIN PRIVATE KEY-----") {
		return false
	}
	_, err := parseAppKey([]byte(value))
	return err == nil
}

func storeAppState(path string, value []byte) error {
	stage, err := os.CreateTemp(filepath.Dir(path), ".factory-registration-")
	if err != nil {
		return err
	}
	defer os.Remove(stage.Name())
	_, writeErr := stage.Write(value)
	if err = errors.Join(writeErr, stage.Close()); err != nil {
		return err
	}
	return os.Link(stage.Name(), path)
}
