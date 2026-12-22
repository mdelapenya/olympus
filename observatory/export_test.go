package observatory

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

func TestExportLegacyParity(t *testing.T) {
	dest := t.TempDir()
	source := os.DirFS("testdata/export/source")
	for range 2 {
		if err := exportDemo(source, dest); err != nil {
			t.Fatal(err)
		}
		entries, err := os.ReadDir(dest)
		if err != nil {
			t.Fatal(err)
		}
		if len(entries) != 8 {
			t.Fatalf("wrote %d assets, want 8", len(entries))
		}
		for _, entry := range entries {
			got, err := os.ReadFile(filepath.Join(dest, entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			want, err := os.ReadFile(filepath.Join("testdata/export/legacy", entry.Name()))
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(got, want) {
				t.Errorf("%s differs from the legacy export", entry.Name())
			}
		}
	}
}

func TestExportCLI(t *testing.T) {
	t.Chdir(t.TempDir())
	var out, diagnostics bytes.Buffer
	run := func(args ...string) int {
		out.Reset()
		diagnostics.Reset()
		return Run(context.Background(), append([]string{"observatory", "export"}, args...), &out, &diagnostics)
	}
	for _, args := range [][]string{nil, {"other"}} {
		if code := run(args...); code != 0 || out.Len() != 0 || diagnostics.Len() != 0 {
			t.Fatalf("export %v exited %d, stdout %q, stderr %q", args, code, &out, &diagnostics)
		}
	}
	for _, dest := range []string{"dist/olympus", "other"} {
		html, err := os.ReadFile(filepath.Join(dest, "index.html"))
		if err != nil || !bytes.Contains(html, []byte(`connect-src 'none'`)) || !bytes.Contains(html, []byte("data-demo")) {
			t.Fatalf("invalid exported HTML at %s: %v", dest, err)
		}
	}

	const private = "private.txt"
	if err := os.WriteFile(private, []byte("preserve"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove("other/index.html"); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink("../"+private, "other/index.html"); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"one", "two"}, {"--bad"}, {private}, {"other"}} {
		if code := run(args...); code != 1 || out.Len() != 0 || diagnostics.Len() == 0 {
			t.Fatalf("export %v exited %d, stdout %q, stderr %q", args, code, &out, &diagnostics)
		}
	}
	data, err := os.ReadFile(private)
	if err != nil || string(data) != "preserve" {
		t.Fatalf("private file changed: %q, %v", data, err)
	}
}
