package slacklisten

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/slackwire"
)

var (
	botID     = regexp.MustCompile(`^U[A-Z0-9]+$`)
	userID    = regexp.MustCompile(`^[UW][A-Z0-9]+$`)
	timestamp = regexp.MustCompile(`^[0-9]+(\.[0-9]+)?$`)
	secrets   = regexp.MustCompile(`\b(?:xapp|xox[baprs])-\S+|sbx-cs-\S+|wss://\S+`)
)

type state interface {
	Read(bot string) (map[string]string, error)
	Write(bot string, cursors map[string]string) error
}

type fileState string

func (f fileState) path(bot string) string {
	return filepath.Join(string(f), "software-factory", "slack-listen.v3", bot+".json")
}

func (f fileState) Read(bot string) (map[string]string, error) {
	data, err := os.ReadFile(f.path(bot))
	if errors.Is(err, os.ErrNotExist) {
		return map[string]string{}, nil
	}
	if err != nil {
		return nil, err
	}
	var cursors map[string]string
	if json.Unmarshal(data, &cursors) != nil || cursors == nil {
		return nil, errors.New("invalid cursor file")
	}
	for channel, ts := range cursors {
		if !slackwire.ValidChannel(channel) || !timestamp.MatchString(ts) {
			return nil, errors.New("invalid cursor file")
		}
	}
	return cursors, nil
}

func (f fileState) Write(bot string, cursors map[string]string) error {
	return privatejson.Write(f.path(bot), cursors, 0600)
}

type Dependencies struct {
	// SocketOnly leaves history reconciliation to the host while retaining durable delivery before ACK.
	SocketOnly bool
	// Connected reports a working socket after the history recovery check.
	Connected func(bool)
	// Deliver persists a mention before advancing the cursor or acknowledging a
	// live packet. A recovered mention can also arrive live, so it must be idempotent.
	Deliver func(channel, timestamp, thread, user string) error
	getenv  func(string) string
	client  *http.Client
	dial    func(context.Context, string) (socket, error)
	state   state
	now     func() time.Time
	random  func() float64
	wait    func(context.Context, time.Duration)
	after   func(time.Duration) (<-chan time.Time, func())
}

type listener struct {
	Dependencies
	appToken, botToken string
	wakeOnly           bool
	channels           []string
	cursors            map[string]string
	user, bot          string
	failures           int
	last               string
	out, diag          io.Writer
}

func timer(duration time.Duration) (<-chan time.Time, func()) {
	t := time.NewTimer(duration)
	return t.C, func() { t.Stop() }
}

func Run(parent context.Context, args []string, out, diag io.Writer, d Dependencies) int {
	usage := func() int {
		fmt.Fprintln(diag, "usage: olympus slack listen <seconds: >0..7200> <channel-id>...")
		return 2
	}
	if len(args) < 2 {
		return usage()
	}
	seconds, err := strconv.ParseFloat(strings.TrimSpace(args[0]), 64)
	if err != nil || math.IsNaN(seconds) || seconds <= 0 || seconds > 7200 {
		return usage()
	}
	var channels []string
	seen := map[string]bool{}
	for _, channel := range args[1:] {
		if !slackwire.ValidChannel(channel) {
			return usage()
		}
		if !seen[channel] {
			channels = append(channels, channel)
			seen[channel] = true
		}
	}
	if d.getenv == nil {
		d.getenv = os.Getenv
	}
	if d.dial == nil {
		d.dial = dial
	}
	if d.now == nil {
		d.now = time.Now
	}
	if d.random == nil {
		d.random = rand.Float64
	}
	if d.after == nil {
		d.after = timer
	}
	if d.wait == nil {
		d.wait = func(ctx context.Context, duration time.Duration) {
			tick, stop := d.after(duration)
			defer stop()
			select {
			case <-ctx.Done():
			case <-tick:
			}
		}
	}
	d.client = slackwire.Client(d.client)
	l := listener{Dependencies: d, appToken: d.getenv("SLACK_APP_TOKEN"), botToken: d.getenv("SLACK_BOT_TOKEN"),
		wakeOnly: d.getenv("SLACK_LISTENER_WAKE_ONLY") == "1", channels: channels, last: "setup_incomplete", out: out, diag: diag}
	if l.appToken == "" || l.botToken == "" {
		return l.fail("missing SLACK_APP_TOKEN or SLACK_BOT_TOKEN; see " + readmePath())
	}
	if !l.wakeOnly && l.state == nil {
		root := d.getenv("XDG_STATE_HOME")
		if root == "" {
			home, err := os.UserHomeDir()
			if err != nil {
				return l.fail("state or runtime failure")
			}
			root = filepath.Join(home, ".local", "state")
		}
		l.state = fileState(root)
	}
	ctx, cancel := context.WithTimeout(parent, time.Duration(seconds*float64(time.Second)))
	defer cancel()
	return l.run(ctx)
}

func (l *listener) fail(message string) int {
	fmt.Fprintln(l.diag, "slack-listen: "+message)
	return 1
}

func (l *listener) retry(ctx context.Context, reason *failure) (int, bool) {
	if ctx.Err() != nil {
		return l.fail("deadline reached while unhealthy (" + l.last + ")"), false
	}
	if reason.fatal {
		return l.fail(reason.message), false
	}
	l.last = reason.message
	l.failures++
	if l.failures >= 5 {
		return l.fail(fmt.Sprintf("%d consecutive failures (%s)", l.failures, l.last)), false
	}
	base := min(30*time.Second, time.Second<<(l.failures-1))
	jitter := time.Duration(float64(min(250*time.Millisecond, base/4)) * max(0, min(1, l.random())))
	delay := max(min(30*time.Second, base+jitter), reason.after)
	fmt.Fprintf(l.diag, "slack-listen: %s; retry %d/5 in %dms\n", l.last, l.failures, (delay+time.Millisecond-1)/time.Millisecond)
	l.wait(ctx, delay)
	return 0, true
}

func (l *listener) get(ctx context.Context, method, token string) (response, int) {
	for ctx.Err() == nil {
		response, problem := l.api(ctx, method, token, nil)
		if problem == nil {
			return response, 0
		}
		if code, again := l.retry(ctx, problem); !again {
			return response, code
		}
	}
	return response{}, l.fail("deadline reached while unhealthy (" + l.last + ")")
}

func (l *listener) run(ctx context.Context) int {
	me, code := l.get(ctx, "auth.test", l.botToken)
	if code != 0 {
		return code
	}
	if !botID.MatchString(me.User) {
		return l.fail("auth.test invalid_bot_identity")
	}
	l.user, l.bot = me.User, me.Bot
	l.cursors = map[string]string{}
	if !l.wakeOnly {
		saved, err := l.state.Read(l.user)
		if err != nil || saved == nil {
			return l.fail("state or runtime failure")
		}
		l.cursors = saved
	}
	for _, channel := range l.channels {
		if saved, ok := l.cursors[channel]; ok {
			if !timestamp.MatchString(saved) {
				return l.fail("state or runtime failure")
			}
		} else {
			l.cursors[channel] = slackTime(l.now().Add(-10 * time.Minute))
		}
	}
	if !l.wakeOnly && l.state.Write(l.user, l.cursors) != nil {
		return l.fail("state or runtime failure")
	}
	for {
		opened, code := l.get(ctx, "apps.connections.open", l.appToken)
		if code != 0 {
			return code
		}
		if !validTicket(opened.URL) {
			return l.fail("apps.connections.open invalid_socket_url")
		}
		code, problem := l.receive(ctx, opened.URL)
		if problem == nil {
			return code
		}
		if code, again := l.retry(ctx, problem); !again {
			return code
		}
	}
}

func slackTime(t time.Time) string {
	return strconv.FormatFloat(float64(t.UnixMilli())/1000, 'f', -1, 64)
}

func number(s string) float64 {
	v, _ := strconv.ParseFloat(s, 64)
	return v
}

func (l *listener) eligible(e event) bool {
	if !slices.Contains(l.channels, e.Channel) {
		return false
	}
	saved, ok := l.cursors[e.Channel]
	return ok && timestamp.MatchString(e.TS) && number(e.TS) > number(saved) && e.User != l.user && (l.bot == "" || e.Bot != l.bot)
}

func oldest(a, b event) event {
	if a.TS == "" || (b.TS != "" && number(b.TS) < number(a.TS)) {
		return b
	}
	return a
}

func (l *listener) history(ctx context.Context, recovered map[string]string) (event, *failure) {
	var first event
	latest := slackTime(l.now())
	for _, channel := range l.channels {
		cursor := ""
		visited := map[string]bool{}
		for {
			params := url.Values{"channel": {channel}, "oldest": {l.cursors[channel]}, "latest": {latest}, "limit": {"200"}}
			if cursor != "" {
				params.Set("cursor", cursor)
			}
			page, problem := l.api(ctx, "conversations.history", l.botToken, params)
			if problem != nil {
				return event{}, problem
			}
			if page.Messages == nil {
				return event{}, permanent("conversations.history invalid_messages")
			}
			for _, e := range page.Messages {
				e.Channel = channel
				if e.Bot == "" && e.Subtype != "bot_message" && strings.Contains(e.Text, "<@"+l.user+">") && l.eligible(e) {
					// The durable receiver can drain every page during the same
					// connection. Interactive callers still consume one event.
					if l.Deliver != nil {
						if err := l.persist(e); err != nil {
							return event{}, permanent("writing delivery failed")
						}
						if number(e.TS) > number(recovered[channel]) {
							recovered[channel] = e.TS
						}
					}
					first = oldest(first, e)
				}
			}
			cursor = strings.TrimSpace(page.Metadata.Cursor)
			if (page.More && cursor == "") || visited[cursor] {
				return event{}, permanent("conversations.history incomplete_pagination")
			}
			if cursor == "" {
				break
			}
			visited[cursor] = true
		}
	}
	return first, nil
}

func (l *listener) persist(e event) error {
	if l.Deliver == nil || !l.eligible(e) {
		return nil
	}
	thread, user := e.Thread, e.User
	if !timestamp.MatchString(thread) {
		thread = e.TS
	}
	if !userID.MatchString(user) {
		user = "?"
	}
	return l.Deliver(e.Channel, e.TS, thread, user)
}

func (l *listener) report(e event) int {
	if l.wakeOnly {
		if _, err := fmt.Fprintln(l.out, "wake"); err != nil {
			return l.fail("writing delivery failed")
		}
		return 0
	}
	if l.persist(e) != nil {
		return l.fail("writing delivery failed")
	}
	if number(e.TS) > number(l.cursors[e.Channel]) {
		l.cursors[e.Channel] = e.TS
	}
	if l.state.Write(l.user, l.cursors) != nil {
		return l.fail("state write failed")
	}
	thread, user := e.Thread, e.User
	if !timestamp.MatchString(thread) {
		thread = e.TS
	}
	if !userID.MatchString(user) {
		user = "?"
	}
	if _, err := fmt.Fprintf(l.out, "mention channel=%s ts=%s thread=%s user=%s text=%s\n", e.Channel, e.TS, thread, user, l.redact(e.Text)); err != nil {
		return l.fail("writing delivery failed")
	}
	return 0
}

func (l *listener) redact(text string) string {
	for _, token := range []string{l.appToken, l.botToken} {
		text = strings.ReplaceAll(text, token, "[redacted]")
	}
	text = secrets.ReplaceAllString(text, "[redacted]")
	var line strings.Builder
	space := false
	for _, r := range text {
		if unicode.IsSpace(r) || r < 32 || r == 127 || r == '\ufeff' {
			if !space {
				line.WriteByte(' ')
			}
			space = true
		} else {
			line.WriteRune(r)
			space = false
		}
	}
	units := utf16.Encode([]rune(line.String()))
	if len(units) > 300 {
		units = units[:300]
	}
	return string(utf16.Decode(units))
}

func readmePath() string {
	if executable, err := os.Executable(); err == nil {
		path := filepath.Join(filepath.Dir(executable), "README.md")
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	if path, err := filepath.Abs("kits/slack-socket-mode/README.md"); err == nil {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return "https://github.com/mdelapenya/olympus/blob/main/kits/slack-socket-mode/README.md"
}

// Receiver supplies only the two runtime credentials to an unattended listener.
// Interactive options (such as wake-only mode) must not disable delivery.
func Receiver(app, bot string) Dependencies {
	return Dependencies{getenv: func(key string) string {
		switch key {
		case "SLACK_APP_TOKEN":
			return app
		case "SLACK_BOT_TOKEN":
			return bot
		}
		return ""
	}}
}
