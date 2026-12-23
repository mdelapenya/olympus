package observatory

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestRemoteProbeTransferAndReuse(t *testing.T) {
	dir := t.TempDir()
	artifact := `#!/bin/sh
printf '%s' "$0" > "$OLYMPUS_TEST_PATH"
[ "$*" = "observatory probe observe 2 git" ] || exit 17
[ "$OLYMPUS_TEST_FAIL" != yes ] || exit 18
printf '%s\n' "$OLYMPUS_TEST_RESPONSE"
`
	writeExecutable := func(name, body string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0700); err != nil {
			t.Fatal(err)
		}
	}
	writeExecutable("olympus-linux-amd64", artifact)
	writeExecutable("timeout", "#!/bin/sh\nshift 3\nexec \"$@\"\n")
	writeExecutable("ssh", `#!/bin/sh
[ "$1 $2 $3 $4 $5" = "-T -oBatchMode=yes -oStrictHostKeyChecking=yes -oConnectTimeout=15 test-box.sbx" ] || exit 15
shift 5
if [ "$*" = "uname -sm" ]; then
 printf 'Linux x86_64\n'
else
 exec sh -c "$*"
fi
`)
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("HOME", dir)
	marker := filepath.Join(dir, "remote-path")
	t.Setenv("OLYMPUS_TEST_PATH", marker)
	hash := strings.Repeat("a", 64)
	t.Setenv("OLYMPUS_TEST_RESPONSE", fmt.Sprintf(`{"trees":[{"id":"%s","head":"%s","fingerprint":"%s","files":0,"commit":false}],"total":1}`, hash, hash, hash))
	c := Collection{ProbeDir: dir, Run: func(ctx context.Context, cwd, bin string, args []string, input io.Reader, limit int64) ([]byte, error) {
		if bin == "sbx" {
			return []byte(`[{"name":"test-box","id":"one","status":"running"}]`), nil
		}
		return RunCommand(ctx, cwd, bin, args, input, limit)
	}}
	agent := Agent{Sandbox: "test-box", SandboxID: "one", Limit: 2}
	if status, _, err := c.Inspect(context.Background(), agent, []Box{{Name: agent.Sandbox, ID: "two", Status: "running"}}); status != "Identity changed" || err != nil {
		t.Fatalf("%q %v", status, err)
	}
	if _, err := os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("unbound transfer: %v", err)
	}
	boxes := []Box{{Name: agent.Sandbox, ID: agent.SandboxID, Status: "running"}}
	for _, fail := range []bool{false, false, true} {
		if fail {
			t.Setenv("OLYMPUS_TEST_FAIL", "yes")
		}
		status, result, err := c.Inspect(context.Background(), agent, boxes)
		if !fail && (err != nil || status != "Connected" || len(result.Trees) != 1) || fail && (err == nil || status != "Probe failed") {
			t.Fatalf("%q %+v %v", status, result, err)
		}
		path, err := os.ReadFile(marker)
		if err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(string(path)); err != nil {
			t.Fatalf("missing cached executable: %v", err)
		}
	}
}

func TestRemoteProbeCancellation(t *testing.T) {
	c := Collection{ProbeDir: t.TempDir(), Run: func(ctx context.Context, _ string, bin string, args []string, _ io.Reader, _ int64) ([]byte, error) {
		if bin == "sbx" {
			return []byte(`[{"name":"box","id":"id","status":"running"}]`), nil
		}
		if bin != "ssh" || args[len(args)-2] != "uname" {
			t.Errorf("unexpected command %s %v", bin, args)
		}
		deadline, ok := ctx.Deadline()
		if !ok || time.Until(deadline) > 20*time.Millisecond {
			t.Error("probe deadline missing")
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	status, _, err := c.Inspect(ctx, Agent{Sandbox: "box", SandboxID: "id"}, []Box{{Name: "box", ID: "id", Status: "running"}})
	if status != "Probe failed" || err == nil {
		t.Fatalf("%q %v", status, err)
	}
}

func TestPrivateDetailRechecksSandboxIdentity(t *testing.T) {
	dir := t.TempDir()
	mapping := filepath.Join(dir, "agents.json")
	if err := os.WriteFile(mapping, []byte(`{"reader":{"sandbox":"box","sandboxId":"original","t3":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "olympus-linux-arm64"), []byte("binary"), 0600); err != nil {
		t.Fatal(err)
	}
	inventories, probes := 0, 0
	c := Collection{Mapping: mapping, ProbeDir: dir, Run: func(_ context.Context, _, bin string, args []string, input io.Reader, _ int64) ([]byte, error) {
		switch bin {
		case "sbx":
			inventories++
			id := "original"
			if inventories > 5 {
				id = "replacement"
			}
			return []byte(fmt.Sprintf(`[{"name":"box","id":"%s","status":"running"}]`, id)), nil
		case "ssh":
			if args[len(args)-1] == "-sm" {
				return []byte("Linux aarch64\n"), nil
			}
			if input == nil {
				return []byte(cacheMiss), nil
			}
			probes++
			content, err := io.ReadAll(input)
			if err != nil || string(content) != "binary" || strings.Join(args[len(args)-4:], " ") != "read threads 0 0" {
				t.Fatalf("unexpected read probe %v %q %v", args, content, err)
			}
			return []byte(`{"rows":[]}`), nil
		default:
			t.Fatalf("unexpected command %s", bin)
			return nil, nil
		}
	}}
	if detail, err := c.ReadActivity(context.Background(), "reader", "threads", 0, 0); detail != nil || err == nil || inventories != 6 || probes != 1 {
		t.Fatalf("detail=%s error=%v inventories=%d probes=%d", detail, err, inventories, probes)
	}
}

func TestArtifactFIFOReplacement(t *testing.T) {
	path := filepath.Join(t.TempDir(), "olympus-linux-amd64")
	if err := os.WriteFile(path, []byte("probe"), 0700); err != nil {
		t.Fatal(err)
	}
	expected, err := os.Lstat(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(path, 0600); err != nil {
		t.Fatal(err)
	}
	result := make(chan error, 1)
	go func() {
		file, err := openProbeArtifact(path, expected)
		if file != nil {
			file.Close()
		}
		result <- err
	}()
	select {
	case err := <-result:
		if err != probeFailed {
			t.Fatalf("opening FIFO returned %v, want %v", err, probeFailed)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("opening FIFO blocked")
	}
}

func TestRemoteRechecksPinnedIdentityBeforeTransfer(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "olympus-linux-amd64"), []byte("probe"), 0700); err != nil {
		t.Fatal(err)
	}
	checks, transfers := 0, 0
	c := Collection{ProbeDir: dir, Run: func(_ context.Context, _, bin string, args []string, input io.Reader, _ int64) ([]byte, error) {
		if bin == "sbx" {
			checks++
			id := "pinned"
			if checks > 1 {
				id = "replacement"
			}
			return []byte(fmt.Sprintf(`[{"name":"worker-c","id":"%s","status":"running"}]`, id)), nil
		}
		if input != nil {
			transfers++
		}
		return []byte("Linux x86_64"), nil
	}}
	status, _, err := c.Inspect(context.Background(), Agent{Name: "gamma", Sandbox: "worker-c", SandboxID: "pinned"}, []Box{{Name: "worker-c", ID: "pinned", Status: "running"}})
	if err != nil || status != "Identity changed" || checks != 2 || transfers != 0 {
		t.Fatalf("status=%s err=%v checks=%d transfers=%d", status, err, checks, transfers)
	}
}

func TestDuplicateSandboxIdentityUnavailable(t *testing.T) {
	a := Agent{Sandbox: "box", SandboxID: "id"}
	for _, boxes := range [][]Box{
		{{Name: "box", ID: "id", Status: "running"}, {Name: "box", ID: "other", Status: "running"}},
		{{Name: "box", ID: "id", Status: "running"}, {Name: "other", ID: "id", Status: "running"}},
	} {
		if status := boundStatus(a, boxes); status != "Unavailable" {
			t.Fatalf("duplicate selected: %s", status)
		}
	}
}
