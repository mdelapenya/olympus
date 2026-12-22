// Package teamcontext renders pinned factory and local extension rules.
package teamcontext

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"syscall"
	"time"
	"unicode"
)

const maxBytes = 256 * 1024

var slugPattern = regexp.MustCompile(`^[a-z][a-z0-9-]*$`)
var pinPattern = regexp.MustCompile(`^(?:[a-f0-9]{40}|[a-f0-9]{64})$`)

// Paths returns the order used to read each layer of factory rules.
func Paths(role, member string) []string {
	paths := []string{"ORG.md", "ACCOUNTS.md", "CHANNELS.md", "NORMS.md", "LOOPS.md", "roles/" + role + ".md"}
	if member != "" {
		paths = append(paths, "team/"+member+"/README.md", "team/"+member+"/soul.md")
	}
	return paths
}

type Dependencies struct {
	Git func(ctx context.Context, cwd string, env []string, args ...string) ([]byte, error)
}

// RunTeam handles arguments after the top-level team command.
func RunTeam(ctx context.Context, program string, args []string, stdout, stderr io.Writer, deps Dependencies) int {
	if len(args) < 3 || len(args) > 4 || args[0] != "context" || args[1] == "" ||
		!slugPattern.MatchString(args[2]) || (len(args) == 4 && args[3] != "" && !slugPattern.MatchString(args[3])) {
		fmt.Fprintf(stderr, "usage: %s team context EXTENSION-DIR ROLE [MEMBER]\n", program)
		return 1
	}
	body, err := render(ctx, args[1:], deps)
	if err == nil {
		_, err = io.WriteString(stdout, body)
		if err != nil {
			err = errors.New("Could not write factory context.")
		}
	}
	if err != nil {
		fmt.Fprintln(stderr, "team context:", err)
		return 1
	}
	return 0
}

func render(ctx context.Context, args []string, deps Dependencies) (string, error) {
	var member string
	if len(args) == 3 {
		member = args[2]
	}
	base, err := filepath.EvalSymlinks(args[0])
	if err != nil {
		return "", errors.New("Could not open the team extension directory.")
	}
	root, err := os.OpenRoot(base)
	if err != nil {
		return "", errors.New("Could not open the team extension directory.")
	}
	defer root.Close()

	config, err := readLocal(root, "factory.json")
	if err != nil {
		return "", err
	}
	var settings map[string]json.RawMessage
	var version float64
	var pin string
	if json.Unmarshal([]byte(trim(config)), &settings) != nil ||
		json.Unmarshal(settings["version"], &version) != nil || version != 1 ||
		json.Unmarshal(settings["upstreamCommit"], &pin) != nil || !pinPattern.MatchString(pin) {
		return "", errors.New("Set version 1 and pin a full upstream commit in factory.json.")
	}
	upstream, err := upstreamDir()
	if err != nil {
		return "", err
	}
	if deps.Git == nil {
		deps.Git = runGit
	}
	env := gitEnvironment()
	git := func(args ...string) (string, error) {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		data, err := deps.Git(callCtx, upstream, env, args...)
		if len(data) > maxBytes {
			err = errors.New("Git output exceeded the limit")
		}
		return trim(string(data)), err
	}
	resolved, err := git("rev-parse", "--verify", pin+"^{commit}")
	if err != nil {
		return "", errors.New("Pinned factory commit is missing from this upstream checkout. Fetch it before continuing.")
	}
	if resolved != pin {
		return "", errors.New("Factory pin must name a commit directly.")
	}
	tree, err := git("ls-tree", "-r", "--name-only", pin)
	if err != nil {
		return "", errors.New("Could not read the pinned factory tree.")
	}
	source := make(map[string]bool)
	for _, path := range strings.Split(tree, "\n") {
		source[path] = true
	}
	if !source["NORMS.md"] || !source["LOOPS.md"] {
		return "", errors.New("Pinned factory commit predates reusable norms and loops.")
	}

	paths := Paths(args[1], member)
	docs := []string{"# Factory context", "Upstream revision: " + pin}
	for _, path := range paths {
		if !source[path] {
			continue
		}
		body, err := git("show", pin+":"+path)
		if err != nil {
			return "", errors.New("Could not read pinned factory context.")
		}
		if body != "" {
			docs = append(docs, "## Upstream · "+path+"\n\n"+body)
		}
	}
	for _, path := range paths {
		body, err := readLocal(root, path)
		if err != nil {
			return "", err
		}
		if body = trim(body); body != "" {
			docs = append(docs, "## Team extension · "+path+"\n\n"+body)
		}
	}
	return strings.Join(docs, "\n\n") + "\n", nil
}

func trim(value string) string {
	return strings.TrimFunc(strings.ToValidUTF8(value, "\ufffd"), func(r rune) bool {
		return r == '\ufeff' || (r != '\u0085' && unicode.IsSpace(r))
	})
}

func readLocal(root *os.Root, path string) (string, error) {
	invalid := errors.New("Extension document must be a regular file inside the extension: " + path)
	parts := strings.Split(path, "/")
	for i := range parts {
		info, err := root.Lstat(strings.Join(parts[:i+1], "/"))
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}
		if err != nil || (i < len(parts)-1 && !info.IsDir()) ||
			(i == len(parts)-1 && (!info.Mode().IsRegular() || info.Size() > maxBytes)) {
			return "", invalid
		}
	}
	file, err := root.OpenFile(path, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return "", invalid
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() {
		return "", invalid
	}
	data, err := io.ReadAll(io.LimitReader(file, maxBytes+1))
	if err != nil || len(data) > maxBytes {
		return "", invalid
	}
	return string(data), nil
}

func upstreamDir() (string, error) {
	if value := os.Getenv("FACTORY_UPSTREAM"); value != "" {
		return filepath.Abs(value)
	}
	dir, err := os.Getwd()
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("Set FACTORY_UPSTREAM to the factory checkout.")
		}
		dir = parent
	}
}

func gitEnvironment() []string {
	var env []string
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "GIT_") {
			env = append(env, entry)
		}
	}
	return append(env, "GIT_NO_REPLACE_OBJECTS=1", "GIT_NO_LAZY_FETCH=1", "GIT_ALLOW_PROTOCOL=")
}

func runGit(ctx context.Context, cwd string, env []string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	cmd.Dir = cwd
	cmd.Env = env
	cmd.WaitDelay = time.Second
	var output limitedBuffer
	cmd.Stdout = &output
	err := cmd.Run()
	return output.buffer.Bytes(), err
}

type limitedBuffer struct{ buffer bytes.Buffer }

func (b *limitedBuffer) Write(data []byte) (int, error) {
	if len(data) > maxBytes-b.buffer.Len() {
		return 0, errors.New("Git output exceeded the limit")
	}
	return b.buffer.Write(data)
}
