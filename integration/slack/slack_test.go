//go:build slackintegration

package slack_test

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/slacklisten"
	"github.com/mdelapenya/olympus/internal/slackpost"
	"github.com/mdelapenya/olympus/internal/supervisor"
	mock "github.com/mdelapenya/testcontainers-go-slack"
	"github.com/stretchr/testify/require"
	tc "github.com/testcontainers/testcontainers-go"
)

// Route the listener's Web API calls to the mapped container port. The first
// history response means the socket is open and the backlog has been sampled.
type workspaceTransport struct {
	endpoint *url.URL
	ready    chan struct{}
	once     sync.Once
}

func (w *workspaceTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Host != "slack.com" || !strings.HasPrefix(req.URL.Path, "/api/") {
		return nil, fmt.Errorf("unexpected Slack request")
	}
	r := req.Clone(req.Context())
	r.URL.Scheme, r.URL.Host = w.endpoint.Scheme, w.endpoint.Host
	// Preserve the original Host so slack-mock uses PUBLIC_URL for tickets.
	resp, err := http.DefaultTransport.RoundTrip(r)
	if err == nil && resp.StatusCode == 200 && r.URL.Path == "/api/conversations.history" {
		w.once.Do(func() { close(w.ready) })
	}
	return resp, err
}

func TestSlack(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
	defer cancel()
	image := os.Getenv("SLACK_MOCK_IMAGE")
	if image == "" {
		image = "olympus-slack-mock:integration"
	}
	// Only the test dialer changes the destination of the advertised ticket.
	c, err := mock.Run(ctx, image, tc.WithEnv(map[string]string{"PUBLIC_URL": "https://wss-primary.slack.com"}))
	tc.CleanupContainer(t, c)
	require.NoError(t, err)
	api, err := c.APIURL(ctx)
	require.NoError(t, err)
	endpoint, err := url.Parse(api)
	require.NoError(t, err)
	const channel = "C0GENERAL0"
	post := func(text string, args ...string) string {
		t.Helper()
		var out, diag bytes.Buffer
		code := slackpost.Run(ctx, append([]string{channel}, args...), strings.NewReader(text), &out, &diag, slackpost.Dependencies{Token: mock.BotToken, URL: api + "chat.postMessage"})
		require.Zerof(t, code, "%s", diag.String())
		return strings.TrimSpace(out.String())
	}
	parent := post("Village council")
	child := post("Meet in the agora", parent)
	messages, err := c.Messages(ctx, channel)
	require.NoError(t, err)
	thread := make(map[string]mock.Message)
	for _, m := range messages {
		thread[m.Timestamp] = m
	}
	require.Equal(t, "Village council", thread[parent].Text)
	require.Equal(t, "Meet in the agora", thread[child].Text)
	require.Equal(t, parent, thread[child].ThreadTS)

	t.Setenv("SLACK_BOT_TOKEN", mock.BotToken)
	t.Setenv("SLACK_APP_TOKEN", mock.AppToken)
	t.Setenv("XDG_STATE_HOME", t.TempDir())
	t.Setenv("SLACK_LISTENER_WAKE_ONLY", "0")
	transport := &workspaceTransport{endpoint: endpoint, ready: make(chan struct{})}
	deps := slacklisten.EmulatorDependencies(&http.Client{Transport: transport}, endpoint.Host)
	listen := func() string {
		var out, diag bytes.Buffer
		code := slacklisten.Run(ctx, []string{"15", channel}, &out, &diag, deps)
		return fmt.Sprintf("%d %s%s", code, out.String(), diag.String())
	}
	result := make(chan string, 1)
	var wg sync.WaitGroup
	wg.Add(1)
	go func() { defer wg.Done(); result <- listen() }()
	defer func() { cancel(); wg.Wait() }()
	select {
	case <-transport.ready:
	case msg := <-result:
		t.Fatalf("listener stopped before history: %s", msg)
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	const mention = "<@U0BOT00000> light the forge"
	sent, err := c.PostMessage(ctx, mock.Message{Channel: channel, Text: mention, ThreadTS: parent})
	require.NoError(t, err)
	got := <-result
	require.Contains(t, got, "0 mention channel="+channel+" ts="+sent.Timestamp+" thread="+parent)
	require.Contains(t, got, "text="+mention)
	// The listener samples history once with an exclusive, millisecond-resolution
	// upper bound. Docker's clock can be slightly ahead of the host.
	restart := func(ts string) {
		t.Helper()
		stamp, err := strconv.ParseFloat(ts, 64)
		require.NoError(t, err)
		require.Eventually(t, func() bool { return float64(time.Now().UnixMilli())/1000 > stamp }, 5*time.Second, 10*time.Millisecond)
		require.Contains(t, listen(), "0 mention channel="+channel+" ts="+ts)
	}
	// While disconnected, leave a top-level mention for history recovery.
	missed, err := c.PostMessage(ctx, mock.Message{Channel: channel, Text: "<@U0BOT00000> open the gates"})
	require.NoError(t, err)
	restart(missed.Timestamp)
	// The next restart must skip the already delivered top-level mention.
	next, err := c.PostMessage(ctx, mock.Message{Channel: channel, Text: "<@U0BOT00000> close the gates"})
	require.NoError(t, err)
	restart(next.Timestamp)
	sha := strings.Repeat("a", 40)
	request, err := c.PostMessage(ctx, mock.Message{Channel: channel, ThreadTS: parent, Text: "to: reader <@U0BOT00000> https://github.com/sample/service/pull/42 " + sha})
	require.NoError(t, err)
	policy := supervisor.Policy{Channel: channel, Workspace: "T1", Repo: "sample/service", Bot: "U0BOT00000", Handle: "reader", Sender: request.User, Since: time.Unix(1, 0)}
	for range 2 {
		receipts, err := supervisor.EmulatorRequests(ctx, policy, mock.BotToken, &http.Client{Transport: transport})
		require.NoError(t, err)
		require.Len(t, receipts, 1)
		r := receipts["T1/"+channel+"/"+request.Timestamp]
		require.Equal(t, parent, r.Thread)
		require.Equal(t, sha, r.Head)
		require.Equal(t, 42, r.PR)
	}
}
