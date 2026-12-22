package observatory

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net"
	"os"
	"os/exec"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

var readerKeyPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

func loadReaderKey(path string) (string, error) {
	key := make([]byte, 32)
	if _, err := rand.Read(key); err != nil {
		return "", err
	}
	fd, err := unix.Open(path, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL|unix.O_NOFOLLOW|unix.O_CLOEXEC, 0600)
	if err == nil {
		f := os.NewFile(uintptr(fd), path)
		_, writeErr := f.WriteString(hex.EncodeToString(key))
		if err := errors.Join(writeErr, f.Close()); err != nil {
			return "", err
		}
	} else if !errors.Is(err, unix.EEXIST) {
		return "", err
	}

	fd, err = unix.Open(path, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return "", err
	}
	f := os.NewFile(uintptr(fd), path)
	defer f.Close()
	var stat unix.Stat_t
	if err := unix.Fstat(fd, &stat); err != nil {
		return "", err
	}
	if stat.Mode&unix.S_IFMT != unix.S_IFREG || stat.Mode&0077 != 0 || stat.Uid != uint32(os.Getuid()) || stat.Size > 4096 {
		return "", errors.New("unsafe reader key")
	}
	raw, err := io.ReadAll(io.LimitReader(f, 4097))
	if err != nil {
		return "", err
	}
	secret := strings.TrimSpace(string(raw))
	if len(raw) > 4096 || !readerKeyPattern.MatchString(secret) {
		return "", errors.New("invalid reader key")
	}
	return secret, nil
}

func validBearer(value, secret string) bool {
	return subtle.ConstantTimeCompare([]byte(value), []byte("Bearer "+secret)) == 1
}

func sameLogin(ctx context.Context, local, remote net.Addr) bool {
	return verifyLoginSocket(ctx, local, remote, exec.CommandContext)
}

func verifyLoginSocket(ctx context.Context, local, remote net.Addr, command func(context.Context, string, ...string) *exec.Cmd) bool {
	server, okServer := local.(*net.TCPAddr)
	client, okClient := remote.(*net.TCPAddr)
	if !okServer || !okClient || server.IP.String() != "127.0.0.1" || client.IP.String() != "127.0.0.1" || server.Port <= 0 || client.Port <= 0 {
		return false
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := command(ctx, "/usr/sbin/lsof", "-nP", "-a", "-u", strconv.Itoa(os.Getuid()), "-iTCP:"+strconv.Itoa(server.Port), "-sTCP:ESTABLISHED", "-Fn")
	pipe, err := cmd.StdoutPipe()
	if err != nil || cmd.Start() != nil {
		return false
	}
	const limit = 1024 * 1024
	output, readErr := io.ReadAll(io.LimitReader(pipe, limit+1))
	if readErr != nil || len(output) > limit {
		cancel()
	}
	if cmd.Wait() != nil || ctx.Err() != nil || readErr != nil || len(output) > limit {
		return false
	}
	expected := "n" + client.String() + "->" + server.String()
	for _, line := range strings.Split(string(output), "\n") {
		if line == expected {
			return true
		}
	}
	return false
}
