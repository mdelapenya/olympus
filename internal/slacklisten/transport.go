package slacklisten

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/coder/websocket"
	"github.com/mdelapenya/olympus/internal/slackwire"
)

type socket interface {
	Read(context.Context) ([]byte, error)
	Ack(context.Context, json.RawMessage) error
	Close()
}

type connection struct{ *websocket.Conn }

func (c connection) Read(ctx context.Context) ([]byte, error) {
	_, data, err := c.Conn.Read(ctx)
	return data, err
}

func (c connection) Ack(ctx context.Context, id json.RawMessage) error {
	data, err := json.Marshal(struct {
		ID json.RawMessage `json:"envelope_id"`
	}{id})
	if err != nil {
		return err
	}
	return c.Conn.Write(ctx, websocket.MessageText, data)
}

func (c connection) Close() { _ = c.CloseNow() }

func dial(ctx context.Context, ticket string) (socket, error) {
	c, _, err := websocket.Dial(ctx, ticket, &websocket.DialOptions{HTTPClient: slackwire.Client(nil)})
	if err != nil {
		return nil, err
	}
	c.SetReadLimit(1 << 20)
	return connection{c}, nil
}

func validTicket(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "wss" || u.User != nil || u.Fragment != "" {
		return false
	}
	switch strings.ToLower(u.Host) {
	case "wss-primary.slack.com", "wss-primary.slack.com:443", "wss-backup.slack.com", "wss-backup.slack.com:443":
		return true
	}
	return false
}

type event struct {
	Type    string
	Channel string
	TS      string
	Thread  string `json:"thread_ts"`
	User    string
	Bot     string `json:"bot_id"`
	Subtype string
	Text    string
}

type response struct {
	OK       *bool
	Error    string
	User     string `json:"user_id"`
	Bot      string `json:"bot_id"`
	URL      string
	Messages []event
	More     bool `json:"has_more"`
	Metadata struct {
		Cursor string `json:"next_cursor"`
	} `json:"response_metadata"`
}

type failure struct {
	message string
	fatal   bool
	after   time.Duration
}

func permanent(message string) *failure { return &failure{message: message, fatal: true} }

func retryAfter(value string, now time.Time) time.Duration {
	if seconds, err := strconv.ParseFloat(strings.TrimSpace(value), 64); err == nil && seconds > 0 {
		// The maximum invocation is two hours, so even extreme values cannot overflow.
		return time.Duration(min(seconds, 7200) * float64(time.Second))
	}
	if date, err := http.ParseTime(value); err == nil {
		return max(0, min(date.Sub(now), 2*time.Hour))
	}
	return 0
}

func (l *listener) api(ctx context.Context, method, token string, params url.Values) (response, *failure) {
	var data response
	request, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://slack.com/api/"+method, strings.NewReader(params.Encode()))
	if err != nil {
		return data, permanent(method + " transport_or_response_error")
	}
	request.Header.Set("Authorization", "Bearer "+token)
	request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	res, err := l.client.Do(request)
	problem := &failure{message: method + " transport_or_response_error"}
	if err != nil {
		return data, problem
	}
	defer res.Body.Close()
	problem.after = retryAfter(res.Header.Get("Retry-After"), l.now())
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		problem.message = fmt.Sprintf("%s HTTP %d", method, res.StatusCode)
		problem.fatal = res.StatusCode >= 400 && res.StatusCode < 500 && res.StatusCode != 429
		return data, problem
	}
	body, err := slackwire.ReadResponse(res.Body, 8<<20)
	if err != nil || json.Unmarshal(body, &data) != nil || data.OK == nil {
		return data, problem
	}
	if *data.OK {
		return data, nil
	}
	switch data.Error {
	case "invalid_auth", "not_authed", "token_revoked", "account_inactive", "missing_scope",
		"not_allowed_token_type", "link_disabled", "channel_not_found", "not_in_channel":
		problem.fatal = true
	case "ratelimited", "restricted_action", "request_timeout", "internal_error", "service_unavailable", "fatal_error":
	default:
		data.Error = "slack_api_error"
	}
	problem.message = method + " " + data.Error
	return data, problem
}
