package supervisor

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mdelapenya/olympus/internal/privatejson"
)

func TestReportBackpressureDoesNotBlockJournal(t *testing.T) {
	dir := t.TempDir()
	journal := filepath.Join(dir, "journal.json")
	path := filepath.Join(dir, "report.json")
	e := setup().restart()
	if err := privatejson.WriteDurable(journal, e.Journal, 0600); err != nil {
		t.Fatal(err)
	}
	started, release := make(chan struct{}, 1), make(chan struct{})
	r := startReports(journal, path, func() bool {
		select {
		case started <- struct{}{}:
		default:
		}
		<-release
		return false
	})
	r.refresh()
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		close(release)
		r.stop()
		t.Fatal("report did not start")
	}
	for range 100 {
		r.refresh()
	}
	e.Jobs[1] = &Job{Pull: Pull{Number: 1}, Phase: "complete"}
	err := privatejson.WriteDurable(journal, e.Journal, 0600)
	close(release)
	r.stop()
	got := ReadReport(path)
	if err != nil || got == nil || !got.Paused || len(got.Work) != 1 || got.Work[0].Phase != "complete" {
		t.Fatal(err, got)
	}
	if err = os.Remove(path); err != nil {
		t.Fatal(err)
	}
	if err = os.Mkdir(path, 0700); err != nil {
		t.Fatal(err)
	}
	r = startReports(journal, path, func() bool { return false })
	r.refresh()
	r.stop()
	var saved Journal
	if err = readPrivate(journal, &saved); err != nil || saved.Jobs[1].Phase != "complete" {
		t.Fatal(err)
	}
}
