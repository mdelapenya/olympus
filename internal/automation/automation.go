// Package automation supervises one agent's Slack and PR receivers inside its
// sandbox. Notifications are data only. No chat or agent turn is started.
package automation

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/slacklisten"
	"github.com/mdelapenya/olympus/internal/teamwatch"
	"golang.org/x/sys/unix"
)

const helper = "/usr/share/sandbox/kit/team-context/scripts/pr-watch.sh"

type supervisor struct {
	root, member, app, repo, channel string
	slack                            atomic.Bool
	tokens                           map[string]string
	lastScan                         atomic.Int64
}

func (s *supervisor) deliver(channel, ts, thread, user string) error {
	// Slack supplies no message text to the inbox. Fetch the thread from Slack
	// before making any authorization decision.
	return privatejson.Write(filepath.Join(s.root, "inbox", "slack-"+channel+"-"+ts+".json"),
		map[string]string{"channel": channel, "ts": ts, "thread": thread, "user": user}, 0600)
}

func (s *supervisor) scan(ctx context.Context) bool {
	var out bytes.Buffer
	env := func(key string) string {
		switch key {
		case "PR_WATCH_ROSTER":
			return filepath.Join(s.root, "roster.tsv")
		case "PR_WATCH_REPOS":
			return s.repo
		case "PR_WATCH_HELPER":
			return helper
		}
		return ""
	}
	if teamwatch.Run(ctx, []string{"scan", s.member}, &out, io.Discard, teamwatch.Dependencies{Env: env}) != 0 {
		return false
	}
	notices := strings.FieldsFunc(out.String(), func(r rune) bool { return r == '\n' })
	if notices == nil {
		notices = []string{}
	}
	// Discovery errors are emitted as notices with exit status zero. Keep the
	// previous pending snapshot on errors, and report degraded health.
	for _, line := range notices {
		if strings.HasSuffix(line, " failed") {
			return false
		}
	}
	return privatejson.Write(filepath.Join(s.root, "inbox", "github.json"), notices, 0600) == nil
}

func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

func (s *supervisor) githubLoop(ctx context.Context) {
	for ctx.Err() == nil {
		interval := 30 * time.Second
		if s.scan(ctx) {
			s.lastScan.Store(time.Now().Unix())
			interval = 5 * time.Minute
		} else {
			s.lastScan.Store(0)
		}
		pause(ctx, interval)
	}
}

func (s *supervisor) slackLoop(ctx context.Context) {
	deps := slacklisten.Receiver(s.tokens["SLACK_APP_TOKEN"], s.tokens["SLACK_BOT_TOKEN"])
	deps.Connected = s.slack.Store
	deps.Deliver = s.deliver
	for ctx.Err() == nil {
		// A private channel marker delegates history only. Keep the durable socket and GitHub receiver.
		managed, _ := os.ReadFile(filepath.Join(s.root, "host-history"))
		deps.SocketOnly = s.channel != "" && strings.TrimSpace(string(managed)) == s.channel
		code := slacklisten.Run(ctx, []string{"300", s.channel}, io.Discard, io.Discard, deps)
		if code != 0 && code != 3 {
			pause(ctx, 30*time.Second)
		}
	}
}

type status struct {
	Fingerprint   string
	Slack, GitHub bool
}

func (s *supervisor) serve(ctx context.Context, socket, fingerprint string) int {
	// A kernel lock is released even on an unclean shutdown. Only the lock
	// holder may replace a stale control socket or start a network receiver.
	lock, err := os.Open(s.root)
	if err != nil {
		return 1
	}
	defer lock.Close()
	if unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil {
		return 1
	}
	_ = os.Remove(socket)
	listener, err := net.Listen("unix", socket)
	if err != nil {
		return 1
	}
	defer listener.Close()
	stop := context.AfterFunc(ctx, func() { listener.Close() })
	defer stop()
	if s.app != "" {
		roster := filepath.Join(s.root, "roster.tsv")
		tmp, err := os.CreateTemp(s.root, ".roster-*")
		if err != nil {
			return 1
		}
		defer os.Remove(tmp.Name())
		_, err = fmt.Fprintf(tmp, "member\tapp\n%s\t%s\n", s.member, strings.ToLower(s.app))
		if tmp.Close() != nil || err != nil || os.Rename(tmp.Name(), roster) != nil {
			return 1
		}
	}
	// Close the socket and finish in-flight PR checks before releasing the lock.
	ctx, cancel := context.WithCancel(ctx)
	var workers sync.WaitGroup
	defer workers.Wait()
	defer cancel()
	if s.app != "" {
		workers.Go(func() { s.githubLoop(ctx) })
	}
	workers.Go(func() { s.slackLoop(ctx) })
	for {
		conn, err := listener.Accept()
		if err != nil {
			return 1
		}
		conn.SetDeadline(time.Now().Add(2 * time.Second))
		json.NewEncoder(conn).Encode(status{Fingerprint: fingerprint, Slack: s.slack.Load(), GitHub: time.Now().Unix()-s.lastScan.Load() < 600})
		var request [1]byte
		n, _ := conn.Read(request[:])
		conn.Close()
		if n == 1 && request[0] == 'X' {
			return 0
		}
	}
}

func probe(socket, fingerprint string, replace bool) string {
	conn, err := net.DialTimeout("unix", socket, time.Second)
	if err != nil {
		return "stopped"
	}
	defer conn.Close()
	conn.SetDeadline(time.Now().Add(2 * time.Second))
	var current status
	if json.NewDecoder(conn).Decode(&current) != nil {
		return "unresponsive"
	}
	if fingerprint != "" && current.Fingerprint != fingerprint {
		if replace {
			conn.Write([]byte("X"))
		}
		return "stale"
	}
	if !current.Slack && !current.GitHub {
		return "slack-and-github"
	}
	if !current.Slack {
		return "slack"
	}
	if !current.GitHub {
		return "github"
	}
	return "ready"
}

// Run controls the sandbox-local process. No Slack credential is written to
// disk. An upgrade or change of scoped placeholder requires a fresh process.
func Run(ctx context.Context, args []string) int {
	home, err := os.UserHomeDir()
	if err != nil {
		return 1
	}
	root := filepath.Join(home, ".local", "state", "olympus")
	socket := filepath.Join(root, "automation.sock")
	if len(args) == 1 && args[0] == "status" {
		fmt.Println(probe(socket, "", false))
		return 0
	}
	if len(args) == 2 && args[0] == "wait-inbox" {
		return waitInbox(ctx, root, args[1], os.Stdin)
	}
	if len(args) == 3 && args[0] == "inbox" {
		return inbox(ctx, root, socket, args[1], args[2])
	}
	if len(args) != 5 {
		return 2
	}
	if os.Getenv("SLACK_APP_TOKEN") == "" || os.Getenv("SLACK_BOT_TOKEN") == "" || strings.ContainsAny(strings.Join(args, ""), "\t\r\n") {
		return 2
	}
	s := supervisor{root: root, member: args[1], app: args[2], repo: args[3], channel: args[4]}

	exe, err := os.Executable()
	if err != nil {
		return 1
	}
	binary, err := os.ReadFile(exe)
	if err != nil {
		return 1
	}
	h := sha256.New()
	fmt.Fprintf(h, "%x:%q:%q:%q", sha256.Sum256(binary), args[1:], os.Getenv("SLACK_APP_TOKEN"), os.Getenv("SLACK_BOT_TOKEN"))
	fingerprint := fmt.Sprintf("%x", h.Sum(nil))
	switch args[0] {
	case "serve":
		// Keep scoped placeholders out of gh and the PR helper environment.
		s.tokens = make(map[string]string)
		for _, k := range []string{"SLACK_APP_TOKEN", "SLACK_BOT_TOKEN"} {
			s.tokens[k] = os.Getenv(k)
			os.Unsetenv(k)
		}
		return s.serve(ctx, socket, fingerprint)
	case "check":
		state := probe(socket, fingerprint, false)
		// A successful delivery or an idle timeout briefly rearms Slack.
		for range 10 {
			if state != "slack" || !pause(ctx, 500*time.Millisecond) {
				break
			}
			state = probe(socket, fingerprint, false)
		}
		fmt.Println(state)
		return 0
	case "listen":
		if args[2] != "" || probe(socket, "", false) != "stopped" {
			return 1
		}
	case "start":
	default:
		return 2
	}
	state := probe(socket, fingerprint, args[0] == "start")
	if state == "stale" {
		deadline := time.Now().Add(10 * time.Second)
		for time.Now().Before(deadline) {
			if !pause(ctx, 100*time.Millisecond) {
				return 1
			}
			state = probe(socket, fingerprint, false)
			if state != "stale" && state != "unresponsive" {
				break
			}
		}
	}
	if state == "stopped" {
		cmd := exec.Command(exe, append([]string{"automation", "serve"}, args[1:]...)...)
		cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
		cmd.Dir = s.root
		if cmd.Start() != nil {
			return 1
		}
		defer cmd.Process.Release()
	}
	for range 90 {
		if !pause(ctx, 500*time.Millisecond) {
			return 1
		}
		state = probe(socket, fingerprint, false)
		if args[0] == "listen" {
			return 0
		}
		if state == "ready" {
			break
		}
	}
	fmt.Println(state)
	return 0
}

// inbox attaches to the existing receiver or restores a Slack-only receiver
// after guest restart. Never replace a running receiver or rewrite its roster.
func inbox(ctx context.Context, root, socket, member, channel string) int {
	if channel == "" || strings.ContainsAny(channel, "/.*?[]\\") || os.MkdirAll(root, 0700) != nil {
		return 2
	}
	state := probe(socket, "", false)
	if state == "stopped" {
		if Run(ctx, []string{"listen", member, "", "", channel}) != 0 {
			return 1
		}
		state = probe(socket, "", false)
	}
	files, err := filepath.Glob(filepath.Join(root, "inbox", "slack-"+channel+"-*.json"))
	if err != nil {
		return 1
	}
	var refs []json.RawMessage
	for _, file := range files[max(0, len(files)-500):] {
		data, err := os.ReadFile(file)
		if err != nil || len(data) > 1024 || !json.Valid(data) {
			return 1
		}
		refs = append(refs, data)
	}
	if json.NewEncoder(os.Stdout).Encode(struct {
		Revision  string
		Connected bool
		Refs      []json.RawMessage
	}{revision(files), state == "ready" || state == "github", refs}) != nil {
		return 1
	}
	return 0
}

func revision(files []string) string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(strings.Join(files, "\x00"))))
}

// A changed reference set interrupts host sleep. This is only a wake hint.
// The timer and reconciliation still run when the transport is unavailable.
func waitInbox(ctx context.Context, root, channel string, in io.Reader) int {
	old, err := io.ReadAll(io.LimitReader(in, 65))
	if err != nil || len(old) != 64 || channel == "" || strings.ContainsAny(channel, "/.*?[]\\") {
		return 2
	}
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	for ctx.Err() == nil {
		files, err := filepath.Glob(filepath.Join(root, "inbox", "slack-"+channel+"-*.json"))
		if err != nil {
			return 1
		}
		if revision(files) != string(old) {
			return 0
		}
		if !pause(ctx, time.Second) {
			break
		}
	}
	return 3
}
