package sandboxinventory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/coder/websocket/wsjson"
	sandbox "github.com/docker/sandbox-sdk/go"
)

func TestNoRetryAfterAmbiguousProcessFailure(t *testing.T) {
	start := sandbox.Error{Method: "POST", Path: "/v0/sandboxes/one/processes", StatusCode: 501, Code: sandbox.ErrorCodeUnimplemented}
	if !errors.Is(processError("one", &start), ErrNoProcesses) {
		t.Fatal("missing foreground fallback")
	}
	follow := start
	follow.Path += "/two/interact"
	denied := start
	denied.StatusCode = 403
	for _, err := range []error{nil, context.DeadlineExceeded, &follow, &denied, &sandbox.ExitError{}} {
		if processError("one", err) != err {
			t.Fatalf("unexpected retry for %T", err)
		}
	}
	if processError("two", &start) != &start {
		t.Fatal("wrong sandbox accepted")
	}
}

func TestScopedBindings(t *testing.T) {
	for _, owner := range []string{"one", "other"} {
		t.Run(owner, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /v0/features", func(w http.ResponseWriter, r *http.Request) {
				fmt.Fprint(w, `{"actions":{"secret.list":{"served":true}}}`)
			})
			mux.HandleFunc("GET /v0/secrets", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("filter") != "sandbox_id=one" {
					t.Error("unscoped request")
				}
				fmt.Fprintf(w, `{"secrets":[{"id":"s","sandbox_id":%q,"type":"custom","injection":{"env_var":"KEY"},"placeholder":"sbx-cs-demo"}]}`, owner)
			})
			got, err := bindings(t.Context(), testClient(t, mux), "one")
			if owner != "one" {
				if err == nil || got != nil {
					t.Fatal("foreign binding accepted")
				}
			} else if err != nil || len(got) != 1 || got[0] != (Binding{Env: "KEY", Placeholder: "sbx-cs-demo"}) {
				t.Fatalf("unexpected bindings %v %v", got, err)
			}
		})
	}
}

func TestGuestProcess(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v0/features", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"actions":{"sandbox.get":{"served":true},"process.start":{"served":true},"process.interact":{"served":true}}}`)
	})
	mux.HandleFunc("GET /v0/sandboxes/one", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"id":"one","display_name":"worker","status":"running"}`)
	})
	mux.HandleFunc("POST /v0/sandboxes/one/processes", func(w http.ResponseWriter, r *http.Request) {
		var body struct{ Cmd []string }
		if json.NewDecoder(r.Body).Decode(&body) != nil || !slices.Equal(body.Cmd, []string{"sh", "-c", "cat"}) {
			t.Error("wrong argv")
		}
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{"id":"p","status":"running","last_stream_sequence":"0"}`)
	})
	mux.HandleFunc("GET /v0/sandboxes/one/processes/p/interact", func(w http.ResponseWriter, r *http.Request) {
		conn, err := websocket.Accept(w, r, &websocket.AcceptOptions{Subprotocols: []string{"sandboxes.v1"}})
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.CloseNow()
		var received []byte
		for {
			var frame struct {
				Stdin      []byte
				CloseStdin bool `json:"close_stdin"`
			}
			if err := wsjson.Read(r.Context(), conn, &frame); err != nil {
				t.Error(err)
				return
			}
			received = append(received, frame.Stdin...)
			if frame.CloseStdin {
				break
			}
		}
		if string(received) != "probe" {
			t.Error("missing probe stdin")
		}
		for _, frame := range []string{`{"chunk":{"stream":"stdout","data":"cHJvYmU=","stream_sequence":"1"}}`, `{"exited":{"exit_code":0,"reason":"exited"}}`} {
			if err := conn.Write(r.Context(), websocket.MessageText, []byte(frame)); err != nil {
				t.Error(err)
				return
			}
		}
	})
	client := testClient(t, mux)
	original := localClient
	localClient = func() (*sandbox.Client, error) { return client, nil }
	defer func() { localClient = original }()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	var output bytes.Buffer
	if _, err := Target(ctx, "replacement", "one"); err == nil {
		t.Fatal("different sandbox accepted")
	}
	err := Run(ctx, "worker", "one", []string{"sh", "-c", "cat"}, nil, strings.NewReader("probe"), &output, io.Discard)
	if err != nil || output.String() != "probe" {
		t.Fatalf("output %q, err %v", output.String(), err)
	}
}
