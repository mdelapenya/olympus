package observatory

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestSupervisionPrivacy(t *testing.T) {
	file := filepath.Join(t.TempDir(), "report.json")
	if err := os.WriteFile(file, []byte(`{"at":"2026-01-01T12:00:00Z","prompt":"sensitive","work":[{"owner":"reader","phase":"waiting","token":"sensitive"}]}`), 0600); err != nil {
		t.Fatal(err)
	}
	check := func(demo, want bool) {
		t.Helper()
		s, err := NewServer(ServerConfig{SupervisorReport: file, Demo: demo}, 8888)
		if err != nil {
			t.Fatal(err)
		}
		s.Publish(Snapshot{})
		frame := string(s.latest)
		if strings.Contains(frame, "sensitive") || strings.Contains(frame, `"supervision":`) != want {
			t.Fatal(frame)
		}
	}
	check(false, true)
	check(true, false)
	if err := os.Chmod(file, 0644); err != nil {
		t.Fatal(err)
	}
	check(false, false)
}
