package slackpost

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestPost(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
		calls++
		if r.Method != "POST" || r.Header.Get("Authorization") != "Bearer secret" || r.Header.Get("Content-Type") != "application/json" {
			t.Error("request headers")
		}
		deadline, ok := r.Context().Deadline()
		if !ok || time.Until(deadline) > 10*time.Second || time.Until(deadline) < 8*time.Second {
			t.Error("deadline")
		}
		var body map[string]any
		if json.NewDecoder(r.Body).Decode(&body) != nil || body["channel"] != "C123" || body["text"] != "hello" || body["thread_ts"] != "1.2" || body["mrkdwn"] != false || body["unfurl_links"] != false || body["unfurl_media"] != false {
			t.Errorf("body: %v", body)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"ts":"3.4"}`)), Header: make(http.Header)}, nil
	})}
	var out, errs bytes.Buffer
	code := Run(context.Background(), []string{"C123", "1.2"}, strings.NewReader(" \ufeffhello\n"), &out, &errs, Dependencies{Token: "secret", Client: client})
	if code != 0 || out.String() != "3.4\n" || errs.Len() != 0 || calls != 1 {
		t.Fatalf("%d %q %q %d", code, out.String(), errs.String(), calls)
	}
}
func TestFailures(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		args                  []string
		token, text, response string
		status, want          int
		calls                 int
	}{
		{"channel", []string{"bad"}, "secret", "hello", "", 200, 2, 0}, {"thread", []string{"C1", "bad"}, "secret", "hello", "", 200, 2, 0}, {"token", []string{"C1"}, "", "hello", "", 200, 2, 0}, {"empty", []string{"C1"}, "secret", "  ", "", 200, 1, 0}, {"utf16", []string{"C1"}, "secret", strings.Repeat("😀", 2001), "", 200, 1, 0}, {"malformed", []string{"C1"}, "secret", "hello", `{"ok":true,"ts":"1.2"} garbage`, 200, 1, 1}, {"api", []string{"C1"}, "secret", "hello", `{"ok":false}`, 200, 1, 1}, {"redirect", []string{"C1"}, "secret", "hello", `{"ok":true,"ts":"1.2"}`, 302, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := 0
			client := &http.Client{Transport: transport(func(r *http.Request) (*http.Response, error) {
				calls++
				return &http.Response{StatusCode: tc.status, Header: http.Header{"Location": []string{"https://elsewhere.invalid"}}, Body: io.NopCloser(strings.NewReader(tc.response))}, nil
			})}
			var out, err bytes.Buffer
			got := Run(context.Background(), tc.args, strings.NewReader(tc.text), &out, &err, Dependencies{Token: tc.token, Client: client})
			if got != tc.want || calls != tc.calls || out.Len() != 0 || strings.Contains(err.String(), "secret") || strings.Contains(err.String(), "hello") {
				t.Fatalf("code=%d calls=%d out=%q err=%q", got, calls, out.String(), err.String())
			}
		})
	}
}

func TestPostCancelsWithInputPipeOpen(t *testing.T) {
	reader, writer := io.Pipe()
	defer reader.Close()
	defer writer.Close()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	calls := make(chan struct{}, 1)
	client := &http.Client{Transport: transport(func(*http.Request) (*http.Response, error) {
		calls <- struct{}{}
		return nil, context.Canceled
	})}
	var out, diag bytes.Buffer
	done := make(chan int, 1)
	go func() {
		done <- Run(ctx, []string{"C123"}, reader, &out, &diag, Dependencies{Token: "secret", Client: client})
	}()
	written := make(chan error, 1)
	go func() {
		_, err := io.WriteString(writer, "partial message")
		written <- err
	}()
	select {
	case err := <-written:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("post did not read the pipe")
	}

	cancel()
	select {
	case code := <-done:
		if code != 1 || out.Len() != 0 || !strings.Contains(diag.String(), "Slack post failed.") {
			t.Fatalf("code=%d stdout=%q stderr=%q", code, &out, &diag)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("post waited for EOF after cancellation")
	}
	select {
	case <-calls:
		t.Fatal("post sent a request after cancellation")
	default:
	}
}

type rejectedTimestamp struct{}

func (rejectedTimestamp) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestPostTimestampWriteFailure(t *testing.T) {
	calls := 0
	client := &http.Client{Transport: transport(func(*http.Request) (*http.Response, error) {
		calls++
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"ts":"3.4"}`))}, nil
	})}
	var stderr bytes.Buffer
	got := Run(context.Background(), []string{"C123"}, strings.NewReader("message"), rejectedTimestamp{}, &stderr, Dependencies{Token: "secret", Client: client})
	if got != 1 || calls != 1 || stderr.String() != "slack-post: Slack accepted the message, but writing the timestamp failed\n" {
		t.Fatalf("exit %d, requests %d, stderr %q", got, calls, stderr.String())
	}
}

func TestPostTimestampBrokenStdout(t *testing.T) {
	const subprocess = "OLYMPUS_TEST_SLACK_BROKEN_STDOUT"
	if os.Getenv(subprocess) == "1" {
		calls := 0
		client := &http.Client{Transport: transport(func(*http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"ok":true,"ts":"3.4"}`))}, nil
		})}
		code := Run(context.Background(), []string{"C123"}, strings.NewReader("message"), os.Stdout, os.Stderr, Dependencies{Token: "fixture", Client: client})
		if calls != 1 {
			os.Exit(91)
		}
		os.Exit(code)
	}

	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer writer.Close()
	if err := reader.Close(); err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestPostTimestampBrokenStdout$")
	cmd.Env = append(os.Environ(), subprocess+"=1")
	cmd.Stdout = writer
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	exitErr, ok := cmd.Run().(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 1 || stderr.String() != "slack-post: Slack accepted the message, but writing the timestamp failed\n" {
		t.Fatalf("exit=%v, stderr=%q", exitErr, &stderr)
	}
}
