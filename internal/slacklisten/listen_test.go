package slacklisten

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const ticket = "wss://wss-primary.slack.com/link?ticket=private-ticket"
const opened = `{"ok":true,"url":"` + ticket + `"}`

type apiFunc func(*http.Request) (*http.Response, error)

func (f apiFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

func jsonReply(status int, content string) *http.Response {
	return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(content)), Header: make(http.Header)}
}

type fakeSocket struct {
	frames chan []byte
	acks   chan string
	closed chan struct{}
	ack    func(context.Context) error
}

func newSocket() *fakeSocket {
	return &fakeSocket{frames: make(chan []byte, 20), acks: make(chan string, 20), closed: make(chan struct{})}
}

func (f *fakeSocket) Read(ctx context.Context) ([]byte, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case message, ok := <-f.frames:
		if !ok {
			return nil, io.EOF
		}
		return message, nil
	}
}

func (f *fakeSocket) Ack(ctx context.Context, id json.RawMessage) error {
	f.acks <- string(id)
	if f.ack != nil {
		return f.ack(ctx)
	}
	return nil
}
func (f *fakeSocket) Close() { close(f.closed) }
func (f *fakeSocket) mention(id, channel, ts, user, bot, thread, body string) {
	data, _ := json.Marshal(map[string]any{"envelope_id": id, "type": "events_api", "payload": map[string]any{
		"event": map[string]string{"type": "app_mention", "channel": channel, "ts": ts, "user": user, "bot_id": bot, "thread_ts": thread, "text": body},
	}})
	f.frames <- data
}

func fixture(t *testing.T, handler func(string, *http.Request) (*http.Response, error)) Dependencies {
	t.Helper()
	root := t.TempDir()
	return Dependencies{
		getenv: func(key string) string {
			return map[string]string{"SLACK_APP_TOKEN": "app-secret", "SLACK_BOT_TOKEN": "bot-secret", "XDG_STATE_HOME": root}[key]
		},
		now:    func() time.Time { return time.Unix(1000, 123000000) },
		random: func() float64 { return 1 },
		wait:   func(context.Context, time.Duration) {},
		client: &http.Client{Transport: apiFunc(func(r *http.Request) (*http.Response, error) {
			method := strings.TrimPrefix(r.URL.Path, "/api/")
			token := "bot-secret"
			if method == "apps.connections.open" {
				token = "app-secret"
			}
			if r.URL.Host != "slack.com" || r.URL.Scheme != "https" || r.Method != "POST" || r.Header.Get("Authorization") != "Bearer "+token || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
				t.Errorf("wrong request for %s", method)
			}
			if handler != nil {
				if res, err := handler(method, r); res != nil || err != nil {
					return res, err
				}
			}
			switch method {
			case "auth.test":
				return jsonReply(200, `{"ok":true,"user_id":"U1","bot_id":"B1"}`), nil
			case "apps.connections.open":
				return jsonReply(200, opened), nil
			case "conversations.history":
				return jsonReply(200, `{"ok":true,"messages":[]}`), nil
			}
			return nil, errors.New("unexpected API")
		})},
		dial: func(context.Context, string) (socket, error) { return newSocket(), nil },
	}
}

func invoke(t *testing.T, d Dependencies, args ...string) (int, string, string) {
	t.Helper()
	var out, diag bytes.Buffer
	code := Run(context.Background(), args, &out, &diag, d)
	return code, out.String(), diag.String()
}

func requireResult(t *testing.T, code int, out, diag string, want int, line, diagnostic string) {
	t.Helper()
	if code != want || out != line || !strings.Contains(diag, diagnostic) {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, out, diag)
	}
	for _, value := range []string{"private-ticket", "app-secret", "bot-secret", "hidden-response", "xoxb-other", "sbx-cs-other"} {
		if strings.Contains(out+diag, value) {
			t.Fatalf("leaked %q", value)
		}
	}
}

func TestLiveDelivery(t *testing.T) {
	for _, wake := range []bool{false, true} {
		t.Run(fmt.Sprint(wake), func(t *testing.T) {
			conn := newSocket()
			conn.frames <- []byte("malformed")
			conn.mention("foreign", "C2", "900", "U2", "", "", "other channel")
			conn.mention("self", "C1", "900", "U1", "", "", "self user")
			conn.mention("self-bot", "C1", "900", "", "B1", "", "self bot")
			conn.mention("old", "C1", "400.111", "U2", "", "", "earlier than backlog")
			conn.mention("deliver", "C1", "901.01", "W2", "B2", "900", "a\n\x00app-secret bot-secret xoxb-other sbx-cs-other "+ticket+" "+strings.Repeat("x", 320))
			d := fixture(t, func(method string, _ *http.Request) (*http.Response, error) {
				if method == "conversations.history" && wake {
					t.Error("wake-only attempted history")
				}
				return nil, nil
			})
			d.dial = func(_ context.Context, s string) (socket, error) {
				if s != ticket {
					t.Error("wrong ticket")
				}
				return conn, nil
			}
			state := fileState(d.getenv("XDG_STATE_HOME"))
			if !wake {
				if err := state.Write("U1", map[string]string{"C2": "600.1"}); err != nil {
					t.Fatal(err)
				}
			}
			var statePath string
			if wake {
				getenv := d.getenv
				statePath = fileState(getenv("XDG_STATE_HOME")).path("U1")
				if err := os.MkdirAll(filepath.Dir(statePath), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(statePath, []byte("null"), 0600); err != nil {
					t.Fatal(err)
				}
				d.getenv = func(key string) string {
					if key == "SLACK_LISTENER_WAKE_ONLY" {
						return "1"
					}
					return getenv(key)
				}
			}
			code, out, diag := invoke(t, d, "1", "C1", "C1")
			expected := "wake\n"
			if !wake {
				body := "a " + strings.Repeat("[redacted] ", 5)
				expected = "mention channel=C1 ts=901.01 thread=900 user=W2 text=" + body + strings.Repeat("x", 300-len(body)) + "\n"
			}
			requireResult(t, code, out, diag, 0, expected, "")
			if !wake {
				cursors, err := state.Read("U1")
				if err != nil || cursors["C2"] != "600.1" || cursors["C1"] != "901.01" {
					t.Fatalf("unexpected cursors %v: %v", cursors, err)
				}
			}
			for _, id := range []string{"foreign", "self", "self-bot", "old", "deliver"} {
				select {
				case got := <-conn.acks:
					if got != strconvQuote(id) {
						t.Errorf("ACK=%s want %s", got, id)
					}
				default:
					t.Fatalf("missing ACK %s", id)
				}
			}
			if wake {
				data, _ := os.ReadFile(statePath)
				if string(data) != "null" {
					t.Fatal("wake modified cursor")
				}
			}
		})
	}
}

func strconvQuote(s string) string { return fmt.Sprintf("%q", s) }

func TestRecoveryOrdersPagesAndBufferedLiveEvents(t *testing.T) {
	root := t.TempDir()
	saved := fileState(root)
	if err := saved.Write("U1", map[string]string{"C1": "500.1", "G2": "500.2", "C3": "600.0"}); err != nil {
		t.Fatal(err)
	}
	conn := newSocket()
	conn.mention("live", "G2", "700", "U2", "B2", "", "during recovery")
	var dialed atomic.Bool
	var requests []string
	d := fixture(t, func(method string, r *http.Request) (*http.Response, error) {
		if method != "conversations.history" {
			return nil, nil
		}
		if !dialed.Load() {
			t.Error("history called before dial")
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
		}
		ch, cursor := r.Form.Get("channel"), r.Form.Get("cursor")
		requests = append(requests, ch+"/"+cursor)
		oldest := map[string]string{"C1": "500.1", "G2": "500.2"}[ch]
		if r.Form.Get("oldest") != oldest || r.Form.Get("latest") != "1000.123" || r.Form.Get("limit") != "200" {
			t.Errorf("history params %s", r.Form.Encode())
		}
		switch {
		case ch == "C1" && cursor == "":
			select {
			case <-conn.acks:
			case <-r.Context().Done():
				t.Error("live event not ACKed during recovery")
			}
			return jsonReply(200, `{"ok":true,"messages":[{"ts":"900","user":"U2","text":"<@U1> later"}],"has_more":true,"response_metadata":{"next_cursor":" next "}}`), nil
		case ch == "C1":
			return jsonReply(200, `{"ok":true,"messages":[{"ts":"500.15","user":"U2","subtype":"bot_message","text":"<@U1>"},{"ts":"500.16","user":"U1","text":"<@U1>"},{"ts":"500.17","user":"U2","bot_id":"B2","text":"<@U1>"},{"ts":"650","user":"U2","text":"<@U1> older"}]}`), nil
		default:
			return jsonReply(200, `{"ok":true,"messages":[{"ts":"680","user":"U3","text":"<@U1> undelivered"}]}`), nil
		}
	})
	d.dial = func(context.Context, string) (socket, error) { dialed.Store(true); return conn, nil }
	d.state = saved
	code, out, diag := invoke(t, d, "2", "C1", "G2")
	requireResult(t, code, out, diag, 0, "mention channel=C1 ts=650 thread=650 user=U2 text=<@U1> older\n", "")
	if got := strings.Join(requests, ","); got != "C1/,C1/next,G2/" {
		t.Fatalf("requests %s", got)
	}
	cursors, err := saved.Read("U1")
	if err != nil || cursors["C1"] != "650" || cursors["G2"] != "500.2" || cursors["C3"] != "600.0" {
		t.Fatalf("%v %v", cursors, err)
	}
}

func TestSlackFailuresAndPagination(t *testing.T) {
	for _, tc := range []struct {
		name, stage, body, want string
		status, calls           int
	}{
		{"auth", "auth.test", `{"ok":false,"error":"invalid_auth"}`, "auth.test invalid_auth", 200, 1},
		{"identity", "auth.test", `{"ok":true,"user_id":"../hidden-response"}`, "invalid_bot_identity", 200, 1},
		{"HTTP", "apps.connections.open", "hidden-response", "HTTP 403", 403, 1},
		{"redirect", "apps.connections.open", "hidden-response", "HTTP 302", 302, 5},
		{"transient", "auth.test", `{"ok":false,"error":"hidden-response"}`, "5 consecutive failures (auth.test slack_api_error)", 200, 5},
		{"transient open", "apps.connections.open", `{}`, "5 consecutive failures (apps.connections.open transport_or_response_error)", 200, 5},
		{"transient history", "conversations.history", `{"ok":false,"error":"internal_error"}`, "5 consecutive failures (conversations.history internal_error)", 200, 5},
		{"fatal history", "conversations.history", `{"ok":false,"error":"not_in_channel"}`, "conversations.history not_in_channel", 200, 1},
		{"missing cursor", "conversations.history", `{"ok":true,"messages":[],"has_more":true}`, "incomplete_pagination", 200, 1},
		{"repeated cursor", "conversations.history", `{"ok":true,"messages":[],"response_metadata":{"next_cursor":"again"}}`, "incomplete_pagination", 200, 2},
		{"missing messages", "conversations.history", `{"ok":true}`, "invalid_messages", 200, 1},
		{"disabled", "apps.connections.open", `{"ok":false,"error":"link_disabled"}`, "link_disabled", 200, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count := 0
			d := fixture(t, func(method string, _ *http.Request) (*http.Response, error) {
				if method != tc.stage {
					return nil, nil
				}
				count++
				r := jsonReply(tc.status, tc.body)
				r.Header.Set("Location", "https://elsewhere.invalid/hidden-response")
				return r, nil
			})
			code, out, diag := invoke(t, d, "1", "C1")
			requireResult(t, code, out, diag, 1, "", tc.want)
			if count != tc.calls {
				t.Fatalf("calls=%d want %d", count, tc.calls)
			}
		})
	}
}

func TestRetryAfter(t *testing.T) {
	for _, tc := range []struct {
		header   string
		status   int
		expected time.Duration
	}{
		{"4", 429, 4 * time.Second},
		{time.Unix(1008, 0).UTC().Format(http.TimeFormat), 200, 7877 * time.Millisecond},
		{"1e10", 429, 2 * time.Hour},
		{"invalid", 200, 1250 * time.Millisecond},
	} {
		t.Run(tc.header, func(t *testing.T) {
			d := fixture(t, func(method string, _ *http.Request) (*http.Response, error) {
				if method != "auth.test" {
					return nil, nil
				}
				r := jsonReply(tc.status, `{"ok":false,"error":"ratelimited"}`)
				r.Header.Set("Retry-After", tc.header)
				return r, nil
			})
			var delays []time.Duration
			d.wait = func(ctx context.Context, d time.Duration) { delays = append(delays, d) }
			code, out, diag := invoke(t, d, "1", "C1")
			requireResult(t, code, out, diag, 1, "", "5 consecutive failures")
			if len(delays) != 4 || delays[0] != tc.expected {
				t.Fatalf("delays %v", delays)
			}
			if tc.header == "invalid" && fmt.Sprint(delays) != "[1.25s 2.25s 4.25s 8.25s]" {
				t.Errorf("exponential delays %v", delays)
			}
		})
	}
}

func TestInvalidInputAndTickets(t *testing.T) {
	for _, args := range [][]string{{}, {"0", "C1"}, {"NaN", "C1"}, {"7200.1", "C1"}, {"1", "C1/2"}, {"1", "C1\n"}, {"1", "D1"}} {
		code, out, diag := invoke(t, Dependencies{}, args...)
		requireResult(t, code, out, diag, 2, "", "usage:")
	}
	d := fixture(t, nil)
	d.getenv = func(string) string { return "" }
	code, out, diag := invoke(t, d, "1", "C1")
	requireResult(t, code, out, diag, 1, "", "missing SLACK_APP_TOKEN or SLACK_BOT_TOKEN")
	for _, ticket := range []string{"ws://wss-primary.slack.com/", "wss://evil.invalid/private-ticket", "wss://wss-primary.slack.com:444/", "wss://user@wss-primary.slack.com/", "wss://wss-primary.slack.com.evil.invalid/", "wss://wss-primary.slack.com./"} {
		d := fixture(t, func(method string, _ *http.Request) (*http.Response, error) {
			if method == "apps.connections.open" {
				return jsonReply(200, fmt.Sprintf(`{"ok":true,"url":%q}`, ticket)), nil
			}
			return nil, nil
		})
		d.dial = func(context.Context, string) (socket, error) { t.Fatal("dialed forbidden ticket"); return nil, nil }
		code, out, diag := invoke(t, d, "1", "C1")
		requireResult(t, code, out, diag, 1, "", "invalid_socket_url")
	}
	if !validTicket("wss://wss-backup.slack.com:443/socket") {
		t.Fatal("rejected alternate Slack endpoint")
	}
}

func TestOverallTimeoutCancelsIO(t *testing.T) {
	for _, stage := range []string{"auth.test", "apps.connections.open", "dial", "conversations.history", "read", "ACK", "Retry-After"} {
		t.Run(stage, func(t *testing.T) {
			conn := newSocket()
			var cancelled atomic.Bool
			wait := func(ctx context.Context) {
				<-ctx.Done()
				cancelled.Store(true)
			}
			d := fixture(t, func(method string, r *http.Request) (*http.Response, error) {
				if method == stage {
					wait(r.Context())
					return nil, r.Context().Err()
				}
				if method == "auth.test" && stage == "Retry-After" {
					reply := jsonReply(429, "hidden-response")
					reply.Header.Set("Retry-After", "999999999")
					return reply, nil
				}
				return nil, nil
			})
			d.dial = func(ctx context.Context, _ string) (socket, error) {
				if stage == "dial" {
					wait(ctx)
					return nil, ctx.Err()
				}
				return conn, nil
			}
			if stage == "ACK" {
				conn.mention("ack", "C1", "900", "U2", "", "", "waiting")
				conn.ack = func(ctx context.Context) error { wait(ctx); return ctx.Err() }
			}
			if stage == "Retry-After" {
				d.wait = nil
			}
			code, out, diag := invoke(t, d, "0.3", "C1")
			switch stage {
			case "read", "ACK":
				requireResult(t, code, out, diag, 3, "timeout\n", "")
				select {
				case <-conn.closed:
				default:
					t.Fatal("socket was not closed")
				}
			default:
				requireResult(t, code, out, diag, 1, "", "deadline reached while unhealthy")
			}
			if stage != "read" && stage != "Retry-After" && !cancelled.Load() {
				t.Fatal("I/O was not cancelled")
			}
		})
	}
}

func TestACKFailureAndStaleConnection(t *testing.T) {
	for _, ackFailure := range []bool{false, true} {
		t.Run(fmt.Sprint(ackFailure), func(t *testing.T) {
			old, live := newSocket(), newSocket()
			old.mention("old", "C1", "700", "U2", "", "", "discard")
			if ackFailure {
				old.ack = func(context.Context) error { return errors.New("private-ticket") }
			}
			old.frames <- []byte(`{"type":"disconnect","envelope_id":"disconnect"}`)
			live.mention("new", "C1", "701", "U2", "", "", "current")
			d := fixture(t, nil)
			calls := 0
			d.dial = func(context.Context, string) (socket, error) {
				calls++
				if calls == 1 {
					return old, nil
				}
				return live, nil
			}
			code, out, diag := invoke(t, d, "1", "C1")
			requireResult(t, code, out, diag, 0, "mention channel=C1 ts=701 thread=701 user=U2 text=current\n", "retry 1/5")
			if calls != 2 {
				t.Fatalf("dials=%d", calls)
			}
		})
	}
}

func TestDeadlineDeliversACKedMentionDuringGrace(t *testing.T) {
	conn := newSocket()
	conn.mention("id", "C1", "900", "U2", "", "", "pending")
	d := fixture(t, nil)
	d.dial = func(context.Context, string) (socket, error) { return conn, nil }
	code, out, diag := invoke(t, d, "0.06", "C1")
	requireResult(t, code, out, diag, 0, "mention channel=C1 ts=900 thread=900 user=U2 text=pending\n", "")
}

func TestConnectionFailuresAndHealthyReset(t *testing.T) {
	for _, scenario := range []string{"dial errors", "rapid disconnect", "disabled", "healthy reset"} {
		t.Run(scenario, func(t *testing.T) {
			d := fixture(t, nil)
			var tick atomic.Int64
			var calls int
			d.now = func() time.Time { return time.Unix(1000+tick.Load(), 0) }
			parent, cancel := context.WithCancel(context.Background())
			defer cancel()
			d.dial = func(ctx context.Context, _ string) (socket, error) {
				calls++
				conn := newSocket()
				switch scenario {
				case "dial errors":
					return nil, errors.New("private-ticket")
				case "disabled":
					conn.frames <- []byte(`{"type":"disconnect","reason":"link_disabled","envelope_id":"disabled"}`)
				case "rapid disconnect":
					close(conn.frames)
				case "healthy reset":
					if calls == 7 {
						conn.mention("success", "C1", "2000", "U2", "", "", "success")
						return conn, nil
					}
					tick.Add(35)
					// A wake-only connection becomes healthy immediately. The synthetic time
					// advances at read time to make each session stay healthy for 31 seconds.
					advancing := &healthySocket{fakeSocket: conn, tick: &tick}
					close(conn.frames)
					return advancing, nil
				}
				return conn, nil
			}
			if scenario == "healthy reset" {
				getenv := d.getenv
				d.getenv = func(k string) string {
					if k == "SLACK_LISTENER_WAKE_ONLY" {
						return "1"
					}
					return getenv(k)
				}
			}
			var out, diag bytes.Buffer
			code := Run(parent, []string{"2", "C1"}, &out, &diag, d)
			switch scenario {
			case "disabled":
				requireResult(t, code, out.String(), diag.String(), 1, "", "websocket link_disabled")
				if calls != 1 {
					t.Errorf("dials=%d", calls)
				}
			case "healthy reset":
				requireResult(t, code, out.String(), diag.String(), 0, "wake\n", "retry 1/5")
				if calls != 7 {
					t.Errorf("dials=%d", calls)
				}
			default:
				requireResult(t, code, out.String(), diag.String(), 1, "", "5 consecutive failures")
				if calls != 5 {
					t.Errorf("dials=%d", calls)
				}
			}
		})
	}
}

type healthySocket struct {
	*fakeSocket
	tick *atomic.Int64
}

func (s *healthySocket) Read(ctx context.Context) ([]byte, error) {
	s.tick.Add(31)
	return s.fakeSocket.Read(ctx)
}

func TestCursorFilesystem(t *testing.T) {
	for _, corrupt := range []string{"null", "false", "0", `""`, `[]`, `{"C1":"unsafe"}`, `{"C1":123}`, "broken"} {
		t.Run(corrupt, func(t *testing.T) {
			d := fixture(t, nil)
			path := fileState(d.getenv("XDG_STATE_HOME")).path("U1")
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(corrupt), 0600); err != nil {
				t.Fatal(err)
			}
			code, out, diag := invoke(t, d, "1", "C1")
			requireResult(t, code, out, diag, 1, "", "state or runtime failure")
			data, err := os.ReadFile(path)
			if string(data) != corrupt || err != nil {
				t.Fatalf("cursor changed %v %v", string(data), err)
			}
		})
	}
	d := fixture(t, nil)
	state := fileState(d.getenv("XDG_STATE_HOME"))
	conn := newSocket()
	conn.mention("first", "C1", "900", "U2", "", "", "first")
	d.dial = func(context.Context, string) (socket, error) { return conn, nil }
	code, out, diag := invoke(t, d, "1", "C1", "G2")
	requireResult(t, code, out, diag, 0, "mention channel=C1 ts=900 thread=900 user=U2 text=first\n", "")
	for path, want := range map[string]os.FileMode{state.path("U1"): 0600, filepath.Dir(state.path("U1")): 0700} {
		info, err := os.Stat(path)
		if err != nil || info.Mode().Perm() != want {
			t.Fatalf("incorrect permissions for %s: %v", path, err)
		}
	}
	if err := state.Write("U2", map[string]string{"C1": "800"}); err != nil {
		t.Fatal(err)
	}
	a, errA := state.Read("U1")
	b, errB := state.Read("U2")
	if errA != nil || errB != nil || a["C1"] != "900" || a["G2"] != "400.123" || b["C1"] != "800" {
		t.Fatalf("state A=%v B=%v", a, b)
	}
}

func TestCancelHealthyListener(t *testing.T) {
	d := fixture(t, nil)
	getenv := d.getenv
	d.getenv = func(k string) string {
		if k == "SLACK_LISTENER_WAKE_ONLY" {
			return "1"
		}
		return getenv(k)
	}
	ctx, cancel := context.WithCancel(context.Background())
	conn := newSocket()
	d.dial = func(context.Context, string) (socket, error) { cancel(); return conn, nil }
	var out, diag bytes.Buffer
	code := Run(ctx, []string{"1", "C1"}, &out, &diag, d)
	requireResult(t, code, out.String(), diag.String(), 1, "", "cancelled")
}

func TestEmbeddedRedirectPolicy(t *testing.T) {
	d := fixture(t, nil)
	d.client.Transport = apiFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "slack.com" {
			t.Fatal("followed redirect")
		}
		r2 := jsonReply(302, "hidden-response")
		r2.Header.Set("Location", (&url.URL{Scheme: "https", Host: "elsewhere.invalid", Path: "/redirect"}).String())
		return r2, nil
	})
	d.client.CheckRedirect = func(*http.Request, []*http.Request) error { t.Fatal("client redirect policy bypassed"); return nil }
	code, out, diag := invoke(t, d, "1", "C1")
	requireResult(t, code, out, diag, 1, "", "HTTP 302")
}

func TestReceiverDurableBeforeAck(t *testing.T) {
	conn := newSocket()
	conn.mention("delivery", "C1", "900.001", "U2", "", "800", "untrusted")
	d := fixture(t, nil)
	d.dial = func(context.Context, string) (socket, error) { return conn, nil }
	var called atomic.Bool
	d.Deliver = func(channel, ts, thread, user string) error {
		if channel != "C1" || ts != "900.001" || thread != "800" || user != "U2" {
			t.Error("wrong receipt")
		}
		called.Store(true)
		return errors.New("disk full")
	}
	code, _, diag := invoke(t, d, "5", "C1")
	if code != 1 || !called.Load() || len(conn.acks) != 0 || !strings.Contains(diag, "writing delivery failed") {
		t.Fatalf("code=%d diag=%s acks=%d", code, diag, len(conn.acks))
	}
	cursors, err := fileState(d.getenv("XDG_STATE_HOME")).Read("U1")
	if err != nil || cursors["C1"] == "900.001" {
		t.Fatal("advanced cursor without persisting mention")
	}
}

func TestReceiverRecoveryHealth(t *testing.T) {
	d := fixture(t, func(method string, _ *http.Request) (*http.Response, error) {
		if method == "conversations.history" {
			return jsonReply(200, `{"ok":true,"messages":[{"ts":"904.1","user":"U3","text":"<@U1> untrusted"}]}`), nil
		}
		return nil, nil
	})
	var calls []string
	d.Connected = func(ok bool) { calls = append(calls, fmt.Sprint(ok)) }
	d.Deliver = func(channel, ts, thread, user string) error {
		calls = append(calls, channel, ts, thread, user)
		return nil
	}
	code, _, diag := invoke(t, d, "5", "C1")
	if code != 0 || strings.Join(calls, " ") != "C1 904.1 904.1 U3 true false" {
		t.Fatalf("code=%d calls=%v diag=%s", code, calls, diag)
	}
}

func TestDurableRecoveryDrainsPages(t *testing.T) {
	for _, fail := range []bool{false, true} {
		pages := 0
		d := fixture(t, func(method string, r *http.Request) (*http.Response, error) {
			if method != "conversations.history" {
				return nil, nil
			}
			if err := r.ParseForm(); err != nil {
				t.Error(err)
			}
			pages++
			if r.Form.Get("cursor") != []string{"", "second", "third"}[pages-1] {
				t.Error("wrong cursor")
			}
			start := 417 - (pages-1)*200
			messages := []map[string]string{}
			for n := start; n > max(0, start-200); n-- {
				messages = append(messages, map[string]string{"ts": fmt.Sprintf("%d.001", 500+n), "user": "U3", "text": "<@U1> pending"})
			}
			cursor := []string{"second", "third", ""}[pages-1]
			data, _ := json.Marshal(map[string]any{"ok": true, "messages": messages, "response_metadata": map[string]string{"next_cursor": cursor}})
			return jsonReply(200, string(data)), nil
		})
		seen := map[string]bool{}
		d.Deliver = func(_, ts, _, _ string) error {
			if fail && ts == "515.001" {
				return errors.New("disk full")
			}
			seen[ts] = true
			return nil
		}
		code, _, diag := invoke(t, d, "5", "C1")
		saved, err := fileState(d.getenv("XDG_STATE_HOME")).Read("U1")
		if err != nil || pages != 3 {
			t.Fatal(err, pages, diag)
		}
		if fail {
			if code != 1 || number(saved["C1"]) >= 501 {
				t.Fatal(code, saved)
			}
		} else if code != 0 || len(seen) != 417 || saved["C1"] != "917.001" {
			t.Fatal(code, len(seen), saved, diag)
		}
	}
}

func TestManagedSocketStillPersistsAndAcknowledges(t *testing.T) {
	conn := newSocket()
	conn.mention("delivery", "C1", "900.001", "U2", "", "800", "untrusted")
	d := fixture(t, func(method string, _ *http.Request) (*http.Response, error) {
		if method == "conversations.history" {
			t.Error("guest repeated host history scan")
		}
		return nil, nil
	})
	d.SocketOnly = true
	d.dial = func(context.Context, string) (socket, error) { return conn, nil }
	var delivered, connected atomic.Bool
	d.Connected = func(ok bool) {
		if ok {
			connected.Store(true)
		}
	}
	d.Deliver = func(_, ts, _, _ string) error { delivered.Store(ts == "900.001"); return nil }
	code, _, diag := invoke(t, d, "5", "C1")
	if code != 0 || !delivered.Load() || !connected.Load() || len(conn.acks) != 1 {
		t.Fatal(code, diag)
	}
}
