package slackpost

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/signal"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode/utf16"

	"github.com/mdelapenya/olympus/internal/slackwire"
)

var tsRE = regexp.MustCompile(`^[0-9]+\.[0-9]+$`)

type Dependencies struct {
	Token  string
	Client *http.Client
	URL    string
}

func Run(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer, d Dependencies) int {
	return post(ctx, args, in, out, errOut, d, false)
}
func post(ctx context.Context, args []string, in io.Reader, out, errOut io.Writer, d Dependencies, mention bool) int {
	if len(args) < 1 || !slackwire.ValidChannel(args[0]) || (len(args) > 1 && args[1] != "" && !tsRE.MatchString(args[1])) || d.Token == "" {
		fmt.Fprintln(errOut, "usage: SLACK_BOT_TOKEN=… olympus slack post CHANNEL-ID [THREAD-TS] < message.txt")
		return 2
	}
	fail := func() int {
		fmt.Fprintln(errOut, "Slack post failed. Check bot membership, identity and message length. Verify delivery before retrying.")
		return 1
	}
	b, e := readMessage(ctx, in)
	if e != nil || ctx.Err() != nil {
		return fail()
	}
	message := strings.Trim(string(b), "\u0009\u000a\u000b\u000c\u000d\u0020\u00a0\u1680\u2000\u2001\u2002\u2003\u2004\u2005\u2006\u2007\u2008\u2009\u200a\u2028\u2029\u202f\u205f\u3000\ufeff")
	if message == "" || len(utf16.Encode([]rune(message))) > 4000 {
		return fail()
	}
	payload := map[string]any{"channel": args[0], "text": message, "mrkdwn": mention, "unfurl_links": false, "unfurl_media": false}
	if len(args) > 1 && args[1] != "" {
		payload["thread_ts"] = args[1]
	}
	body, _ := json.Marshal(payload)
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	url := d.URL
	if url == "" {
		url = "https://slack.com/api/chat.postMessage"
	}
	req, e := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if e != nil {
		return fail()
	}
	req.Header.Set("Authorization", "Bearer "+d.Token)
	req.Header.Set("Content-Type", "application/json")
	client := slackwire.Client(d.Client)
	if ctx.Err() != nil {
		return fail()
	}
	resp, e := client.Do(req)
	if e != nil {
		return fail()
	}
	defer resp.Body.Close()
	var result struct {
		OK bool   `json:"ok"`
		TS string `json:"ts"`
	}
	response, readErr := slackwire.ReadResponse(resp.Body, 1<<20)
	if resp.StatusCode < 200 || resp.StatusCode >= 300 || readErr != nil || json.Unmarshal(response, &result) != nil || !result.OK || !tsRE.MatchString(result.TS) {
		return fail()
	}
	if file, ok := out.(*os.File); ok && file.Fd() == 1 {
		// Treat a closed stdout as a write error so stderr can report acceptance.
		brokenPipe := make(chan os.Signal, 1)
		signal.Notify(brokenPipe, syscall.SIGPIPE)
		defer signal.Stop(brokenPipe)
	}
	if _, err := fmt.Fprintln(out, result.TS); err != nil {
		fmt.Fprintln(errOut, "slack-post: Slack accepted the message, but writing the timestamp failed")
		return 1
	}
	return 0
}

func readMessage(ctx context.Context, in io.Reader) ([]byte, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	type readResult struct {
		data []byte
		err  error
	}
	result := make(chan readResult, 1)
	go func() {
		data, err := io.ReadAll(in)
		result <- readResult{data, err}
	}()
	select {
	case read := <-result:
		return read.data, read.err
	case <-ctx.Done():
		// Closing can unblock a pipe, but inherited stdin may remain in a
		// blocking system call until the process exits.
		if closer, ok := in.(io.Closer); ok {
			_ = closer.Close()
		}
		return nil, ctx.Err()
	}
}
