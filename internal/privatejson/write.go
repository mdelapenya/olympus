package privatejson

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
)

// Write replaces a JSON file atomically, with a private staging directory.
func Write(path string, value any, mode fs.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0700); err != nil {
		return err
	}
	stage, err := os.MkdirTemp(dir, ".json-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(stage)
	data, err := json.Marshal(value)
	if err != nil {
		return err
	}
	file := filepath.Join(stage, "state")
	if err := os.WriteFile(file, append(data, '\n'), mode); err != nil {
		return err
	}
	return os.Rename(file, path)
}
