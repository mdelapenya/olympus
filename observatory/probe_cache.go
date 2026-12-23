package observatory

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sync"
	"time"
)

// A server owns its multiplexing sockets. A replacement using the same
// display name must never inherit an old sandbox's connection or architecture.
type probeCache struct {
	dir     string
	targets sync.Map // name + immutable ID -> *probeTarget
	mu      sync.Mutex
	files   map[string]cachedArtifact
}
type cachedArtifact struct {
	stat   os.FileInfo
	digest string
}
type probeTarget struct {
	name, socket string
	mu           sync.Mutex
	arch         string
}

func newProbeCache() *probeCache {
	// Keep ControlPath short even on macOS, where TMPDIR can be very long.
	dir, _ := os.MkdirTemp("/tmp", "olympus-")
	return &probeCache{dir: dir, files: make(map[string]cachedArtifact)}
}
func (p *probeCache) target(a Agent) *probeTarget {
	if p == nil {
		return nil
	}
	key := a.Sandbox + "\x00" + a.SandboxID
	t := &probeTarget{name: a.Sandbox}
	if p.dir != "" {
		t.socket = filepath.Join(p.dir, digestString(key)[:32])
	}
	v, _ := p.targets.LoadOrStore(key, t)
	return v.(*probeTarget)
}
func (p *probeCache) close() {
	if p.dir == "" {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	p.targets.Range(func(_, v any) bool {
		t := v.(*probeTarget)
		if _, err := os.Lstat(t.socket); err == nil {
			_ = exec.CommandContext(ctx, "ssh", "-S", t.socket, "-O", "exit", t.name+".sbx").Run()
		}
		return true
	})
	_ = os.RemoveAll(p.dir)
}
func (p *probeCache) digest(f *os.File, stat os.FileInfo) (string, error) {
	if p != nil {
		p.mu.Lock()
		defer p.mu.Unlock()
		if old, ok := p.files[f.Name()]; ok && os.SameFile(stat, old.stat) && stat.Size() == old.stat.Size() && stat.ModTime() == old.stat.ModTime() {
			return old.digest, nil
		}
	}
	hash := sha256.New()
	if _, err := io.CopyN(hash, io.NewSectionReader(f, 0, stat.Size()), stat.Size()); err != nil {
		return "", err
	}
	digest := hex.EncodeToString(hash.Sum(nil))
	if p != nil {
		p.files[f.Name()] = cachedArtifact{stat, digest}
	}
	return digest, nil
}
