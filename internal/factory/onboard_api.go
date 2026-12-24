package factory

import (
	"bytes"
	"context"
	"crypto"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
)

func githubAccountType(personal bool) string {
	if personal {
		return "User"
	}
	return "Organization"
}

type GitHubConfig struct {
	Personal       bool              `json:"personal,omitempty"`
	Organization   string            `json:"organization"`
	AppID          int64             `json:"appId"`
	InstallationID int64             `json:"installationId"`
	Slug           string            `json:"slug"`
	Repositories   []string          `json:"repositories"`
	Permissions    map[string]string `json:"permissions"`
}

var validGitHubToken = regexp.MustCompile(`^[A-Za-z0-9_.-]{20,}$`)

func validAppID(id int64) bool { return id > 0 && id <= 1<<53-1 }

func (s Service) now() time.Time {
	if s.Clock != nil {
		return s.Clock()
	}
	return time.Now()
}

func parseAppKey(data []byte) (*rsa.PrivateKey, error) {
	fail := errors.New("invalid private key")
	block, _ := pem.Decode(data)
	if block == nil {
		return nil, fail
	}
	key, err := x509.ParsePKCS1PrivateKey(block.Bytes)
	if err != nil {
		parsed, parseErr := x509.ParsePKCS8PrivateKey(block.Bytes)
		if parseErr != nil {
			return nil, fail
		}
		key, _ = parsed.(*rsa.PrivateKey)
	}
	if key == nil || key.N.BitLen() < 2048 {
		return nil, fail
	}
	return key, nil
}

func appJWT(id int64, data []byte, now time.Time) (string, error) {
	key, err := parseAppKey(data)
	if err != nil {
		return "", err
	}
	claims, _ := json.Marshal(map[string]any{"iat": now.Unix() - 60, "exp": now.Unix() + 540, "iss": strconv.FormatInt(id, 10)})
	encode := base64.RawURLEncoding.EncodeToString
	jwt := encode([]byte(`{"alg":"RS256","typ":"JWT"}`)) + "." + encode(claims)
	digest := sha256.Sum256([]byte(jwt))
	sig, err := rsa.SignPKCS1v15(rand.Reader, key, crypto.SHA256, digest[:])
	if err != nil {
		return "", errors.New("invalid private key")
	}
	return jwt + "." + encode(sig), nil
}

type GitHubStatusError int

func (e GitHubStatusError) Error() string { return "GitHub request failed" }

func (s Service) enrollmentRequest(ctx context.Context, method, endpoint, token, contentType string, body io.Reader, target any) (int, error) {
	return s.enrollmentRequestWithTimeout(ctx, method, endpoint, token, contentType, body, target, 10*time.Second)
}

func (s Service) enrollmentRequestWithTimeout(ctx context.Context, method, endpoint, token, contentType string, body io.Reader, target any, timeout time.Duration) (int, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return 0, errors.New("Could not prepare enrollment API request.")
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	req.Header.Set("Content-Type", contentType)
	if req.URL.Host == "api.github.com" {
		req.Header.Set("Accept", "application/vnd.github+json")
		req.Header.Set("User-Agent", "software-factory-provider")
		req.Header.Set("X-GitHub-Api-Version", "2022-11-28")
	}
	client := http.Client{}
	if s.HTTPClient != nil {
		client = *s.HTTPClient
	}
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return 0, errors.New("Enrollment API request failed.")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return resp.StatusCode, errors.New("Enrollment API request failed.")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxMetadata+1))
	if err != nil || len(data) > maxMetadata || json.Unmarshal(data, target) != nil {
		return 0, errors.New("Invalid enrollment API response.")
	}
	return resp.StatusCode, nil
}

func (s Service) github(ctx context.Context, path, token string, input, target any) error {
	method := http.MethodGet
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return errors.New("GitHub request failed")
		}
		body = bytes.NewReader(data)
		method = http.MethodPost
	}
	status, err := s.enrollmentRequest(ctx, method, "https://api.github.com"+path, token, "application/json", body, target)
	if err != nil {
		return GitHubStatusError(status)
	}
	return nil
}

// GitHub's public users endpoint resolves both organization and personal logins
// before the operator has created an App.
func (s Service) personalOwner(ctx context.Context, owner string) (bool, error) {
	var account struct{ Login, Type string }
	if err := s.github(ctx, "/users/"+owner, "", nil, &account); err != nil {
		return false, errors.New("Could not look up FACTORY_GITHUB_OWNER on GitHub. Check the login and retry.")
	}
	if !strings.EqualFold(account.Login, owner) || (account.Type != "User" && account.Type != "Organization") {
		return false, errors.New("GitHub did not return a matching user or organization for FACTORY_GITHUB_OWNER.")
	}
	return account.Type == "User", nil
}

func (s Service) DiscoverInstallation(ctx context.Context, appID int64, repository string, key []byte) (int64, error) {
	org, repo, valid := strings.Cut(repository, "/")
	if !valid || !githubName.MatchString(org) || !verifyRepo.MatchString(repo) || !validAppID(appID) {
		return 0, errors.New("invalid GitHub App or repository")
	}
	jwt, err := appJWT(appID, key, s.now())
	if err != nil {
		return 0, err
	}
	var install struct {
		ID    int64
		AppID int64 `json:"app_id"`
	}
	if err = s.github(ctx, "/repos/"+repository+"/installation", jwt, nil, &install); err != nil {
		return 0, err
	}
	if install.AppID != appID || !validAppID(install.ID) {
		return 0, errors.New("installation identity mismatch")
	}
	return install.ID, nil
}

func validateGitHubConfig(c GitHubConfig) error {
	if !githubName.MatchString(c.Organization) || !githubName.MatchString(c.Slug) {
		return errors.New("invalid organization or app slug")
	}
	if !validAppID(c.AppID) || !validAppID(c.InstallationID) {
		return errors.New("invalid app or installation ID")
	}
	if len(c.Repositories) == 0 || len(c.Repositories) > 100 {
		return errors.New("invalid repository allowlist")
	}
	seen := map[string]bool{}
	for _, repo := range c.Repositories {
		if !verifyRepo.MatchString(repo) || repo == "." || repo == ".." || seen[strings.ToLower(repo)] {
			return errors.New("invalid repository allowlist")
		}
		seen[strings.ToLower(repo)] = true
	}
	if c.Permissions["metadata"] != "read" {
		return errors.New("invalid permission profile")
	}
	for k, v := range c.Permissions {
		switch k {
		case "metadata", "actions", "checks", "statuses":
			if v == "read" {
				continue
			}
		case "contents", "issues", "pull_requests":
			if v == "read" || v == "write" {
				continue
			}
		}
		return errors.New("invalid permission profile")
	}
	return nil
}

func (s Service) IssueToken(ctx context.Context, c GitHubConfig, key []byte) (string, error) {
	if err := validateGitHubConfig(c); err != nil {
		return "", err
	}
	jwt, err := appJWT(c.AppID, key, s.now())
	if err != nil {
		return "", err
	}
	var app struct {
		ID   int64
		Slug string
	}
	if err = s.github(ctx, "/app", jwt, nil, &app); err != nil {
		return "", err
	}
	if app.ID != c.AppID || app.Slug != c.Slug {
		return "", errors.New("app identity mismatch")
	}
	endpoint := fmt.Sprintf("/app/installations/%d", c.InstallationID)
	var install struct {
		ID         int64
		AppID      int64           `json:"app_id"`
		AppSlug    string          `json:"app_slug"`
		Selection  string          `json:"repository_selection"`
		Suspension json.RawMessage `json:"suspended_at"`
		Account    struct{ Login, Type string }
	}
	if err = s.github(ctx, endpoint, jwt, nil, &install); err != nil {
		return "", err
	}
	if install.ID != c.InstallationID || install.AppID != c.AppID || install.AppSlug != c.Slug || install.Selection != "selected" ||
		string(install.Suspension) != "null" || !strings.EqualFold(install.Account.Login, c.Organization) || install.Account.Type != githubAccountType(c.Personal) {
		return "", errors.New("installation identity or scope mismatch")
	}
	requested := maps.Clone(c.Permissions)
	delete(requested, "metadata")
	var minted struct {
		Token       string
		Expires     time.Time `json:"expires_at"`
		Permissions map[string]string
	}
	body := map[string]any{"repositories": c.Repositories, "permissions": requested}
	if err = s.github(ctx, endpoint+"/access_tokens", jwt, body, &minted); err != nil {
		return "", err
	}
	if !maps.Equal(c.Permissions, minted.Permissions) {
		return "", errors.New("token permission mismatch")
	}
	if !validGitHubToken.MatchString(minted.Token) {
		return "", errors.New("invalid token")
	}
	if expiry := minted.Expires.Sub(s.now()); expiry < 10*time.Minute || expiry > 61*time.Minute {
		return "", errors.New("invalid token expiry")
	}
	var repos struct {
		Total        int `json:"total_count"`
		Repositories []struct {
			FullName string `json:"full_name"`
		}
	}
	if err = s.github(ctx, "/installation/repositories?per_page=100", minted.Token, nil, &repos); err != nil {
		return "", err
	}
	if repos.Total != len(c.Repositories) || len(repos.Repositories) != repos.Total {
		return "", errors.New("token repository mismatch")
	}
	expected := map[string]bool{}
	for _, repo := range c.Repositories {
		expected[strings.ToLower(c.Organization+"/"+repo)] = true
	}
	for _, repo := range repos.Repositories {
		name := strings.ToLower(repo.FullName)
		if !expected[name] {
			return "", errors.New("token repository mismatch")
		}
		delete(expected, name)
	}
	return minted.Token, nil
}

func (s Service) Slack(ctx context.Context, method, token string, params url.Values) (Metadata, error) {
	var result Metadata
	_, err := s.enrollmentRequest(ctx, http.MethodPost, "https://slack.com/api/"+method, token, "application/x-www-form-urlencoded", strings.NewReader(params.Encode()), &result)
	if err != nil || string(result["ok"]) != "true" {
		return nil, errors.New("Slack " + method + " failed. Verify the app and channel grants.")
	}
	return result, nil
}

func RunGitHubProvider(ctx context.Context, args []string, out, stderr io.Writer) int {
	if len(args) == 2 {
		configData, configErr := readEnrollmentFile(args[0], true)
		key, keyErr := readEnrollmentFile(args[1], true)
		var config GitHubConfig
		if configErr == nil && keyErr == nil && json.Unmarshal(configData, &config) == nil {
			token, err := (Service{}).IssueToken(ctx, config, key)
			if err == nil && writeOutput(out, token+"\n") == nil {
				return 0
			}
		}
	}
	_ = writeOutput(stderr, "GitHub App credential verification failed. Check the private files, installation, and grants.\n")
	return 1
}
