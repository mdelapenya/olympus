package observatory

import (
	"bytes"
	"io"
	"os"
	"regexp"
	"strings"

	"golang.org/x/sys/unix"
)

var profileAlias = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

func readProfile(root, alias string, image bool) ([]byte, bool) {
	if root == "" || !profileAlias.MatchString(alias) {
		return nil, false
	}
	const dirFlags = unix.O_RDONLY | unix.O_DIRECTORY | unix.O_CLOEXEC
	rootFD, err := unix.Open(root, dirFlags, 0)
	if err != nil {
		return nil, false
	}
	defer unix.Close(rootFD)
	teamFD, err := unix.Openat(rootFD, "team", dirFlags|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, false
	}
	defer unix.Close(teamFD)
	aliasFD, err := unix.Openat(teamFD, strings.ToLower(alias), dirFlags|unix.O_NOFOLLOW, 0)
	if err != nil {
		return nil, false
	}
	defer unix.Close(aliasFD)
	filename, limit := "soul.md", int64(128*1024)
	if image {
		filename, limit = "portrait.png", 10*1024*1024
	}
	fd, err := unix.Openat(aliasFD, filename, unix.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, false
	}
	file := os.NewFile(uintptr(fd), filename)
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > limit {
		return nil, false
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || int64(len(data)) > limit || image && !bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")) {
		return nil, false
	}
	return data, true
}
