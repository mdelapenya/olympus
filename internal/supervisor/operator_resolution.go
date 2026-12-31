package supervisor

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
	"golang.org/x/sys/unix"
)

const launchResolutionFile = "reconciliation-resolve-launch.json"

var errLaunchRequest = errors.New("invalid private launch resolution request")
var errLaunchEvidence = errors.New("exact trusted launch evidence unavailable or mismatched")

type launchResolutionRequest struct {
	ID, Launch, Binding, Evidence string
	Epoch                         uint64
	Assignment                    assignment.AssignmentKey
	Thread                        *assignment.ThreadKey `json:",omitempty"`
	Generation                    assignment.Generation
	Version, FenceVersion         assignment.Version
	Boot, Reason                  string
	Action                        assignment.LaunchRecoveryAction
}

func parseLaunchResolutionDigest(raw string) assignment.Digest {
	var digest assignment.Digest
	if len(raw) != hex.EncodedLen(len(digest)) || strings.ToLower(raw) != raw {
		return digest
	}
	if _, err := hex.Decode(digest[:], []byte(raw)); err != nil {
		return assignment.Digest{}
	}
	return digest
}

func (q launchResolutionRequest) valid() bool {
	switch q.Action {
	case assignment.RecordLaunchStarted, assignment.RecordLaunchFinished, assignment.ConfirmLaunchNotStarted, assignment.RetireLaunchUncertain:
	default:
		return false
	}
	zero := assignment.Digest{}
	if parseLaunchResolutionDigest(q.ID) == zero || parseLaunchResolutionDigest(q.Launch) == zero ||
		parseLaunchResolutionDigest(q.Binding) == zero || parseLaunchResolutionDigest(q.Evidence) == zero ||
		q.Epoch == 0 || q.Version == 0 || q.Boot == "" || len(q.Reason) > 64 || !name.MatchString(q.Reason) ||
		!name.MatchString(q.member().Member) {
		return false
	}
	if q.Thread != nil {
		_, err := assignment.ParseSlackStamp(q.Thread.Root)
		return q.Assignment == (assignment.AssignmentKey{}) && q.Generation == 0 && q.FenceVersion == 0 &&
			q.Thread.Member.Valid() && q.Thread.Workspace != "" && q.Thread.Channel != "" && err == nil
	}
	return q.Generation != 0 && q.Assignment.Valid()
}

func (q launchResolutionRequest) member() assignment.MemberKey {
	if q.Thread != nil {
		return q.Thread.Member
	}
	return q.Assignment.Member
}

func readLaunchResolution(root string) (launchResolutionRequest, assignment.Digest, error) {
	var q launchResolutionRequest
	var zero assignment.Digest
	const limit = 8192
	f, err := os.OpenFile(filepath.Join(root, launchResolutionFile), os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return q, zero, errLaunchRequest
	}
	defer f.Close()
	var stat unix.Stat_t
	if unix.Fstat(int(f.Fd()), &stat) != nil || stat.Mode&unix.S_IFMT != unix.S_IFREG ||
		stat.Mode&07777 != 0600 || stat.Uid != uint32(os.Geteuid()) {
		return q, zero, errLaunchRequest
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return q, zero, errLaunchRequest
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if dec.Decode(&q) != nil || dec.Decode(new(any)) != io.EOF || !q.valid() {
		return q, zero, errLaunchRequest
	}
	return q, sha256.Sum256(data), nil
}

// runtimeCommand holds the canonical root's exclusive lock on entry.
func resolveRuntimeLaunch(ctx context.Context, root string, selected runtimeSelector, out io.Writer) error {
	if !privateLaunchDirectory(root) {
		return errLaunchRequest
	}
	q, body, err := readLaunchResolution(root)
	if err != nil {
		return err
	}
	if q.Epoch != selected.Metadata.Epoch || q.member().Installation != selected.Metadata.Installation {
		return assignment.ErrStale
	}
	groups, err := loadGroups(root)
	if err != nil {
		return err
	}
	dir := filepath.Join(root, q.member().Member)
	if !privateLaunchDirectory(dir) || !launchDrainMarker(dir) {
		return errors.New("launch resolution requires the selected member to be drained")
	}
	compatibility, err := cutoverLock(dir, true)
	if err != nil {
		return err
	}
	defer compatibility.Close()
	var cfg runtimeConfig
	if readPrivate(filepath.Join(root, "reconciliation-config.json"), &cfg) != nil {
		return invalid
	}
	store, err := openRuntimeStore(ctx, root, runtimeSQLFile(selected), selected.Metadata)
	if err != nil {
		return err
	}
	defer store.Close()
	rt, err := newSelectedRuntime(root, selected, cfg, groups, store)
	if err != nil {
		return err
	}
	pin := cfg.Members[q.member().Member]
	if rt.owner.memberDirectory(q.member()) != dir || pin.Sandbox == "" {
		return assignment.ErrStale
	}
	if q.Thread != nil {
		err = rt.owner.resolveThreadLaunch(ctx, dir, pin, q, body)
	} else {
		err = rt.owner.resolveLaunch(ctx, dir, pin.Sandbox, q, body, unsupportedGuestReceipt)
	}
	if err != nil {
		return err
	}
	return json.NewEncoder(out).Encode(struct {
		Request string
		Action  assignment.LaunchRecoveryAction
	}{q.ID, q.Action})
}

func launchOperatorUID() uint32 { return uint32(os.Geteuid()) }

func privateLaunchDirectory(path string) bool {
	var stat unix.Stat_t
	return unix.Lstat(path, &stat) == nil && stat.Mode&unix.S_IFMT == unix.S_IFDIR && stat.Mode&0077 == 0 && stat.Uid == uint32(os.Geteuid())
}

func launchDrainMarker(dir string) bool {
	var stat unix.Stat_t
	return unix.Lstat(filepath.Join(dir, "drain"), &stat) == nil && stat.Mode&unix.S_IFMT == unix.S_IFREG &&
		stat.Mode&07777 == 0600 && stat.Uid == uint32(os.Geteuid())
}

func (r *reconciliationOwner) resolveLaunch(ctx context.Context, dir, sandbox string, q launchResolutionRequest, body assignment.Digest, read guestReceiptRead) error {
	if !q.valid() || q.Thread != nil || dir == "" || body == (assignment.Digest{}) || q.Epoch != r.epoch ||
		r.memberDirectory == nil || r.memberDirectory(q.Assignment.Member) != dir {
		return assignment.ErrStale
	}
	lock, err := sessionLock(dir)
	if err != nil {
		return err
	}
	defer lock.Close()
	ctx, cancel := context.WithTimeout(ctx, 3*launchWindow)
	defer cancel()
	id := assignment.LaunchID(parseLaunchResolutionDigest(q.Launch))
	audit := reconstore.Audit{Member: q.Assignment.Member, ID: parseLaunchResolutionDigest(q.ID), Action: string(q.Action),
		Assignment: q.Assignment, Generation: q.Generation, Launch: id, Evidence: parseLaunchResolutionDigest(q.Evidence),
		LaunchResolution: reconstore.OperatorLaunchAudit{Epoch: q.Epoch, UID: launchOperatorUID(), Version: q.Version,
			FenceVersion: q.FenceVersion, Request: body, Binding: parseLaunchResolutionDigest(q.Binding)}}
	change := reconstore.ChangeID(reconciliationDigest("operator-launch-resolution", fmt.Sprint(q.Epoch), q.ID))
	scope := executionScope(q.Assignment)
	scope.Records = append(scope.Records, audit.Key())
	state, versions, err := r.writer.Snapshot(ctx, scope)
	if err != nil {
		return err
	}
	if versions.Epoch != q.Epoch {
		return assignment.ErrStale
	}
	if done, err := r.launchResolutionReceipt(ctx, change, audit); done || err != nil {
		return err
	}
	prior, err := q.exactAttempt(state, sandbox, id, audit.LaunchResolution.Binding)
	if err != nil {
		return err
	}
	receipt, err := operatorLaunchEvidence(ctx, q.Action, prior, audit.Evidence, read)
	if err != nil {
		return err
	}

	// A remote read may block. Serialize only the second snapshot, exact
	// comparison, reducer and write with other local authorization changes.
	gate, err := authorizationGate(ctx, dir)
	if err != nil {
		return err
	}
	defer gate.Close()
	writeCtx, finish := context.WithTimeout(ctx, launchWindow)
	defer finish()
	state, versions, err = r.writer.Snapshot(writeCtx, scope)
	if err != nil {
		return err
	}
	attempt, err := q.exactAttempt(state, sandbox, id, audit.LaunchResolution.Binding)
	if err != nil || versions.Epoch != q.Epoch || attempt.State != prior.State || attempt.Native != prior.Native {
		return assignment.ErrStale
	}
	input := assignment.RecoverLaunch{Assignment: q.Assignment, ID: id, Generation: q.Generation, Version: q.Version,
		Action: q.Action, Proof: audit.Evidence, Audit: audit.ID, Native: receipt.native, Result: receipt.turn}
	delta, err := assignment.Reduce(state.State, input)
	if err != nil {
		return err
	}
	records, err := r.projectRecipients(writeCtx, state, &versions, delta)
	if err != nil {
		return err
	}
	old, next := state.Assignments[q.Assignment], delta.Assignments[q.Assignment]
	completion, err := r.completionRecords(writeCtx, state, &versions, old, next)
	if err != nil {
		return err
	}
	records = append(records, completion...)
	versions.Records[audit.Key()] = 0
	records = append(records, reconstore.Row{Value: audit, Version: 1})
	_, err = r.writer.Apply(writeCtx, change, reconstore.Expect{VersionSet: versions}, reconstore.Delta{Delta: delta, Records: records})
	if !errors.Is(err, reconstore.ErrUnknownCommit) {
		return err
	}
	readBack, stop := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
	defer stop()
	done, check := r.launchResolutionReceipt(readBack, change, audit)
	if done && check == nil {
		return nil
	}
	return errors.Join(err, check)
}

func (q launchResolutionRequest) exactAttempt(state reconstore.State, sandbox string, id assignment.LaunchID, binding assignment.Digest) (assignment.Attempt, error) {
	row := state.Assignments[q.Assignment]
	attempt, exists := row.Attempts[id]
	a := attempt.Reservation
	if !exists || a.LaunchID() != id || a.Assignment != q.Assignment || a.Generation != q.Generation ||
		a.Boot != q.Boot || a.Sandbox != sandbox || executionBinding(a) != binding ||
		row.Version != q.Version || state.Fences[q.Assignment.Fence()].Version != q.FenceVersion {
		return assignment.Attempt{}, assignment.ErrStale
	}
	return attempt, nil
}

func (r *reconciliationOwner) launchResolutionReceipt(ctx context.Context, change reconstore.ChangeID, audit reconstore.Audit) (bool, error) {
	receipt, found, err := r.writer.Receipt(ctx, change)
	if err != nil || !found {
		return false, err
	}
	state, _, err := r.writer.Snapshot(ctx, reconstore.Scope{Records: []reconstore.RecordKey{audit.Key()}})
	if err != nil {
		return false, err
	}
	row := state.Records[audit.Key()]
	if receipt.ID != change || receipt.Epoch != audit.LaunchResolution.Epoch || row.Value != audit || row.Version != 1 {
		return false, reconstore.ErrConflict
	}
	return true, nil
}
