package supervisor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
	"github.com/mdelapenya/olympus/internal/slackwire"
	"golang.org/x/sys/unix"
)

func Run(ctx context.Context, args []string, out, diag io.Writer) int {
	if len(args) != 2 || !filepath.IsAbs(args[1]) {
		fmt.Fprintln(diag, "usage: olympus team supervise start|status|pause|resume|drain /absolute/private/directory")
		return 2
	}
	if err := command(ctx, args[0], args[1], out); err != nil {
		fmt.Fprintln(diag, "supervisor:", err)
		return 1
	}
	return 0
}

var invalid = errors.New("check private directory, policy and journal version")

func command(ctx context.Context, op, dir string, out io.Writer) error {
	info, err := os.Lstat(dir)
	if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
		return invalid
	}
	path := filepath.Join(dir, "journal.json")
	pause := filepath.Join(dir, "paused")
	drain := filepath.Join(dir, "drain")
	exists := func(path string) bool { _, err := os.Lstat(path); return !os.IsNotExist(err) }
	paused := func() bool { return exists(pause) }
	switch op {
	case "pause":
		return privatejson.Write(pause, true, 0600)
	case "drain":
		return privatejson.Write(drain, true, 0600)
	case "resume":
		for _, path := range []string{drain, pause} {
			if err := os.Remove(path); err != nil && !os.IsNotExist(err) {
				return invalid
			}
		}
		return nil
	case "status", "start":
	default:
		return invalid
	}
	lock, err := os.Open(dir)
	if err != nil {
		return invalid
	}
	defer lock.Close()
	held := unix.Flock(int(lock.Fd()), unix.LOCK_EX|unix.LOCK_NB) != nil
	if held && op == "start" {
		return errors.New("supervisor lock unavailable")
	}
	var cfg Policy
	data, err := os.ReadFile(filepath.Join(dir, "policy.json"))
	if err != nil || json.Unmarshal(data, &cfg) != nil || !cfg.valid() {
		return invalid
	}
	state := Journal{Version: 1, Policy: cfg, Jobs: map[int]*Job{}, Receipts: map[string]Receipt{}, Writes: map[string]string{}}
	if data, err = os.ReadFile(path); !os.IsNotExist(err) {
		if err != nil || json.Unmarshal(data, &state) != nil || state.Version != 1 || state.Policy != cfg || state.Jobs == nil || state.Writes == nil || state.Receipts == nil {
			return invalid
		}
		for n, j := range state.Jobs {
			if j == nil || j.Number != n {
				return invalid
			}
		}
	}
	if op == "status" {
		return json.NewEncoder(out).Encode(struct {
			Running, Paused, Draining bool
			LastScan, NextScan        time.Time
			Owner                     string
			Problem                   string
			Runs                      int
			Jobs                      map[int]*Job
		}{held, paused(), exists(drain), state.LastScan, state.NextScan, cfg.Handle, state.Problem, state.Runs, state.Jobs})
	}
	svc := service{cfg, os.Getenv("OLYMPUS_REVIEW_TOKEN"), os.Getenv("OLYMPUS_BOT_TOKEN"), os.Getenv("OLYMPUS_HISTORY_TOKEN"), slackwire.Client(&http.Client{Timeout: 15 * time.Second})}
	e := engine{ready: cfg.ready, Journal: &state, source: svc, store: beads{filepath.Join(dir, "tasks"), cfg.Handle}, worker: bridge{filepath.Join(dir, "connect")}, now: time.Now, paused: paused}
	e.save = func() error {
		if privatejson.Write(path, state, 0600) != nil {
			return invalid
		}
		return nil
	}
	delay := time.Minute
	for ctx.Err() == nil && !exists(drain) {
		if !paused() {
			err := e.cycle(ctx)
			if errors.Is(err, invalid) {
				return invalid
			}
			state.Problem = ""
			if err != nil {
				state.Problem = err.Error()
				delay = min(15*time.Minute, delay*2)
			} else {
				delay = time.Minute
			}
			state.NextScan = time.Now().UTC().Add(delay)
			if err = e.save(); err != nil {
				return err
			}
		}
		until := time.Now().Add(delay)
		for time.Now().Before(until) && !exists(drain) {
			select {
			case <-ctx.Done():
				return nil
			case <-time.After(time.Second):
			}
		}
	}
	return nil
}
