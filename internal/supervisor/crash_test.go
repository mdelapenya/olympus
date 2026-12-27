package supervisor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

// A provider commits independently of the host journal. Exit the process
// inside the call, before control returns to the supervisor.
type crashProvider struct {
	*fixture
	dir, at string
}

func (c crashProvider) commit(at string) error {
	if err := privatejson.Write(filepath.Join(c.dir, "remote"), c.Snapshot, 0600); err != nil {
		return err
	}
	if at == c.at {
		os.Exit(42)
	}
	return nil
}
func (c crashProvider) post(ctx context.Context, id, thread, text string) error {
	if err := c.fixture.post(ctx, id, thread, text); err != nil {
		return err
	}
	return c.commit("post")
}
func (c crashProvider) publish(ctx context.Context, j Job, r result) error {
	if err := c.fixture.publish(ctx, j, r); err != nil {
		return err
	}
	return c.commit("review")
}

func TestAbruptExit(t *testing.T) {
	if len(os.Args) >= 4 && os.Args[len(os.Args)-3] == "crash-fixture" {
		dir, at := os.Args[len(os.Args)-2], os.Args[len(os.Args)-1]
		f := setup()
		e := f.restart()
		e.source = crashProvider{f, dir, at}
		e.save = func() error {
			if err := privatejson.Write(filepath.Join(dir, "journal"), e.Journal, 0600); err != nil {
				return err
			}
			f.disk, _ = json.Marshal(e.Journal)
			return nil
		}
		t.Fatal(e.cycle(t.Context()))
	}
	for _, at := range []string{"post", "review"} {
		t.Run(at, func(t *testing.T) {
			dir := t.TempDir()
			bin, err := os.Executable()
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), bin, "-test.run=^TestAbruptExit$", "--", "crash-fixture", dir, at)
			output, err := cmd.CombinedOutput()
			if err == nil || cmd.ProcessState.ExitCode() != 42 {
				t.Fatalf("expected abrupt exit: %v %s", err, output)
			}
			f := setup()
			f.disk, err = os.ReadFile(filepath.Join(dir, "journal"))
			if err != nil {
				t.Fatal(err)
			}
			remote, err := os.ReadFile(filepath.Join(dir, "remote"))
			if err != nil || json.Unmarshal(remote, &f.Snapshot) != nil {
				t.Fatal("remote state lost")
			}
			f.tick(t)
			f.tick(t)
			j := f.tick(t).Jobs[1]
			if j.Phase != "complete" || len(f.Reviews) != 1 || len(f.Posts) != 2 {
				t.Fatal(j, f.events)
			}
		})
	}
}

// An interrupted model can leave edits behind. A later recovery attempt
// must neither run the model again nor pretend an incomplete result exists.
func TestWorkerKilledBeforeCheckpoint(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("TMPDIR", dir)
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	write := func(name, contents string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0700); err != nil {
			t.Fatal(err)
		}
	}
	write("bridge", fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestWorkerProcess$ -- pilot-guest\n", bin))
	write("git", `#!/bin/sh
if test "$1" = diff; then echo patch; fi
`)
	write("codex", `#!/bin/sh
echo released >> "$HOME/releases"
kill -KILL "$PPID"
`)
	b := bridge{filepath.Join(dir, "bridge")}
	j := Job{Pull: Pull{Head: head, Base: base}, Execution: "fixture"}
	if _, err := b.run(t.Context(), policy(), j, func() error { return nil }); err == nil {
		t.Fatal("killed guest returned a result")
	}
	j.Phase = "running"
	if _, err := b.run(t.Context(), policy(), j, func() error { t.Fatal("released missing checkpoint"); return nil }); err == nil {
		t.Fatal("unverified result")
	}
	raw, err := os.ReadFile(filepath.Join(dir, "releases"))
	if err != nil || string(raw) != "released\n" {
		t.Fatal(err, string(raw))
	}
}
