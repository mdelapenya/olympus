package observatory

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"

	"golang.org/x/sys/unix"
)

// teamRoster joins by handle. Only a private mapping selected by the operator
// can authorize local observation; tracked paths alone never grant execution.
func (c Collection) teamRoster() ([]Agent, error) {
	raw, err := readTeamInventory(c.Root)
	if err != nil {
		return nil, err
	}
	var mapping []byte
	if c.Mapping != "" {
		mapping, err = readRoster(c.Mapping)
		if err != nil {
			return nil, err
		}
	}
	return JoinTeamInventory(raw, mapping)
}

// JoinTeamInventory resolves observation targets from captured team and private data.
// A nil mapping leaves every host unauthorized.
func JoinTeamInventory(raw, mapping []byte) ([]Agent, error) {
	agents, err := Inventory(raw, false)
	if err != nil || mapping == nil {
		return agents, err
	}
	// Inventory permits preference-only overrides after targets are supplied.
	overrides, err := mappingRows(mapping)
	if err != nil {
		return nil, err
	}
	var tracked map[string]map[string]json.RawMessage
	if json.Unmarshal(raw, &tracked) != nil {
		return nil, observationError
	}
	known := map[string]bool{}
	for i, a := range agents {
		known[a.Name] = true
		row, ok := overrides[a.Name]
		if !ok {
			continue
		}
		base := tracked[a.Name]
		for _, key := range []string{"sandbox", "sandboxId", "host"} {
			if v, present := row[key]; present {
				var supplied, recorded string
				if json.Unmarshal(v, &supplied) != nil {
					return nil, observationError
				}
				_ = json.Unmarshal(base[key], &recorded)
				if supplied != recorded || (key == "host" && a.Sandbox != "" && supplied != "") {
					return nil, joinError("mapping target conflicts with team record for " + a.Name)
				}
			}
		}
		merged := map[string]json.RawMessage{}
		for k, v := range base {
			merged[k] = v
		}
		// Runtime history requires explicit authorization in the private mapping.
		delete(merged, "t3")
		for _, key := range []string{"limit", "t3", "island"} {
			if v, ok := row[key]; ok {
				merged[key] = v
			}
		}
		// Retain unavailable hosts unless their matching private path was explicit.
		hostAuthorized := a.Host == "" || jsonTruthy(row["host"])
		encoded, _ := json.Marshal(map[string]any{a.Name: merged})
		joined, err := Inventory(encoded, true)
		if err != nil {
			return nil, err
		}
		joined[0].Unavailable = !hostAuthorized
		agents[i] = joined[0]
	}
	for name := range overrides {
		if !known[name] {
			return nil, joinError("mapping handle " + name + " is absent from team inventory")
		}
	}
	return agents, nil
}

func mappingRows(raw []byte) (map[string]map[string]json.RawMessage, error) {
	// Validate duplicate keys and handle syntax before decoding preference rows.
	// Preference-only rows need not repeat the recorded target identity.
	decoder := json.NewDecoder(bytes.NewReader(raw))
	token, err := decoder.Token()
	if err != nil || token != json.Delim('{') {
		return nil, observationError
	}
	rows := map[string]map[string]json.RawMessage{}
	for decoder.More() {
		token, err := decoder.Token()
		name, ok := token.(string)
		if err != nil || !ok || !agentAlias.MatchString(name) {
			return nil, observationError
		}
		if _, exists := rows[name]; exists {
			return nil, observationError
		}
		var row map[string]json.RawMessage
		if decoder.Decode(&row) != nil || row == nil {
			return nil, observationError
		}
		rows[name] = row
	}
	if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
		return nil, observationError
	}
	if _, err := decoder.Token(); err != io.EOF {
		return nil, observationError
	}
	return rows, nil
}

// Team directory components and inventory must not redirect to another roster.
func readTeamInventory(root string) ([]byte, error) {
	const dirs = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC | unix.O_NOFOLLOW
	fd, err := unix.Open(filepath.Clean(root), dirs, 0)
	if err != nil {
		return nil, observationError
	}
	defer unix.Close(fd)
	team, err := unix.Openat(fd, "team", dirs, 0)
	if err != nil {
		return nil, observationError
	}
	defer unix.Close(team)
	inventory, err := unix.Openat(team, "agents.json", unix.O_RDONLY|unix.O_NONBLOCK|unix.O_CLOEXEC|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, observationError
	}
	file := os.NewFile(uintptr(inventory), "agents.json")
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > rosterLimit {
		return nil, observationError
	}
	raw, err := io.ReadAll(io.LimitReader(file, rosterLimit+1))
	if err != nil || len(raw) > rosterLimit {
		return nil, observationError
	}
	return raw, nil
}

type joinError string

func (e joinError) Error() string { return string(e) }
