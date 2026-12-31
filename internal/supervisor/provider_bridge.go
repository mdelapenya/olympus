package supervisor

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/slackwire"
)

// providerBridge carries no Authorization header over the transport. The
// operator pins the guest and supplies its repository and channel separately.
type providerBridge struct{ path, guest, repo string }
type providerRequest struct {
	Method, URL string
	Body        json.RawMessage
}
type providerResponse struct {
	Remaining, Reset string
	RetryAfter       string
	SlackDate        string
	Status           int
	Body             json.RawMessage
}

func (b providerBridge) RoundTrip(req *http.Request) (*http.Response, error) {
	r := providerRequest{Method: req.Method, URL: req.URL.String()}
	if req.Body != nil && req.Body != http.NoBody {
		defer req.Body.Close()
		body, err := slackwire.ReadResponse(req.Body, 256<<10)
		if err != nil {
			return nil, unavailable
		}
		if len(body) > 0 {
			r.Body = body
		}
	}
	raw, err := json.Marshal(r)
	if err != nil {
		return nil, unavailable
	}
	cmd := transport(req.Context(), b.path, b.guest)
	if b.repo != "" {
		cmd.Args = append(cmd.Args, b.repo)
	}
	cmd.Stdin = bytes.NewReader(raw)
	pipe, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return nil, unavailable
	}
	raw, err = slackwire.ReadResponse(pipe, 9<<20)
	pipe.Close()
	var reply providerResponse
	if cmd.Wait() != nil || err != nil || json.Unmarshal(raw, &reply) != nil || reply.Status < 100 || reply.Status > 599 {
		return nil, unavailable
	}
	header := make(http.Header)
	header.Set("X-RateLimit-Remaining", reply.Remaining)
	header.Set("X-RateLimit-Reset", reply.Reset)
	if at := retryAfter(reply.RetryAfter, time.Now()); !at.IsZero() {
		header.Set("Retry-After", at.UTC().Format(http.TimeFormat))
	}
	if req.URL.String() == slack+"auth.test" && reply.SlackDate != "" {
		header.Set("Date", reply.SlackDate)
	}
	return &http.Response{StatusCode: reply.Status, Body: io.NopCloser(bytes.NewReader(reply.Body)), Header: header, Request: req}, nil
}

var reviewRead = regexp.MustCompile(`^/(pulls(/[0-9]+(/(reviews|comments))?)?|issues/[0-9]+(/comments)?|git/ref/heads/[a-zA-Z0-9_.-]+)$`)
var reviewWrite = regexp.MustCompile(`^/(pulls/[0-9]+/reviews|issues/[0-9]+/comments)$`)

func (r providerRequest) allowed(u *url.URL, repo, channel string) bool {
	if u.String() != r.URL || u.Scheme != "https" || u.User != nil || u.Fragment != "" || u.RawPath != "" || strings.Contains(u.Path, "..") {
		return false
	}
	if r.Method == "GET" && len(r.Body) != 0 {
		return false
	}
	if u.Host == "slack.com" {
		switch u.Path {
		case "/api/auth.test":
			return r.Method == "GET" && u.RawQuery == ""
		case "/api/conversations.info":
			return r.Method == "GET" && u.RawQuery == url.Values{"channel": {channel}}.Encode()
		case "/api/conversations.history", "/api/conversations.replies":
			return r.Method == "GET" && len(u.Query()["channel"]) == 1 && u.Query().Get("channel") == channel
		case "/api/chat.postMessage":
			var msg map[string]string
			return r.Method == "POST" && u.RawQuery == "" && json.Unmarshal(r.Body, &msg) == nil && msg["channel"] == channel && marker.MatchString(msg["text"])
		}
	}
	if u.Host != "api.github.com" {
		return false
	}
	if u.Path == "/graphql" {
		var query map[string]string
		return r.Method == "POST" && u.RawQuery == "" && json.Unmarshal(r.Body, &query) == nil && query["query"] == "{viewer{login}}"
	}
	route, ok := strings.CutPrefix(u.Path, "/repos/"+repo)
	return ok && (r.Method == "GET" && (route == "" && u.RawQuery == "" || reviewRead.MatchString(route)) || r.Method == "POST" && u.RawQuery == "" && reviewWrite.MatchString(route))
}

// ReviewAPI runs only behind the trusted foreground bridge.
func ReviewAPI(ctx context.Context, repo, channel, githubToken, bot string, in io.Reader, out io.Writer) error {
	var r providerRequest
	if json.NewDecoder(io.LimitReader(in, 512<<10)).Decode(&r) != nil {
		return invalid
	}
	if r.Method == "GET" && string(r.Body) == "null" {
		r.Body = nil
	}
	req, err := r.authorizedRequest(ctx, repo, channel, githubToken, bot)
	if err != nil {
		return err
	}
	resp, err := slackwire.Client(&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return unavailable
	}
	defer resp.Body.Close()
	data, err := slackwire.ReadResponse(resp.Body, 8<<20)
	if resp.StatusCode/100 != 2 {
		data = json.RawMessage("null")
	} else if err != nil || !json.Valid(data) {
		return unavailable
	}
	date := ""
	if r.URL == slack+"auth.test" && resp.StatusCode == http.StatusOK {
		date = slackOriginDate(resp.Header)
	}
	return json.NewEncoder(out).Encode(providerResponse{SlackDate: date, Remaining: resp.Header.Get("X-RateLimit-Remaining"), Reset: resp.Header.Get("X-RateLimit-Reset"), RetryAfter: resp.Header.Get("Retry-After"), Status: resp.StatusCode, Body: data})
}

// Validate and authenticate the exact request that will be sent.
func (r providerRequest) authorizedRequest(ctx context.Context, repo, channel, githubToken, bot string) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, r.Method, r.URL, bytes.NewReader(r.Body))
	if err != nil || !r.allowed(req.URL, repo, channel) {
		return nil, invalid
	}
	var token string
	switch req.URL.Host {
	case "slack.com":
		token = bot
	case "api.github.com":
		token = githubToken
	default:
		return nil, invalid
	}
	if token == "" {
		return nil, unavailable
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	return req, nil
}

// The bridge forwards one bounded auth.test origin Date and no cache headers.
func slackOriginDate(header http.Header) string {
	dates := header.Values("Date")
	if len(dates) != 1 || len(dates[0]) != len("Mon, 02 Jan 2006 15:04:05 GMT") || len(header.Values("Age")) != 0 || len(header.Values("Warning")) != 0 ||
		strings.Contains(strings.ToLower(header.Get("X-Cache")), "hit") {
		return ""
	}
	at, err := http.ParseTime(dates[0])
	if err != nil || at.UTC().Format(http.TimeFormat) != dates[0] {
		return ""
	}
	return dates[0]
}
