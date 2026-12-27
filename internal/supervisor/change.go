package supervisor

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The checker belongs to the guest operator. Repository text cannot choose
// the executable or supply its flags. Run it against a fresh export of the
// exact index tree, without model or publication credentials.
func authorReady() error {
	path := os.Getenv("OLYMPUS_CHECK")
	info, err := os.Stat(path)
	if !filepath.IsAbs(path) || err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0111 == 0 {
		return failed
	}
	return nil
}

func checkedChange(ctx context.Context, dir, head string) (result, error) {
	return checkedTree(ctx, dir, head, head)
}

func checkedTree(ctx context.Context, dir, head, expected string) (result, error) {
	git := func(args ...string) (string, error) {
		cmd := process(ctx, "git", args...)
		cmd.Dir = dir
		var data capped
		cmd.Stdout = &data
		if cmd.Run() != nil {
			return "", failed
		}
		return string(data.Bytes()), nil
	}
	if current, err := git("rev-parse", "HEAD"); err != nil || strings.TrimSpace(current) != expected {
		return result{}, failed
	}
	if _, err := git("add", "-A", "--", "."); err != nil {
		return result{}, failed
	}
	tree, err := git("write-tree")
	if err != nil {
		return result{}, err
	}
	patch, err := git("diff", "--cached", "--binary", "--no-ext-diff", "--no-textconv", head, "--")
	if err != nil || patch == "" {
		return result{}, failed
	}
	checkDir, err := os.MkdirTemp("", "olympus-check-")
	if err != nil {
		return result{}, failed
	}
	defer os.RemoveAll(checkDir)
	if _, err = git("checkout-index", "-a", "--prefix="+checkDir+"/"); err != nil {
		return result{}, err
	}
	home, err := os.MkdirTemp("", "olympus-check-home-")
	if err != nil {
		return result{}, failed
	}
	defer os.RemoveAll(home)
	check := process(ctx, os.Getenv("OLYMPUS_CHECK"))
	check.Dir = checkDir
	check.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + home, "CI=true"}
	if check.Run() != nil {
		return result{}, failed
	}
	if _, err = git("diff", "--exit-code", "--"); err != nil {
		return result{}, failed
	}
	if extra, err := git("ls-files", "--others", "--exclude-standard"); err != nil || extra != "" {
		return result{}, failed
	}
	return result{strings.TrimSpace(tree), patch}, nil
}

var gitFailure = errors.New("verify repository access, allowed paths and branch ownership")

// Host Git never checks out or executes product code. Its private object
// store survives a restart between creating a commit and pushing it.
type repository struct{ dir, url, token, author string }

func (g repository) git(ctx context.Context, input string, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, 60*time.Second)
	defer cancel()
	cmd := process(ctx, "git", append([]string{"-c", "core.hooksPath=/dev/null", "-c", "http.followRedirects=false"}, args...)...)
	cmd.Dir = g.dir
	email := strings.TrimSuffix(g.author, "[bot]") + "@users.noreply.github.com"
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + g.dir, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_GLOBAL=/dev/null", "GIT_TERMINAL_PROMPT=0", "GIT_AUTHOR_NAME=" + g.author, "GIT_COMMITTER_NAME=" + g.author, "GIT_AUTHOR_EMAIL=" + email, "GIT_COMMITTER_EMAIL=" + email}
	if g.token != "" {
		cmd.Env = append(cmd.Env, "GIT_CONFIG_COUNT=1", "GIT_CONFIG_KEY_0=http.https://github.com/.extraHeader", "GIT_CONFIG_VALUE_0=Authorization: Basic "+base64.StdEncoding.EncodeToString([]byte("x-access-token:"+g.token)))
	}
	cmd.Stdin = strings.NewReader(input)
	var out capped
	cmd.Stdout = &out
	if cmd.Run() != nil {
		return "", gitFailure
	}
	return strings.TrimSuffix(string(out.Bytes()), "\n"), nil
}
func (g repository) ref(ctx context.Context, branch string) (string, error) {
	if err := os.MkdirAll(g.dir, 0700); err != nil {
		return "", gitFailure
	}
	ref := "refs/heads/" + branch
	out, err := g.git(ctx, "", "ls-remote", "--heads", g.url, ref)
	if err != nil || out == "" {
		return "", err
	}
	id, r, ok := strings.Cut(out, "\t")
	if !ok || r != ref || !sha.MatchString(id) {
		return "", gitFailure
	}
	return id, nil
}

func (g repository) commit(ctx context.Context, d *Delivery, r result, scope string) (string, error) {
	if _, err := g.git(ctx, "", "init", "--bare", "-q"); err != nil {
		return "", err
	}
	index, err := os.MkdirTemp(g.dir, "stage-")
	if err != nil {
		return "", gitFailure
	}
	defer os.RemoveAll(index)
	// Use a separate bare Git directory per attempt and copy only verified
	// objects to the persistent store. Never reuse an interrupted index.
	temp := g
	temp.dir = index
	if _, err = temp.git(ctx, "", "init", "--bare", "-q"); err != nil {
		return "", err
	}
	if _, err = temp.git(ctx, "", "fetch", "--no-tags", g.url, d.Input); err != nil {
		return "", err
	}
	if _, err = temp.git(ctx, "", "read-tree", d.Input); err != nil {
		return "", err
	}
	if _, err = temp.git(ctx, r.Body, "apply", "--cached", "--binary", "-"); err != nil {
		return "", err
	}
	tree, err := temp.git(ctx, "", "write-tree")
	if err != nil || tree != r.Verdict {
		return "", gitFailure
	}
	paths, err := temp.git(ctx, "", "diff", "--cached", "--no-renames", "--name-only", "-z", d.Input, "--")
	if err != nil || paths == "" {
		return "", gitFailure
	}
	for _, path := range bytes.Split([]byte(paths), []byte{0}) {
		if len(path) > 0 && !strings.HasPrefix(string(path), scope+"/") {
			return "", gitFailure
		}
	}
	id, err := temp.git(ctx, "", "commit-tree", tree, "-p", d.Input, "-m", fmt.Sprintf("Address issue #%d (round %d)", d.Issue, d.Round))
	if err != nil || !sha.MatchString(id) {
		return "", gitFailure
	}
	if _, err = g.git(ctx, "", "fetch", "--no-tags", index, "+"+id+":refs/olympus/"+d.ID); err != nil {
		return "", err
	}
	return id, nil
}
func (g repository) push(ctx context.Context, branch, expected, head string) error {
	if !strings.HasPrefix(branch, "olympus/") || expected == "" && head == "" {
		return gitFailure
	}
	ref := "refs/heads/" + branch
	_, err := g.git(ctx, "", "push", "--force-with-lease="+ref+":"+expected, g.url, head+":"+ref)
	return err
}

func (g repository) forget(ctx context.Context, d *Delivery) error {
	ref := "refs/olympus/" + d.ID
	id, err := g.git(ctx, "", "for-each-ref", "--format=%(objectname)", ref)
	if err != nil || id == "" {
		return err
	}
	if id != d.Head {
		return gitFailure
	}
	_, err = g.git(ctx, "", "update-ref", "-d", ref, id)
	return err
}
