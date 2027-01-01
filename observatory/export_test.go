package observatory

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"testing/fstest"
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

func TestExportCacheGeneration(t *testing.T) {
	dir := t.TempDir()
	source := fstest.MapFS{}
	for _, name := range exportAssets {
		if name == ".nojekyll" {
			continue
		}
		data, err := embeddedWeb.ReadFile("web/" + name)
		if err != nil {
			t.Fatal(err)
		}
		source["web/"+name] = &fstest.MapFile{Data: data}
	}
	read := func(name string) string {
		data, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		return string(data)
	}
	version := func() string {
		if err := exportDemo(source, dir); err != nil {
			t.Fatal(err)
		}
		html := read("index.html")
		match := regexp.MustCompile(`app\.js\?v=([0-9a-f]{16})"`).FindStringSubmatch(html)
		if match == nil || !strings.Contains(html, "style.css?v="+match[1]) {
			t.Fatal("unversioned or mismatched assets")
		}
		for _, file := range []string{"browse.js", "demo.js"} {
			if !strings.Contains(read("app.js"), file+"?v="+match[1]) {
				t.Fatal(file, "uses a different generation")
			}
		}
		return match[1]
	}
	before := version()
	for _, file := range []string{"style.css", "index.html", "demo.js"} {
		asset := source["web/"+file]
		asset.Data = append(asset.Data, ' ')
		after := version()
		if after == before {
			t.Fatal(file, "did not invalidate cached assets")
		}
		before = after
	}
}
