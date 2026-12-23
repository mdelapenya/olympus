package factory

import (
	"bytes"
	"context"
	"crypto/sha256"
	_ "embed"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

//go:embed writer.sh
var writerScript string

const blogSkillsRevision = "0b6568447ba3d41b40ce827c26db0f8d06f91877"

type writerArtifact struct {
	name, url, digest string
}

// The releases are pinned here, never supplied by a repository or a sandbox.
func writerArtifacts(arch string) ([]writerArtifact, error) {
	var hugoArch, nodeArch, hugoSHA, nodeSHA string
	switch arch {
	case "x86_64":
		hugoArch, nodeArch = "amd64", "x64"
		hugoSHA = "c41672a0725d307758a132bc94a962e59760eb33f9ba08c991b81f9881d6fa7d"
		nodeSHA = "dde10a3a9dc4b3a942ecd0aef322dd9ed3ad869eebe7988cfba8101efd6ea937"
	case "aarch64":
		hugoArch, nodeArch = "arm64", "arm64"
		hugoSHA = "5b190e5d2836c09efe25cc6249f70bde8a6c5331ef412a4c9137e9d5de89a515"
		nodeSHA = "b6f6681e3560e4d61ffbcd6686e25640624276f4b6b28015647bbeee0fb9a5a8"
	default:
		return nil, errors.New("Writer tools require a Linux amd64 or arm64 sandbox.")
	}
	return []writerArtifact{
		{"hugo", "https://github.com/gohugoio/hugo/releases/download/v0.169.0/hugo_extended_0.169.0_linux-" + hugoArch + ".tar.gz", hugoSHA},
		{"node", "https://nodejs.org/dist/v24.24.0/node-v24.24.0-linux-" + nodeArch + ".tar.gz", nodeSHA},
		{"skills", "https://codeload.github.com/mdelapenya/blog-skills/tar.gz/" + blogSkillsRevision, "9c1cd060edab4c1a2dc1faef57ec8c69966373c4621479d4660c0ce574922cb3"},
	}, nil
}

// Download on the host without granting the sandbox additional network access.
func (s Service) writerDownload(ctx context.Context, a writerArtifact) (io.Reader, error) {
	ctx, cancel := context.WithTimeout(ctx, 3*time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.url, nil)
	if err != nil {
		return nil, err
	}
	client := s.HTTPClient
	if client == nil {
		client = http.DefaultClient
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, fmt.Errorf("Could not download the pinned writer %s archive.", a.name)
	}
	defer resp.Body.Close()
	const limit = 80 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil || len(data) > limit || resp.StatusCode != http.StatusOK || fmt.Sprintf("%x", sha256.Sum256(data)) != a.digest {
		return nil, fmt.Errorf("Could not verify the pinned writer %s archive.", a.name)
	}
	return bytes.NewReader(data), nil
}

func (s Service) readinessRole(ctx context.Context, sandbox, member, role, runtime string, apply bool) error {
	if role != "writer" {
		return nil
	}
	if !validSandboxName(sandbox) || !handle.MatchString(member) || (runtime != "codex" && runtime != "claude") {
		return errors.New("Invalid sandbox, member or runtime for writer setup.")
	}
	arch, err := s.runSandbox(ctx, "Could not detect the writer sandbox architecture.", "exec", sandbox, "--", "uname", "-m")
	if err != nil {
		return err
	}
	artifacts, err := writerArtifacts(strings.TrimSpace(string(arch)))
	if err != nil {
		return err
	}
	for _, a := range artifacts {
		if err := s.ensureWriterArtifact(ctx, sandbox, member, runtime, a, apply); err != nil {
			return err
		}
	}
	return nil
}

func (s Service) ensureWriterArtifact(ctx context.Context, sandbox, member, runtime string, a writerArtifact, apply bool) error {
	args := []string{sandbox, "--", "sh", "-c", writerScript, "olympus-writer", a.name, a.digest, runtime, member}
	probe := func() (bool, error) {
		out, err := s.runSandbox(ctx, "Could not check writer "+a.name+".", append([]string{"exec"}, args...)...)
		if err != nil {
			return false, err
		}
		switch strings.TrimSpace(string(out)) {
		case "ready":
			return true, nil
		case "missing":
			return false, nil
		default:
			return false, errors.New("Unexpected writer readiness response.")
		}
	}
	ready, err := probe()
	if err != nil || ready {
		return err
	}
	if apply {
		data, err := s.writerDownload(ctx, a)
		if err != nil {
			return err
		}
		opts := ExecOptions{Stdin: data, Timeout: 10 * time.Minute, Failure: "Could not install writer " + a.name + ". Check sandbox disk space and existing user files."}
		install := append([]string{"exec", "-i"}, args...)
		if err := s.enrollmentCommand(ctx, opts, append(install, "install")...); err != nil {
			return err
		}
		if ready, err = probe(); err != nil || ready {
			return err
		}
	}
	return fmt.Errorf("Writer %s missing or incompatible.", a.name)
}
