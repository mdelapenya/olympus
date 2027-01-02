package observatory

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
)

type Tree struct {
	ID          string `json:"id"`
	Head        string `json:"head"`
	Fingerprint string `json:"fingerprint"`
	Files       int    `json:"files"`
	Commit      bool   `json:"commit"`
}
type Activity struct {
	Type   string `json:"type"`
	Status string `json:"status"`
	At     int64  `json:"at"`
	Child  string `json:"child,omitempty"`
	Tool   string `json:"tool,omitempty"`
	Ref    int64  `json:"ref,omitempty"`
}
type ProbeResult struct {
	Trees    []Tree      `json:"trees"`
	Total    int         `json:"total"`
	Skipped  int         `json:"skipped"`
	Activity *[]Activity `json:"activity,omitempty"`
}
type Command func(context.Context, string, string, []string, io.Reader, int64) ([]byte, error)
type Probe struct {
	Run    Command
	DBPath string
	Now    func() time.Time
}

var errProbe = errors.New("probe failed")
var commitPattern = regexp.MustCompile(`^[a-f0-9]+ commit(?: \([^)]+\))?:`)
var jsonEscape = regexp.MustCompile(`\\(?:u202[89]|.)`)

func RunCommand(ctx context.Context, dir, bin string, args []string, stdin io.Reader, stdoutLimit int64) ([]byte, error) {
	if stdoutLimit < 0 {
		return nil, errProbe
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir, cmd.Stdin = dir, stdin
	cmd.WaitDelay = time.Second
	stdout := &boundedOutput{remaining: stdoutLimit, cancel: cancel}
	cmd.Stdout = stdout
	if err := cmd.Run(); err != nil || stdout.exceeded {
		return nil, errProbe
	}
	return stdout.data.Bytes(), nil
}

type boundedOutput struct {
	data      bytes.Buffer
	remaining int64
	cancel    context.CancelFunc
	exceeded  bool
}

func (out *boundedOutput) Write(data []byte) (int, error) {
	if int64(len(data)) > out.remaining {
		out.exceeded = true
		out.cancel()
		return 0, errProbe
	}
	out.remaining -= int64(len(data))
	return out.data.Write(data)
}

func canonicalWorkspace(workspace string) (string, error) {
	if workspace == "" {
		workspace = "."
	}
	absolute, err := filepath.Abs(workspace)
	if err != nil {
		return "", errProbe
	}
	return filepath.EvalSymlinks(absolute)
}

func digestString(s string) string {
	h := sha256.Sum256([]byte(s))
	return hex.EncodeToString(h[:])
}

func statTimestamp(t time.Time) float64 {
	return float64(t.Unix())*1000 + float64(t.Nanosecond())/1e6
}

func (p Probe) git(ctx context.Context, dir string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	run := p.Run
	if run == nil {
		run = RunCommand
	}
	return run(ctx, dir, "git", append([]string{"--no-optional-locks", "-c", "core.fsmonitor=false"}, args...), nil, 4<<20)
}

func (p Probe) sampleTree(ctx context.Context, dir string) (Tree, error) {
	status, err := p.git(ctx, dir, "status", "--porcelain=v1", "-z", "--no-renames", "--untracked-files=all", "--ignore-submodules=all")
	if err != nil {
		return Tree{}, err
	}
	h := sha256.New()
	// Encode into a buffer because Encoder adds a newline, unlike JSON.stringify.
	var files int
	for _, entry := range strings.Split(strings.ToValidUTF8(string(status), "�"), "\x00") {
		if len(entry) < 3 {
			continue
		}
		var mtime, size any
		if info, err := os.Lstat(dir + "/" + entry[3:]); err == nil {
			mtime, size = statTimestamp(info.ModTime()), info.Size()
		}
		var buf strings.Builder
		encoder := json.NewEncoder(&buf)
		encoder.SetEscapeHTML(false)
		if err := encoder.Encode([]any{entry, mtime, size}); err != nil {
			return Tree{}, err
		}
		// Go escapes these even with HTML escaping disabled. JS emits them literally.
		encoded := jsonEscape.ReplaceAllStringFunc(strings.TrimSuffix(buf.String(), "\n"), func(escape string) string {
			switch escape {
			case "\\u2028":
				return "\u2028"
			case "\\u2029":
				return "\u2029"
			default:
				return escape
			}
		})
		h.Write([]byte(encoded))
		files++
	}
	last, _ := p.git(ctx, dir, "reflog", "-1", "--format=%H %gs", "HEAD")
	return Tree{ID: digestString(dir), Head: digestString(string(last[:min(40, len(last))])), Fingerprint: hex.EncodeToString(h.Sum(nil)), Files: files, Commit: commitPattern.Match(last)}, nil
}

func (p Probe) Observe(ctx context.Context, workspace string, limit int, t3 bool) (ProbeResult, error) {
	root, err := canonicalWorkspace(workspace)
	if err != nil {
		return ProbeResult{}, errProbe
	}
	result := ProbeResult{Trees: []Tree{}}
	var activity []Activity
	if t3 {
		activity = p.recentActivity(ctx, root)
		result.Activity = &activity
	}
	list, _ := p.git(ctx, root, "worktree", "list", "--porcelain", "-z")
	type treeRoot struct {
		path  string
		mtime time.Time
	}
	var paths []treeRoot
	for _, record := range strings.Split(string(list), "\x00\x00") {
		if !strings.HasPrefix(record, "worktree ") || strings.Contains(record, "\x00prunable ") {
			continue
		}
		path, _, _ := strings.Cut(record[len("worktree "):], "\x00")
		paths = append(paths, treeRoot{path: path, mtime: time.Unix(0, 0)})
	}
	result.Total = len(paths)
	if limit > 0 && len(paths) > limit {
		for i := 1; i < len(paths); i++ {
			if info, err := os.Lstat(paths[i].path); err == nil {
				paths[i].mtime = info.ModTime()
			}
		}
		sort.SliceStable(paths[1:], func(i, j int) bool { return paths[i+1].mtime.After(paths[j+1].mtime) })
		paths = paths[:limit]
	}
	type sample struct {
		tree Tree
		err  error
	}
	samples := make([]sample, len(paths))
	var wg sync.WaitGroup
	for worker := 0; worker < min(2, len(paths)); worker++ {
		wg.Go(func() {
			for i := worker; i < len(paths); i += 2 {
				samples[i].tree, samples[i].err = p.sampleTree(ctx, paths[i].path)
			}
		})
	}
	wg.Wait()
	for _, s := range samples {
		if s.err != nil {
			result.Skipped++
			continue
		}
		result.Trees = append(result.Trees, s.tree)
	}
	if ctx.Err() != nil || (len(result.Trees) == 0 && len(activity) == 0) {
		return ProbeResult{}, errProbe
	}
	return result, nil
}

// SampleCheckout samples only the authorized root, excluding other worktrees
// and runtime history. A directory inside another checkout is not a root.
func (p Probe) SampleCheckout(ctx context.Context, root string) error {
	top, err := p.git(ctx, root, "rev-parse", "--show-toplevel")
	if err != nil || strings.TrimSuffix(string(top), "\n") != root {
		return errProbe
	}
	_, err = p.sampleTree(ctx, root)
	return err
}
