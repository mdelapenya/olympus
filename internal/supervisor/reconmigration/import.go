package reconmigration

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"strings"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

// Inventory is private, operator-verified input. Repository keys are immutable
// IDs verified against the configured names while capturing the legacy state.
type Inventory struct {
	Repositories map[string]assignment.RepoKey
	Reviews      []VerifiedReview
}

// Diagnostic carries only fixed reason codes and digests. The private legacy
// snapshot preserves the provenance required to map a digest back to a source.
type Diagnostic struct {
	Scope  string
	Reason string
}

type Counts struct {
	Files, Members, Repositories, Mentions, Receipts, Sessions, Jobs, Attempts int
	WriteMarkers, Approvals, Plans, Issues, ScanHints, RelayHints, RetryScopes int
	Fences, Bindings, Quarantines                                              int
	UncertainWrites                                                            int
}

type Report struct {
	SourceDigest   string
	ManifestDigest string
	Counts         Counts
	Diagnostics    []Diagnostic
}

type Prepared struct {
	metadata reconstore.Metadata
	source   assignment.Digest
	archive  []byte
	report   Report
}

func (p Prepared) Metadata() reconstore.Metadata { return p.metadata }
func (p Prepared) Report() Report {
	report := p.report
	report.Diagnostics = slices.Clone(report.Diagnostics)
	return report
}

// StagingStore is an isolated store initialized with Prepared.Metadata.
// S7 checks matching metadata, emptiness and exact byte-identical retries.
type StagingStore interface {
	Import(context.Context, []byte) error
	Export(context.Context) ([]byte, error)
}

// Stage imports atomically and reads back the complete staging archive. A lost
// commit reply can be recovered with the identical prepared input.
func (p Prepared) Stage(ctx context.Context, store StagingStore) error {
	if len(p.archive) == 0 || store == nil {
		return ErrStage
	}
	err := store.Import(ctx, bytes.Clone(p.archive))
	if err != nil && !errors.Is(err, reconstore.ErrUnknownCommit) {
		return errors.Join(ErrStage, err)
	}
	if verify := p.verify(ctx, store); verify != nil {
		return errors.Join(ErrStage, err, verify)
	}
	return nil
}

type exporter interface {
	Export(context.Context) ([]byte, error)
}

func (p Prepared) verify(ctx context.Context, store exporter) error {
	data, err := store.Export(ctx)
	if err != nil {
		return err
	}
	if len(p.archive) == 0 || !bytes.Equal(data, p.archive) {
		return ErrStage
	}
	return nil
}

type memberFiles struct {
	member                                   assignment.MemberKey
	files                                    map[string][]sourceFile
	journal                                  legacyJournal
	policy                                   legacyPolicy
	mentions                                 legacyMentionPolicy
	native                                   legacyNativePolicy
	repositories                             map[string][]legacyPeer
	sessions                                 map[string]legacySession
	policyReady, blocked, paused, holdMember bool
	policyDigest                             assignment.Digest
}

type conversion struct {
	state       reconstore.State
	report      Report
	sequence    uint64
	members     map[string]*memberFiles
	pins        map[string]assignment.RepoKey
	diagnostics map[Diagnostic]bool
}

// Prepare validates a frozen snapshot and builds the exact staging image
// without writing to disk or requiring provider, worker, or SQL access.
func Prepare(snapshot []byte, inventory Inventory) (Prepared, error) {
	c, source, err := project(snapshot, inventory)
	if err != nil {
		return Prepared{}, err
	}
	archive, err := reconstore.EncodeImport(c.state, c.sequence)
	if err != nil {
		return Prepared{}, err
	}
	return Prepared{c.state.Metadata, source, archive, c.report}, nil
}

func project(snapshot []byte, inventory Inventory) (conversion, assignment.Digest, error) {
	image, source, err := openSnapshot(snapshot)
	if err != nil {
		return conversion{}, assignment.Digest{}, err
	}
	reviews := slices.Clone(inventory.Reviews)
	for i := range reviews {
		reviews[i].ReviewedAt = reviews[i].ReviewedAt.UTC()
		if _, err := reviews[i].ReviewedAt.MarshalJSON(); err != nil {
			return conversion{}, assignment.Digest{}, ErrSnapshot
		}
	}
	slices.SortFunc(reviews, func(a, b VerifiedReview) int {
		x, y := digest(a), digest(b)
		return bytes.Compare(x[:], y[:])
	})
	reviews = slices.Compact(reviews)
	if !validPins(inventory.Repositories) {
		return conversion{}, assignment.Digest{}, ErrSnapshot
	}
	manifest := digest(struct {
		Source    assignment.Digest
		Schema    uint32
		Inventory Inventory
	}{source, image.Schema, Inventory{inventory.Repositories, reviews}})
	meta := reconstore.Metadata{Schema: image.Schema, Installation: image.Installation, Epoch: image.Epoch, Manifest: manifest}
	c := conversion{
		state: reconstore.State{
			Metadata: meta,
			State: assignment.State{
				Assignments: map[assignment.AssignmentKey]assignment.Assignment{},
				Fences:      map[assignment.FenceKey]assignment.Fence{},
			},
			Records: map[reconstore.RecordKey]reconstore.Row{},
		},
		report:  Report{SourceDigest: hex.EncodeToString(source[:]), ManifestDigest: hex.EncodeToString(manifest[:])},
		members: map[string]*memberFiles{}, pins: inventory.Repositories, diagnostics: map[Diagnostic]bool{},
	}
	for _, file := range image.Files {
		c.report.Counts.Files++
		if file.Member == "" {
			c.shared(file)
			continue
		}
		member := c.members[file.Member]
		if member == nil {
			member = &memberFiles{member: assignment.MemberKey{Installation: image.Installation, Member: file.Member},
				files: map[string][]sourceFile{}, sessions: map[string]legacySession{}}
			c.members[file.Member] = member
		}
		kind := sourceKind(file.Path)
		member.files[kind] = append(member.files[kind], file)
		c.audit(member.member, "source-"+kind, file.Path, file.Digest)
	}
	for _, name := range slices.Sorted(maps.Keys(c.members)) {
		c.member(c.members[name])
	}
	c.recoverReviews(reviews)
	for _, name := range slices.Sorted(maps.Keys(c.members)) {
		member := c.members[name]
		c.put(reconstore.Member{Member: member.member, Policy: member.policyDigest,
			Paused: member.paused || member.holdMember || member.blocked, Evidence: manifest})
	}
	for diagnostic, quarantine := range c.diagnostics {
		c.report.Diagnostics = append(c.report.Diagnostics, diagnostic)
		switch diagnostic.Reason {
		case "legacy-coverage-rescan-required", "channel-rescan-required", "relay-reconciliation-required":
		default:
			if quarantine {
				c.report.Counts.Quarantines++
			}
		}
	}
	slices.SortFunc(c.report.Diagnostics, func(a, b Diagnostic) int {
		if a.Scope != b.Scope {
			return strings.Compare(a.Scope, b.Scope)
		}
		return strings.Compare(a.Reason, b.Reason)
	})
	c.report.Counts.Fences = len(c.state.Fences)
	return c, source, nil
}

func validPins(pins map[string]assignment.RepoKey) bool {
	seen := map[assignment.RepoKey]bool{}
	for alias, repo := range pins {
		owner, name, ok := strings.Cut(alias, "/")
		if !ok || owner == "" || name == "" || strings.ContainsAny(owner+name, "/ \\:\t\r\n") ||
			alias != strings.ToLower(alias) || !repo.Valid() || repo.Host != "github.com" || seen[repo] {
			return false
		}
		seen[repo] = true
	}
	return true
}

func (c *conversion) put(record reconstore.Record) {
	c.state.Records[record.Key()] = reconstore.Row{Version: 1, Value: record}
}

func (c *conversion) audit(member assignment.MemberKey, action string, scope any, proof assignment.Digest) {
	audit := reconstore.Audit{Member: member, ID: digest([]any{action, scope}), Action: action, Evidence: proof}
	c.put(audit)
}

func digest(data any) assignment.Digest {
	raw, err := json.Marshal(data)
	if err != nil {
		panic("migration digest requires a JSON wire value")
	}
	return sha256.Sum256(raw)
}

func (c *conversion) diagnostic(scope any, reason string) {
	id := digest(scope)
	c.diagnostics[Diagnostic{hex.EncodeToString(id[:]), reason}] = true
}

func (c *conversion) scopedDiagnostic(scope any, reason string) {
	id := digest(scope)
	diagnostic := Diagnostic{hex.EncodeToString(id[:]), reason}
	if _, found := c.diagnostics[diagnostic]; !found {
		c.diagnostics[diagnostic] = false
	}
}

func (c *conversion) shared(file sourceFile) {
	switch sourceKind(file.Path) {
	case "channel":
		var channel legacyChannel
		if !decode(file, &channel) || channel.Version != 1 || channel.Pending == nil {
			c.diagnostic(file.Source, "invalid-channel-checkpoint")
			return
		}
		for _, pending := range channel.Pending {
			c.report.Counts.Mentions += len(pending)
		}
		c.report.Counts.ScanHints += len(channel.Replies) + 1
		c.diagnostic(file.Source, "channel-rescan-required")
	case "relay":
		var relay legacyRelay
		if !decode(file, &relay) || relay.Version != 1 || relay.Pending == nil || relay.High == nil {
			c.diagnostic(file.Source, "invalid-relay-checkpoint")
			return
		}
		c.report.Counts.RelayHints += len(relay.Pending)
		c.report.Counts.RetryScopes += len(relay.Usage)
		c.diagnostic(file.Source, "relay-reconciliation-required")
	default:
		if !json.Valid(file.Data) {
			c.diagnostic(file.Source, "invalid-shared-source")
		}
	}
}

func decode(file sourceFile, value any) bool {
	return file.Version == 1 && len(file.Data) > 0 && !bytes.Equal(bytes.TrimSpace(file.Data), []byte("null")) &&
		json.Unmarshal(file.Data, value) == nil
}
