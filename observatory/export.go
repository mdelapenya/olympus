package observatory

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
)

var exportAssets = [...]string{"app.js", "browse.js", "demo.js", "index.html", "style.css", "islands.png", "sky.png", ".nojekyll"}

func exportDemo(source fs.FS, dest string) error {
	assets := make(map[string][]byte, len(exportAssets))
	for _, name := range exportAssets {
		if name == ".nojekyll" {
			continue
		}
		data, err := fs.ReadFile(source, "web/"+name)
		if err != nil {
			return err
		}
		assets[name] = data
	}
	hash := sha256.New()
	// Keep the HTML, stylesheet and module graph on one cache generation.
	for _, name := range []string{"index.html", "style.css", "app.js", "browse.js", "demo.js"} {
		fmt.Fprintf(hash, "%s:%d:", name, len(assets[name]))
		hash.Write(assets[name])
	}
	version := fmt.Sprintf("%x", hash.Sum(nil)[:8])
	assets["app.js"] = bytes.ReplaceAll(assets["app.js"], []byte(".js'"), []byte(".js?v="+version+"'"))
	html := assets["index.html"]
	for _, replacement := range [][2]string{
		{"./style.css", "./style.css?v=" + version},
		{"./app.js", "./app.js?v=" + version},
		{">Connecting</span>", ">Starting village…</span>"},
		{`<html lang="en">`, `<html lang="en" data-demo>`},
		{"<head>", `<head><meta http-equiv="Content-Security-Policy" content="default-src 'self'; connect-src 'none'; object-src 'none'; base-uri 'none'">`},
	} {
		html = bytes.Replace(html, []byte(replacement[0]), []byte(replacement[1]), 1)
	}
	assets["index.html"] = html

	if err := os.MkdirAll(dest, 0755); err != nil {
		return err
	}
	for _, name := range exportAssets {
		target := filepath.Join(dest, name)
		info, err := os.Lstat(target)
		if err == nil && !info.Mode().IsRegular() {
			return fmt.Errorf("export target is not a regular file: %s", target)
		}
		if err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	for _, name := range exportAssets {
		if err := writeExportAsset(dest, name, assets[name]); err != nil {
			return err
		}
	}
	return nil
}

func writeExportAsset(dest, name string, data []byte) error {
	file, err := os.CreateTemp(dest, ".export-*")
	if err != nil {
		return err
	}
	defer os.Remove(file.Name())
	if _, err := file.Write(data); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Chmod(0644); err != nil {
		_ = file.Close()
		return err
	}
	if err := file.Close(); err != nil {
		return err
	}
	return os.Rename(file.Name(), filepath.Join(dest, name))
}
