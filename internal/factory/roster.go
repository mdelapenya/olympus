package factory

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const maxMetadata = 256 * 1024

var (
	handle     = regexp.MustCompile(`^[a-z][a-z0-9]*(-[a-z0-9]+)*$`)
	githubName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9-]*$`)
)

type Service struct {
	afterEnrollment       func(EnrollmentRecord) error
	FactoryRoot           string
	Runner                Runner
	HTTPClient            *http.Client
	Clock                 func() time.Time
	GitHubListen          func(context.Context, string, string) (net.Listener, error)
	GitHubApprovalTimeout time.Duration
}

func canonicalPath(path string) (string, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return "", err
	}
	return filepath.EvalSymlinks(path)
}

func containsDirectory(root os.FileInfo, path string) (bool, error) {
	for {
		info, err := os.Stat(path)
		if err != nil {
			return false, err
		}
		if os.SameFile(root, info) {
			return true, nil
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false, nil
		}
		path = parent
	}
}

const readFlags = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK

func (s Service) TeamRoot(ctx context.Context, directory string) (string, error) {
	root, err := s.openTeamRoot(ctx, directory)
	if err != nil {
		return "", err
	}
	defer root.Close()
	return root.Name(), nil
}

func (s Service) openTeamRoot(ctx context.Context, directory string) (*os.File, error) {
	root, err := canonicalPath(directory)
	if err != nil {
		return nil, fmt.Errorf("Could not resolve the team checkout: %w", err)
	}
	upstream, err := canonicalPath(s.FactoryRoot)
	if err != nil {
		return nil, errors.New("Could not resolve the factory checkout.")
	}
	fd, err := unix.Open(root, readFlags|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, fmt.Errorf("Could not open the team checkout: %w", err)
	}
	checkout := os.NewFile(uintptr(fd), root)
	if err := separateCheckouts(checkout, upstream); err != nil {
		checkout.Close()
		return nil, err
	}
	if err := s.verifyTeamRoot(ctx, checkout); err != nil {
		checkout.Close()
		return nil, err
	}
	return checkout, nil
}

func separateCheckouts(checkout *os.File, upstream string) error {
	teamInfo, err := checkout.Stat()
	if err != nil {
		return errors.New("Could not identify the team checkout.")
	}
	factoryInfo, err := os.Stat(upstream)
	if err != nil || !factoryInfo.IsDir() {
		return errors.New("Could not identify the factory checkout.")
	}
	teamContainsFactory, err := containsDirectory(teamInfo, upstream)
	if err != nil {
		return errors.New("Could not verify the factory checkout location.")
	}
	factoryContainsTeam, err := containsDirectory(factoryInfo, checkout.Name())
	if err != nil {
		return errors.New("Could not verify the team checkout location.")
	}
	if teamContainsFactory || factoryContainsTeam {
		return errors.New("Use a separate Git checkout for team metadata.")
	}
	return nil
}

func (s Service) verifyTeamRoot(ctx context.Context, checkout *os.File) error {
	root := checkout.Name()
	runner := s.Runner
	if runner == nil {
		runner = commandRunner{}
	}
	const failure = "git -C failed. Check ENROLLMENT.md for recovery."
	out, err := runner.Run(ctx, "git", []string{"-C", root, "rev-parse", "--show-toplevel"}, ExecOptions{Failure: failure})
	if err != nil {
		return errors.New(failure)
	}
	top := trimProbeOutput(decodeProbeOutput(out))
	absolute, err := canonicalPath(top)
	if !filepath.IsAbs(top) || err != nil || absolute != root {
		return errors.New("Pass the root of the team Git checkout.")
	}
	opened, openErr := checkout.Stat()
	verified, statErr := os.Stat(top)
	if openErr != nil || statErr != nil || !os.SameFile(opened, verified) {
		return errors.New("Pass the root of the team Git checkout.")
	}
	return nil
}

func ReadAgents(checkout *os.File) (map[string]json.RawMessage, error) {
	path := filepath.Join(checkout.Name(), "team", "agents.json")
	invalid := fmt.Errorf("Invalid metadata file: %s", path)
	teamFD, err := unix.Openat(int(checkout.Fd()), "team", readFlags|unix.O_DIRECTORY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, invalid
	}
	defer unix.Close(teamFD)
	fd, err := unix.Openat(teamFD, "agents.json", readFlags, 0)
	if errors.Is(err, os.ErrNotExist) {
		return map[string]json.RawMessage{}, nil
	}
	if err != nil {
		return nil, invalid
	}
	file := os.NewFile(uintptr(fd), path)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxMetadata {
		return nil, invalid
	}
	data, err := io.ReadAll(io.LimitReader(file, maxMetadata+1))
	if err != nil || len(data) > maxMetadata {
		return nil, invalid
	}
	data = bytes.ToValidUTF8(data, []byte("\uFFFD"))
	if !json.Valid(data) {
		return nil, errors.New("Invalid JSON in team agent inventory.")
	}
	var agents map[string]json.RawMessage
	if err := json.Unmarshal(data, &agents); err != nil || agents == nil {
		return nil, errors.New("Invalid team agent inventory.")
	}
	return agents, nil
}

func (s Service) Roster(ctx context.Context, directory string) (string, error) {
	return s.roster(ctx, directory, false)
}

func (s Service) roster(ctx context.Context, directory string, human bool) (string, error) {
	root, err := s.openTeamRoot(ctx, directory)
	if err != nil {
		return "", err
	}
	defer root.Close()
	agents, err := ReadAgents(root)
	if err != nil {
		return "", err
	}
	names := make([]string, 0, len(agents))
	for name := range agents {
		names = append(names, name)
	}
	// The legacy en-US comparator orders the permitted handle characters
	// with hyphen first, then digits, then lowercase letters.
	slices.Sort(names)
	var result strings.Builder
	result.WriteString("member\tapp")
	for _, name := range names {
		var item map[string]any
		_ = json.Unmarshal(agents[name], &item)
		app, valid := item["githubApp"].(string)
		if host, ok := item["host"].(string); ok && filepath.IsAbs(host) && item["sandbox"] == nil && item["sandboxId"] == nil {
			_, present := item["githubApp"]
			if handle.MatchString(name) && (!present || valid && app == "") {
				if human {
					fmt.Fprintf(&result, "\n%s\t(unconfigured)", name)
				}
				continue
			}
		}
		if !handle.MatchString(name) || !githubName.MatchString(app) {
			return "", errors.New("Invalid GitHub roster metadata.")
		}
		fmt.Fprintf(&result, "\n%s\t%s", name, app)
	}
	return result.String(), nil
}
