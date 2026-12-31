// Package teamlan exposes only explicitly enrolled T3 environments on a
// pinned private LAN. T3 remains responsible for authentication and pairing.
package teamlan

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"time"
)

const discovery = "/.well-known/t3/environment"

var identity = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,127}$`)
var unavailable = errors.New("T3 identity or transport unavailable")

// Check the exact connection we will forward. No redirect, HTTP proxy or
// second dial can change the upstream between verification and handoff.
func identify(c net.Conn, expected string) error { return identifyWithin(c, expected, 5*time.Second) }

func identifyWithin(c net.Conn, expected string, timeout time.Duration) error {
	if !identity.MatchString(expected) {
		return unavailable
	}
	if err := c.SetDeadline(time.Now().Add(timeout)); err != nil {
		return err
	}
	defer c.SetDeadline(time.Time{})
	req, err := http.NewRequest("GET", "http://127.0.0.1"+discovery, nil)
	if err != nil || req.Write(c) != nil {
		return unavailable
	}
	reader := bufio.NewReader(c)
	res, err := http.ReadResponse(reader, req)
	if err != nil {
		return unavailable
	}
	defer res.Body.Close()
	if res.StatusCode != 200 || res.Close {
		return unavailable
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, 65537))
	var env struct {
		EnvironmentID string `json:"environmentId"`
	}
	if err != nil || len(data) > 65536 || json.Unmarshal(data, &env) != nil || env.EnvironmentID != expected || reader.Buffered() != 0 {
		return unavailable
	}
	return nil
}

// Stream is invoked over an authenticated foreground SSH session. No guest
// listener or detached forwarding process survives a disconnect.
func Stream(ctx context.Context, expected string, in io.Reader, out io.Writer) error {
	home, err := os.UserHomeDir()
	if err != nil {
		return unavailable
	}
	data, err := os.ReadFile(filepath.Join(home, ".t3", "userdata", "server-runtime.json"))
	var runtime struct{ Port int }
	if err != nil || json.Unmarshal(data, &runtime) != nil || (runtime.Port != 3773 && runtime.Port != 38733) {
		return unavailable
	}
	dial := net.Dialer{Timeout: 3 * time.Second}
	c, err := dial.DialContext(ctx, "tcp4", fmt.Sprintf("127.0.0.1:%d", runtime.Port))
	if err != nil {
		return unavailable
	}
	defer c.Close()
	if identify(c, expected) != nil {
		return unavailable
	}
	done := make(chan error, 2)
	go func() { _, err := io.Copy(c, in); done <- err }()
	go func() { _, err := io.Copy(out, c); done <- err }()
	select {
	case err := <-done:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}
