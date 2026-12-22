package observatory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func TestInventoryOrderVisibilityAndIdentity(t *testing.T) {
	roster := []byte(`{"zel":{"sandbox":"box","sandboxId":"one","host":"/ignored","limit":7,"t3":true},"a":{"sandbox":"two","sandboxId":"two","island":5}}`)
	agents, err := Inventory(roster, false)
	if err != nil || len(agents) != 2 || agents[0].Name != "zel" || agents[0].Host != "" || agents[0].Limit != 0 || agents[0].T3 || agents[1].Art != 5 {
		t.Fatalf("%+v %v", agents, err)
	}
	agents, err = Inventory([]byte(`{"host":{"host":"/workspace","limit":7,"t3":true}}`), true)
	if err != nil || len(agents) != 1 || !agents[0].T3 || agents[0].Limit != 7 {
		t.Fatalf("%+v %v", agents, err)
	}
	for _, raw := range []string{
		`{"a":{"host":"relative"}}`, `{"-a":{"host":"/workspace"}}`,
		`{"a":{"host":"/same"},"b":{"host":"/same"}}`,
		`{"a":{"sandbox":"one","sandboxId":"id"},"b":{"sandbox":"two","sandboxId":"id"}}`,
	} {
		if _, err := Inventory([]byte(raw), true); err == nil {
			t.Fatalf("accepted %s", raw)
		}
	}
}

func TestRosterRejectsOversizedFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), "agents.json")
	if err := os.WriteFile(path, []byte("{}"+strings.Repeat(" ", rosterLimit-1)), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := (Collection{Mapping: path}).roster(); err == nil {
		t.Fatal("accepted oversized roster")
	}
}

func TestRosterRejectsFIFOAfterReplacement(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "agents.json")
	if err := os.WriteFile(path, []byte(`{"host":{"host":"/workspace","t3":true}}`), 0600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "mapping.json")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	collection := Collection{Mapping: link}
	if _, err := collection.readerAgent("host"); err != nil {
		t.Fatal(err)
	}
	fifo := filepath.Join(dir, "fifo")
	if err := unix.Mkfifo(fifo, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(fifo, path); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, err := collection.readerAgent("host")
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("accepted FIFO roster")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("blocked on FIFO roster")
	}
}
