package supervisor_test

import (
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	_ "github.com/go-sql-driver/mysql"
	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/network"
	tc "github.com/testcontainers/testcontainers-go"
	"github.com/testcontainers/testcontainers-go/modules/dolt"
	"github.com/testcontainers/testcontainers-go/wait"
)

func TestBeadsServer(t *testing.T) {
	ctx := t.Context()
	root := t.TempDir()
	suite := filepath.Join(root, "suite")
	build := exec.CommandContext(ctx, "go", "test", "-c", "-o", suite, "./internal/supervisor")
	build.Dir = "../.."
	if data, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build: %v %s", err, data)
	}
	db, err := dolt.Run(ctx, "dolthub/dolt-sql-server:2.9.1@sha256:faab64857f646e482eb0fc3d17250f5ad99f3f4a59fdaccd39360bc734f0e610", dolt.WithDatabase("review"), dolt.WithUsername("fixture"), dolt.WithPassword("fixture"),
		tc.WithEnv(map[string]string{"DOLT_ROOT_HOST": "%"}), tc.WithWaitStrategy(wait.ForLog("Dolt init process done. Ready for connections.")),
		tc.WithHostConfigModifier(func(cfg *container.HostConfig) {
			loopback := []network.PortBinding{{HostIP: netip.MustParseAddr("127.0.0.1")}}
			cfg.PortBindings = network.PortMap{network.MustParsePort("3306/tcp"): loopback, network.MustParsePort("33060/tcp"): loopback}
		}))
	tc.CleanupContainer(t, db)
	if err != nil {
		t.Fatal(err)
	}
	port, err := db.MappedPort(ctx, "3306/tcp")
	if err != nil {
		t.Fatal(err)
	}
	script, err := filepath.Abs("external.sh")
	if err != nil {
		t.Fatal(err)
	}
	cmd := exec.CommandContext(ctx, "sh", script, port.Port())
	cmd.Dir = root
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + root, "BD_NON_INTERACTIVE=1", "BEADS_DOLT_PASSWORD=fixture"}
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Run(); err != nil {
		t.Fatal(err)
	}
}
