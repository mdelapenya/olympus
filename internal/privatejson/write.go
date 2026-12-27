package privatejson

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
)

// Write replaces a JSON file atomically, with a private staging directory.
func Write(path string, value any, mode fs.FileMode) error {
	return write(path, value, mode, false)
}

// WriteDurable syncs checkpoints and their directory entry before returning.
// Callers must stop on errors, even when the rename already succeeded.
func WriteDurable(path string, value any, mode fs.FileMode) error {
	return write(path, value, mode, true)
}
func write(path string, value any, mode fs.FileMode, durable bool) error {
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
	if !durable {
		return os.Rename(file, path)
	}
	if err := syncPath(file); err != nil {
		return err
	}
	if err := os.Rename(file, path); err != nil {
		return err
	}
	return syncPath(dir)
}

func syncPath(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	return f.Sync()
}
