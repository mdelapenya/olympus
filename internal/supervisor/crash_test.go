package supervisor

import (
	"context"
	"encoding/json"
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
