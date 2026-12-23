package observatory

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"golang.org/x/sys/unix"
)

const largestSafeInteger = 1<<53 - 1

var observationError = errors.New("Invalid observation")
var agentAlias = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_-]{0,62}$`)

// Sandbox names follow sbx validation rather than engineer or immutable ID syntax.
var sandboxName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9.-]+$`)

func validSandboxName(name string) bool { return name != "default" && sandboxName.MatchString(name) }

type Agent struct {
	Name, Sandbox, SandboxID, Host string
	Limit, Art                     int
	T3                             bool
	Unavailable                    bool
}

type Box struct {
	Name   string `json:"name"`
	ID     string `json:"id"`
	Status string `json:"status"`
}

func Inventory(raw []byte, private bool) ([]Agent, error) {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	opening, err := decoder.Token()
	if err != nil || opening != json.Delim('{') {
		return nil, observationError
	}
	names := []string{}
	entries := map[string]json.RawMessage{}
	for decoder.More() {
		key, err := decoder.Token()
		if err != nil {
			return nil, observationError
		}
		name, ok := key.(string)
		if !ok || !agentAlias.MatchString(name) {
			return nil, observationError
		}
		if _, exists := entries[name]; exists {
			return nil, observationError
		} else {
			names = append(names, name)
		}
		var row json.RawMessage
		if decoder.Decode(&row) != nil {
			return nil, observationError
		}
		entries[name] = row
	}
	if closing, err := decoder.Token(); err != nil || closing != json.Delim('}') {
		return nil, observationError
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, observationError
	}
	agents := make([]Agent, 0, len(names))
	seen := map[string]bool{}
	for _, name := range names {
		var row map[string]json.RawMessage
		if json.Unmarshal(entries[name], &row) != nil || row == nil {
			return nil, observationError
		}
		a := Agent{Name: name}
		for _, ch := range name {
			a.Art = (31*a.Art + int(ch)) % 6
		}
		if value := row["island"]; len(value) > 0 && string(value) != "null" {
			if n, ok := safeNumber(value); !ok || n < 0 || n >= 6 {
				return nil, observationError
			} else {
				a.Art = int(n)
			}
		}
		if private {
			if host := row["host"]; jsonTruthy(host) && json.Unmarshal(host, &a.Host) != nil {
				return nil, observationError
			}
			if limit := row["limit"]; len(limit) > 0 && string(limit) != "null" {
				if n, ok := safeNumber(limit); !ok || n < 0 || int64(int(n)) != n {
					return nil, observationError
				} else {
					a.Limit = int(n)
				}
			}
			if value := row["t3"]; len(value) > 0 && string(value) != "null" {
				if json.Unmarshal(value, &a.T3) != nil {
					return nil, observationError
				}
			}
		}
		// A tracked host record is metadata, never local execution authority.
		if !private && !jsonTruthy(row["sandbox"]) && jsonTruthy(row["host"]) {
			if json.Unmarshal(row["host"], &a.Host) != nil {
				return nil, observationError
			}
			a.Unavailable = true
		}
		keys := []string{a.Host}
		if a.Host != "" {
			if !filepath.IsAbs(a.Host) || jsonTruthy(row["sandbox"]) || jsonTruthy(row["sandboxId"]) {
				return nil, observationError
			}
		} else {
			if json.Unmarshal(row["sandbox"], &a.Sandbox) != nil || json.Unmarshal(row["sandboxId"], &a.SandboxID) != nil ||
				!validSandboxName(a.Sandbox) || !agentAlias.MatchString(a.SandboxID) {
				return nil, observationError
			}
			keys = []string{"name:" + a.Sandbox, "id:" + a.SandboxID}
		}
		for _, key := range keys {
			if seen[key] {
				return nil, observationError
			}
			seen[key] = true
		}
		agents = append(agents, a)
	}
	return agents, nil
}

func jsonTruthy(raw json.RawMessage) bool {
	var value any
	if json.Unmarshal(raw, &value) != nil {
		return false
	}
	switch v := value.(type) {
	case nil:
		return false
	case string:
		return v != ""
	case bool:
		return v
	case float64:
		return v != 0
	default:
		return true
	}
}

func safeNumber(raw json.RawMessage) (int64, bool) {
	var value *float64
	if json.Unmarshal(raw, &value) != nil || value == nil || *value > largestSafeInteger || *value < -largestSafeInteger {
		return 0, false
	}
	integer := int64(*value)
	return integer, float64(integer) == *value
}

const rosterLimit = 1 << 20

func readRoster(path string) ([]byte, error) {
	// Open without waiting on a FIFO, then verify the opened file itself.
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() || info.Size() > rosterLimit {
		return nil, observationError
	}
	raw, err := io.ReadAll(io.LimitReader(file, rosterLimit+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > rosterLimit {
		return nil, observationError
	}
	return raw, nil
}
