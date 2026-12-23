package observatory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"golang.org/x/sys/unix"
)

const commandOutputLimit = 8 << 20
const artifactLimit = 32 << 20
const remoteProbeScript = `umask 077
dir=$(mktemp -d /tmp/olympus.XXXXXXXXXX) || exit 1
trap 'rm -rf -- "$dir"' EXIT
trap 'exit 1' HUP INT TERM
cat > "$dir/olympus" && chmod 700 "$dir/olympus" || exit 1
timeout -k 1s 11s "$dir/olympus" observatory probe "$@"`

var probeFailed = errors.New("Probe failed")
var identityChanged = errors.New("Identity changed")
var targetStopped = errors.New("Stopped")

func (c Collection) command(ctx context.Context, bin string, args []string, input io.Reader) ([]byte, error) {
	run := c.Run
	if run == nil {
		run = RunCommand
	}
	output, err := run(ctx, "", bin, args, input, commandOutputLimit)
	if err != nil || len(output) > commandOutputLimit || ctx.Err() != nil {
		return nil, probeFailed
	}
	return output, nil
}

func (c Collection) boxes(ctx context.Context) ([]Box, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	output, err := c.command(ctx, "sbx", []string{"ls", "--json"}, nil)
	var boxes []Box
	if err != nil || json.Unmarshal(output, &boxes) != nil || boxes == nil {
		return nil, probeFailed
	}
	seenNames, seenIDs := map[string]bool{}, map[string]bool{}
	for _, box := range boxes {
		if !validSandboxName(box.Name) || !agentAlias.MatchString(box.ID) || seenNames[box.Name] || seenIDs[box.ID] {
			return nil, probeFailed
		}
		seenNames[box.Name], seenIDs[box.ID] = true, true
	}
	return boxes, nil
}

func boundStatus(a Agent, boxes []Box) string {
	seenNames, seenIDs := map[string]bool{}, map[string]bool{}
	for _, box := range boxes {
		if seenNames[box.Name] || seenIDs[box.ID] {
			return "Unavailable"
		}
		seenNames[box.Name], seenIDs[box.ID] = true, true
	}
	if !validSandboxName(a.Sandbox) || !agentAlias.MatchString(a.SandboxID) {
		return "Unavailable"
	}
	for _, box := range boxes {
		if box.Name != a.Sandbox {
			continue
		}
		if box.ID != a.SandboxID {
			return "Identity changed"
		}
		switch box.Status {
		case "running":
			return "Connected"
		case "stopped":
			return "Stopped"
		default:
			return "Unavailable"
		}
	}
	return "Unavailable"
}

func (c Collection) remote(ctx context.Context, a Agent, operands []string) ([]byte, error) {
	if err := c.checkTarget(ctx, a); err != nil {
		return nil, err
	}
	ssh := []string{"-T", "-oBatchMode=yes", "-oStrictHostKeyChecking=yes", "-oConnectTimeout=3", a.Sandbox + ".sbx"}
	arch, err := c.command(ctx, "ssh", append(append([]string{}, ssh...), "uname", "-sm"), nil)
	if err != nil {
		return nil, probeFailed
	}
	var artifact string
	switch string(bytes.TrimSpace(arch)) {
	case "Linux x86_64":
		artifact = "olympus-linux-amd64"
	case "Linux aarch64":
		artifact = "olympus-linux-arm64"
	default:
		return nil, probeFailed
	}
	dir := c.ProbeDir
	if dir == "" {
		exe, err := os.Executable()
		if err != nil {
			return nil, probeFailed
		}
		dir = filepath.Dir(exe)
	}
	path := filepath.Join(dir, artifact)
	stat, err := os.Lstat(path)
	if err != nil || !stat.Mode().IsRegular() || stat.Size() < 1 || stat.Size() > artifactLimit {
		return nil, probeFailed
	}
	file, err := openProbeArtifact(path, stat)
	if err != nil {
		return nil, probeFailed
	}
	defer file.Close()

	if err := c.checkTarget(ctx, a); err != nil {
		return nil, err
	}
	argv := append(ssh, "sh", "-c", "'"+shellQuotedScript(remoteProbeScript)+"'", "olympus")
	output, err := c.command(ctx, "ssh", append(argv, operands...), io.NewSectionReader(file, 0, stat.Size()))
	if err != nil {
		return nil, err
	}
	if err := c.checkTarget(ctx, a); err != nil {
		return nil, err
	}
	return output, nil
}

func openProbeArtifact(path string, expected os.FileInfo) (*os.File, error) {
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_NONBLOCK|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, probeFailed
	}
	file := os.NewFile(uintptr(fd), path)
	opened, err := file.Stat()
	if err != nil || !opened.Mode().IsRegular() || !os.SameFile(expected, opened) ||
		opened.Size() < 1 || opened.Size() > artifactLimit || opened.Size() != expected.Size() {
		file.Close()
		return nil, probeFailed
	}
	return file, nil
}

func shellQuotedScript(script string) string {
	return string(bytes.ReplaceAll([]byte(script), []byte("'"), []byte("'\\''")))
}

func (c Collection) Inspect(ctx context.Context, a Agent, boxes []Box) (string, ProbeResult, error) {
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	var result ProbeResult
	var err error
	if a.Unavailable {
		return "Unavailable", result, nil
	}
	if a.Limit < 0 || int64(a.Limit) > largestSafeInteger {
		return "Probe failed", result, probeFailed
	}
	if a.Host != "" {
		if !filepath.IsAbs(a.Host) {
			return "Probe failed", result, probeFailed
		}
		result, err = c.Probe.Observe(ctx, a.Host, a.Limit, a.T3)
	} else {
		if status := boundStatus(a, boxes); status != "Connected" {
			return status, result, nil
		}
		mode := "git"
		if a.T3 {
			mode = "t3"
		}
		var output []byte
		output, err = c.remote(ctx, a, []string{"observe", strconv.Itoa(a.Limit), mode})
		if err == identityChanged || err == targetStopped {
			return err.Error(), result, nil
		}
		if err == nil {
			var status string
			status, result, err = decodeObservation(output, a.T3)
			if status != "" && err == nil {
				return status, result, nil
			}
		}
	}
	if err != nil || ctx.Err() != nil {
		return "Probe failed", ProbeResult{}, probeFailed
	}
	result, _, err = validateObservation(result, a.T3, c.now())
	if err != nil {
		return "Probe failed", ProbeResult{}, probeFailed
	}
	return "Connected", result, nil
}

func (c Collection) ReadActivity(ctx context.Context, name, kind string, ref, page int64) (json.RawMessage, error) {
	switch kind {
	case "threads", "thread", "session", "turn", "subagent", "tool", "children":
	default:
		return nil, observationError
	}
	if c.Mapping == "" || ref < 0 || page < 0 || ref > largestSafeInteger || page > largestSafeInteger {
		return nil, observationError
	}
	ctx, cancel := context.WithTimeout(ctx, 12*time.Second)
	defer cancel()
	a, err := c.readerAgent(name)
	if err != nil {
		return nil, err
	}
	var raw json.RawMessage
	if a.Host != "" {
		raw, err = c.Probe.Read(ctx, a.Host, kind, ref, page)
	} else {
		if !c.running(ctx, a) {
			return nil, probeFailed
		}
		raw, err = c.remote(ctx, a, []string{"read", kind, strconv.FormatInt(ref, 10), strconv.FormatInt(page, 10)})
	}
	var detail struct {
		Rows []json.RawMessage `json:"rows"`
	}
	if err != nil || len(raw) > commandOutputLimit || json.Unmarshal(raw, &detail) != nil || detail.Rows == nil {
		return nil, probeFailed
	}
	if a.Host == "" && !c.running(ctx, a) {
		return nil, probeFailed
	}
	current, err := c.readerAgent(name)
	if ctx.Err() != nil || err != nil || current != a {
		return nil, probeFailed
	}
	return raw, nil
}

func (c Collection) readerAgent(name string) (Agent, error) {
	roster, err := c.roster()
	if err == nil {
		for _, agent := range roster {
			if agent.Name == name && agent.T3 && !agent.Unavailable {
				return agent, nil
			}
		}
	}
	return Agent{}, observationError
}

func (c Collection) running(ctx context.Context, a Agent) bool {
	boxes, err := c.boxes(ctx)
	return err == nil && boundStatus(a, boxes) == "Connected"
}

func (c Collection) checkTarget(ctx context.Context, a Agent) error {
	boxes, err := c.boxes(ctx)
	if err != nil {
		return probeFailed
	}
	switch boundStatus(a, boxes) {
	case "Connected":
		return nil
	case "Identity changed":
		return identityChanged
	case "Stopped":
		return targetStopped
	default:
		return probeFailed
	}
}
