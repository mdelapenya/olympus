package observatory

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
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

func randomToken() string {
	var b [32]byte
	rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (s *Server) readerEnabled() bool {
	return s.secret != "" || (s.config.Login && !s.config.Demo)
}

func (s *Server) authorized(auth string) bool {
	if s.secret != "" && validBearer(auth, s.secret) {
		return true
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.session != "" && time.Now().Before(s.sessionUntil) && validBearer(auth, s.session)
}

func (s *Server) login(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	auth := r.Header.Values("Authorization")
	if !exactHeader(r, "Sec-Fetch-Site", "same-origin") || !exactHeader(r, "Origin", "http://"+r.Host) || len(auth) != 1 || s.ticket == "" || !time.Now().Before(s.ticketUntil) || !validBearer(auth[0], s.ticket) {
		w.WriteHeader(http.StatusForbidden)
		return
	}
	s.ticket = ""
	s.session = randomToken()
	s.sessionUntil = time.Now().Add(8 * time.Hour)
	w.Header().Set("Content-Type", "text/plain")
	io.WriteString(w, s.session)
}
