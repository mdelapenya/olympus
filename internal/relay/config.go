// Package relay serves authenticated GitHub deliveries and host wake notifications.
package relay

import (
	"bytes"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/mdelapenya/olympus/internal/wake"
)

type route struct {
	Observer       string `json:"observer"`
	InstallationID int64  `json:"installation_id"`
	RepositoryID   int64  `json:"repository_id"`
}

type host struct {
	Name        string  `json:"name"`
	Fingerprint string  `json:"fingerprint"`
	Epoch       string  `json:"epoch"`
	Routes      []route `json:"routes"`
}

type observer struct {
	Name       string `json:"name"`
	SecretFile string `json:"secret_file"`
	Previous   string `json:"previous_secret_file"`
}

type config struct {
	DSN       string     `json:"dsn"`
	Webhook   string     `json:"webhook_addr"`
	Consumer  string     `json:"consumer_addr"`
	Cert      string     `json:"cert_file"`
	Key       string     `json:"key_file"`
	CA        string     `json:"client_ca_file"`
	Digest    string     `json:"digest_key_file"`
	Observers []observer `json:"observers"`
	Hosts     []*host    `json:"hosts"`
}

type installation struct {
	observer string
	id       int64
}

// Server holds a single immutable enrollment snapshot. Shutdown invalidates
// outstanding requests under the same lock as poll selection and ACK commit.
type Server struct {
	webhook, consumer string
	cert              tls.Certificate
	ca                *x509.CertPool
	digest            []byte
	secrets           map[string][][]byte
	hosts             map[string]*host
	destinations      map[route][]string
	limits            map[installation]*window
	global            window
	slots             chan struct{}

	mu      sync.Mutex
	closed  bool
	changed chan struct{}
	store   wake.Store
}

var (
	nameRE    = regexp.MustCompile(`^[a-z0-9_-]{1,48}$`)
	errConfig = errors.New("invalid or inaccessible private relay configuration")
)

func private(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, errConfig
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0077 != 0 || info.Size() > 1<<20 {
		return nil, errConfig
	}
	return io.ReadAll(f)
}

func validHash(v string) bool {
	decoded, err := hex.DecodeString(v)
	return err == nil && len(decoded) == sha256.Size && strings.ToLower(v) == v && v != strings.Repeat("0", 64)
}

// Load validates all bindings before returning the private store DSN.
func Load(path string) (*Server, string, error) {
	raw, err := private(path)
	if err != nil {
		return nil, "", errConfig
	}
	var c config
	if strict(raw, &c) != nil || c.DSN == "" || c.Webhook == "" || c.Consumer == "" || c.Webhook == c.Consumer || len(c.Observers) == 0 || len(c.Hosts) == 0 {
		return nil, "", errConfig
	}
	s := &Server{
		webhook:      c.Webhook,
		consumer:     c.Consumer,
		ca:           x509.NewCertPool(),
		secrets:      make(map[string][][]byte),
		hosts:        make(map[string]*host),
		destinations: make(map[route][]string),
		limits:       make(map[installation]*window),
		slots:        make(chan struct{}, 4),
		changed:      make(chan struct{}),
	}
	pem, err := os.ReadFile(c.CA)
	if err != nil || !s.ca.AppendCertsFromPEM(pem) {
		return nil, "", errConfig
	}
	cert, err := os.ReadFile(c.Cert)
	if err != nil {
		return nil, "", errConfig
	}
	key, err := private(c.Key)
	if err != nil {
		return nil, "", errConfig
	}
	s.cert, err = tls.X509KeyPair(cert, key)
	if err != nil {
		return nil, "", errConfig
	}

	used := map[string]bool{}
	secret := func(path string) ([]byte, error) {
		b, err := private(path)
		b = bytes.TrimSuffix(b, []byte("\n"))
		if err != nil || len(b) < 32 || used[string(b)] {
			return nil, errConfig
		}
		used[string(b)] = true
		return b, nil
	}
	s.digest, err = secret(c.Digest)
	if err != nil {
		return nil, "", errConfig
	}
	for _, o := range c.Observers {
		if !nameRE.MatchString(o.Name) || s.secrets[o.Name] != nil || o.SecretFile == "" {
			return nil, "", errConfig
		}
		for _, path := range []string{o.SecretFile, o.Previous} {
			if path == "" {
				continue
			}
			b, err := secret(path)
			if err != nil {
				return nil, "", errConfig
			}
			s.secrets[o.Name] = append(s.secrets[o.Name], b)
		}
	}
	names, epochs := map[string]bool{}, map[string]bool{}
	for _, h := range c.Hosts {
		if h == nil || !nameRE.MatchString(h.Name) || names[h.Name] || len(h.Routes) == 0 ||
			!validHash(h.Fingerprint) || s.hosts[h.Fingerprint] != nil ||
			!validHash(h.Epoch) || epochs[h.Epoch] {
			return nil, "", errConfig
		}
		names[h.Name], epochs[h.Epoch], s.hosts[h.Fingerprint] = true, true, h
		seen := map[route]bool{}
		for _, r := range h.Routes {
			if seen[r] || s.secrets[r.Observer] == nil || r.InstallationID <= 0 || r.RepositoryID <= 0 {
				return nil, "", errConfig
			}
			seen[r] = true
			s.destinations[r] = append(s.destinations[r], h.Name)
			s.limits[installation{r.Observer, r.InstallationID}] = &window{}
		}
	}
	return s, c.DSN, nil
}

func strict(raw []byte, out any) error {
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if !utf8.Valid(raw) || !json.Valid(raw) || !unambiguous(json.NewDecoder(bytes.NewReader(raw)), 0) {
		return errConfig
	}
	return d.Decode(out)
}

// encoding/json merges duplicate fields and accepts case variants. For
// configuration and ACKs both behaviors could silently broaden authority.
var fieldName = regexp.MustCompile(`^[a-z_]+$`)

func unambiguous(d *json.Decoder, depth int) bool {
	if depth > 8 {
		return false
	}
	t, err := d.Token()
	if err != nil || t == nil {
		return false
	}
	delim, ok := t.(json.Delim)
	if !ok {
		return true
	}
	seen := map[string]bool{}
	for d.More() {
		if delim == '{' {
			key, err := d.Token()
			name, ok := key.(string)
			if err != nil || !ok || !fieldName.MatchString(name) || seen[name] {
				return false
			}
			seen[name] = true
		}
		if !unambiguous(d, depth+1) {
			return false
		}
	}
	_, err = d.Token()
	return err == nil
}
