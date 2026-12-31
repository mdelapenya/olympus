// Package reconmigration prepares supervisor state offline and provides an
// inspection-only view of the selected reconciliation store.
package reconmigration

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path"
	"slices"
	"strings"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

const format = 1

var ErrSnapshot = errors.New("invalid or unverified reconciliation migration snapshot")
var ErrStage = errors.New("reconciliation staging could not be verified")

// Source identifies an explicitly inventoried file below the drained root.
// Member is the enrolled handle. Shared transport files use an empty member.
type Source struct {
	Path   string
	Member string
}

type sourceFile struct {
	Source
	Mode    uint32
	Size    int64
	Version int
	Digest  assignment.Digest
	Data    []byte
}

type sourceImage struct {
	Schema       uint32
	Installation string
	Epoch        uint64
	Files        []sourceFile
}

type envelope struct {
	Format uint32
	Digest assignment.Digest
	Data   json.RawMessage
}

// Capture copies a fixed source inventory into a checksummed private snapshot.
// The caller holds the root maintenance lock and drains legacy writers and
// runners for the capture. Store the returned bytes with mode 0600.
func Capture(root *os.Root, installation string, epoch uint64, sources []Source) ([]byte, error) {
	if root == nil || !validInstallation(installation) || epoch == 0 || len(sources) == 0 {
		return nil, ErrSnapshot
	}
	dir, err := root.Stat(".")
	if err != nil || !dir.IsDir() || dir.Mode().Perm()&0077 != 0 {
		return nil, ErrSnapshot
	}
	image := sourceImage{Schema: reconstore.SchemaVersion, Installation: installation, Epoch: epoch}
	seen := map[string]bool{}
	for _, source := range sources {
		if !validSource(source) || seen[source.Path] {
			return nil, ErrSnapshot
		}
		seen[source.Path] = true
		file, err := readSource(root, source)
		if err != nil {
			return nil, err
		}
		image.Files = append(image.Files, file)
	}
	slices.SortFunc(image.Files, func(a, b sourceFile) int { return strings.Compare(a.Path, b.Path) })
	return seal(image)
}

func readSource(root *os.Root, source Source) (sourceFile, error) {
	for parent := path.Dir(source.Path); parent != "."; parent = path.Dir(parent) {
		info, err := root.Lstat(parent)
		if err != nil || !info.IsDir() || info.Mode().Perm()&0077 != 0 {
			return sourceFile{}, ErrSnapshot
		}
	}
	info, err := root.Lstat(source.Path)
	if err != nil || !info.Mode().IsRegular() || !privateMode(uint32(info.Mode().Perm())) {
		return sourceFile{}, ErrSnapshot
	}
	const limit = 64 << 20
	if info.Size() > limit {
		return sourceFile{}, ErrSnapshot
	}
	f, err := root.Open(source.Path)
	if err != nil {
		return sourceFile{}, ErrSnapshot
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	actual, statErr := f.Stat()
	if err != nil || statErr != nil || !os.SameFile(info, actual) || actual.Mode() != info.Mode() ||
		actual.ModTime() != info.ModTime() || actual.Size() != info.Size() || int64(len(data)) != info.Size() {
		return sourceFile{}, ErrSnapshot
	}
	return sourceFile{source, uint32(info.Mode().Perm()), info.Size(), sourceVersion(source, data), sha256.Sum256(data), data}, nil
}

func validInstallation(id string) bool { return id != "" && len(id) <= 255 }

func privateMode(mode uint32) bool { return mode&^0700 == 0 && mode&0400 != 0 }

func validSource(source Source) bool {
	kind := sourceKind(source.Path)
	return kind != "" && fs.ValidPath(source.Path) && !strings.ContainsAny(source.Path, "\\\x00") &&
		(source.Member != "") == (kind != "channel" && kind != "relay" && kind != "roster" && kind != "relay-policy")
}

func seal(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, ErrSnapshot
	}
	return json.Marshal(envelope{format, sha256.Sum256(raw), raw})
}

func openEnvelope(data []byte, target any) (assignment.Digest, error) {
	var image envelope
	if json.Unmarshal(data, &image) != nil || image.Format != format ||
		sha256.Sum256(image.Data) != image.Digest || json.Unmarshal(image.Data, target) != nil {
		return assignment.Digest{}, ErrSnapshot
	}
	canonical, err := seal(target)
	if err != nil || !bytes.Equal(canonical, data) {
		return assignment.Digest{}, ErrSnapshot
	}
	return image.Digest, nil
}

func openSnapshot(data []byte) (sourceImage, assignment.Digest, error) {
	var image sourceImage
	digest, err := openEnvelope(data, &image)
	if err != nil || image.Schema != reconstore.SchemaVersion || !validInstallation(image.Installation) ||
		image.Epoch == 0 || len(image.Files) == 0 {
		return sourceImage{}, assignment.Digest{}, ErrSnapshot
	}
	for i, file := range image.Files {
		if !validSource(file.Source) || !privateMode(file.Mode) || int64(len(file.Data)) != file.Size ||
			sha256.Sum256(file.Data) != file.Digest || file.Version != sourceVersion(file.Source, file.Data) ||
			i > 0 && image.Files[i-1].Path >= file.Path {
			return sourceImage{}, assignment.Digest{}, ErrSnapshot
		}
	}
	return image, digest, nil
}
