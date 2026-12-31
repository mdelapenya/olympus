package supervisor

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"time"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

const nativeThreadRoute = "native-thread"

func unresolvedThreadEffect(effect reconstore.ThreadEffect) bool {
	return effect.Effect.State == assignment.EffectDispatched || effect.Effect.State == assignment.EffectAmbiguous
}

func (rt *selectedRuntime) executeNativeThread(ctx context.Context, f *subscription, rec reconstore.Recipient, ref assignment.EventRef, thread assignment.ThreadKey) (bool, error) {
	return rt.executeNativeThreadTurn(ctx, f, &rec, ref, thread, reconstore.ThreadEffect{})
}

func (rt *selectedRuntime) executeNativeThreadTurn(ctx context.Context, f *subscription, rec *reconstore.Recipient, ref assignment.EventRef, thread assignment.ThreadKey, wake reconstore.ThreadEffect) (bool, error) {
	p, cfg, err := rt.currentSlackRole(f, thread.Member)
	if err != nil {
		return false, err
	}
	native, err := reviewConfig(f.dir, p)
	if err != nil || native == nil || native.EventsSince == "" {
		return false, errors.Join(errSlackRoleProof, err)
	}
	g := native.eventGrant(p, thread.Root)
	lock, err := sessionLock(f.dir)
	if err != nil {
		return false, err
	}
	defer lock.Close()
	if g.paused(f.dir) {
		return false, assignment.ErrHeld
	}
	k := assignment.EffectKey{Thread: thread, Action: reconstore.NativeThreadAction, Events: []assignment.EventRef{ref},
		Destination: assignment.Destination{Member: thread.Member, Provider: "slack", Target: thread.Root}}
	effect := reconstore.ThreadEffect{Effect: assignment.Effect{State: assignment.EffectPending, Authority: ref,
		EffectIntent: assignment.EffectIntent{Key: k, Payload: reconciliationDigest("native-thread-input", fmt.Sprintf("%x", ref.ID()))}}}
	if rec == nil {
		effect = wake
	}
	scope := reconstore.Scope{Members: []assignment.MemberKey{thread.Member}, Records: []reconstore.RecordKey{effect.Key()}}
	if rec != nil {
		scope.Records = append(scope.Records, rec.Key())
	}
	state, versions, err := rt.owner.writer.Snapshot(ctx, scope)
	if err != nil {
		return false, err
	}
	control, _ := state.Records[(reconstore.Member{Member: thread.Member}).Key()].Value.(reconstore.Member)
	if rec != nil && state.Records[rec.Key()].Value != *rec || control.Paused ||
		!memberFreeOfAssignmentAttempts(state, thread.Member, assignment.LaunchID{}) || threadBoundToIssue(state, thread) {
		return false, assignment.ErrHeld
	}
	for _, row := range state.Records {
		if prior, ok := row.Value.(reconstore.ThreadEffect); ok && prior.Effect.Key.Thread.Member == thread.Member && unresolvedThreadEffect(prior) {
			return false, assignment.ErrHeld
		}
	}
	s := rt.client(f.dir, p)
	latest := newestNativeThreads(state, thread.Member)[thread]
	if rec != nil {
		if err := checkGenericThread(ctx, s, cfg, state, *rec, f.dir); err != nil {
			return false, err
		}
	} else if !nativeThreadWakeMatches(state, latest, wake) {
		return false, nil
	}
	if _, _, err := rt.readNativeThreadSource(ctx, s, cfg, native, ref); err != nil {
		if errors.Is(err, changed) && rec != nil {
			return false, rt.owner.slackDisposition(ctx, *rec, assignment.EventRejected, "slack-evidence-changed")
		}
		return false, err
	}
	boot, err := g.boot(ctx, p)
	if err != nil {
		return false, err
	}
	lineage := reconciliationDigest("native-thread-workspace", g.id(p), fmt.Sprint(rt.config.Members[p.Handle].Epoch))
	attempt := reconstore.NativeThreadAttempt{Sandbox: p.SandboxID, Boot: boot, Runtime: p.Runtime, Lineage: lineage}
	if latest.Native == nil {
		attempt.Order = 1
	} else {
		if latest.Native.Order == ^uint64(0) {
			return false, assignment.ErrHeld
		}
		attempt.Order, attempt.Previous = latest.Native.Order+1, latest.Effect.Key.ID()
	}
	if rec == nil {
		attempt.Trigger, attempt.Observation = wake.Native.Trigger, wake.Native.Observation
	}
	if prior, ok := state.Records[effect.Key()].Value.(reconstore.ThreadEffect); ok {
		if prior.Effect.State != assignment.EffectPending || prior.Native == nil {
			return false, assignment.ErrHeld
		}
		attempt.Nonce, effect = prior.Native.Nonce, prior
		if prior.Native.Order == 0 && rec != nil {
			// A pending pre-upgrade intent keeps its original immutable binding.
			attempt.Order, attempt.Previous = 0, assignment.EffectID{}
		}
		expected := *prior.Native
		if attempt.Order > expected.Order {
			// An unstarted turn can keep its intent and nonce after a newer
			// confirmed turn. A forge turn must match the preserved wait above.
			expected.Order, expected.Previous = attempt.Order, attempt.Previous
		}
		if expected != attempt {
			return false, assignment.ErrStale
		}
	} else {
		if rec == nil {
			return false, assignment.ErrStale
		}
		if _, err := rand.Read(attempt.Nonce[:]); err != nil {
			return false, err
		}
		effect.Native = &attempt
		if err := rt.writeSlackRole(ctx, versions, effect, nil); err != nil {
			return false, err
		}
		state, versions, err = rt.owner.writer.Snapshot(ctx, scope)
		if err != nil || state.Records[rec.Key()].Value != *rec {
			return false, errors.Join(assignment.ErrHeld, err)
		}
	}
	readAt := time.Now()
	// Recheck the exact event after workspace preparation. The release
	// expires before local start and remote calls stay outside the gate.
	live, member, err := rt.readNativeThreadSource(ctx, s, cfg, native, ref)
	if err != nil {
		if errors.Is(err, changed) && rec != nil {
			effect.Effect.State = assignment.EffectCancelled
			effect.Effect.Proof = reconciliationDigest("native-thread-source-changed", fmt.Sprintf("%x", attempt.Nonce))
			rec.State, rec.Reason, rec.Proof = assignment.EventRejected, "slack-evidence-changed", effect.Effect.Proof
			return false, rt.writeSlackRole(ctx, versions, effect, rec)
		}
		return false, err
	}
	var forgeRead reconstore.ReadToken
	if rec == nil {
		check, cancel := context.WithTimeout(ctx, launchWindow)
		fresh, token, err := rt.readNativeThreadTarget(check, p, attempt.Trigger.Subject, attempt.Trigger.Reader)
		cancel()
		forgeRead = token
		if err == nil || errors.Is(err, errNativeThreadTargetIneligible) {
			if prior := attempt.Observation; prior != (reconstore.ReadToken{}) &&
				(prior.Scope != token.Scope || prior.Epoch != token.Epoch || prior.Sequence >= token.Sequence) {
				return false, assignment.ErrStale
			}
		}
		if errors.Is(err, errNativeThreadTargetIneligible) {
			return false, rt.withdrawNativeThreadWake(ctx, state, latest, effect, forgeRead)
		}
		if err != nil || fresh != attempt.Trigger ||
			!nativeThreadWakeMatches(state, latest, wake) {
			return false, err
		}
	}
	req := reconpolicy.Request{Assignment: reconpolicy.Assignment{
		Member: reconpolicy.MemberKey{Installation: thread.Member.Installation, Member: thread.Member.Member}, Action: reconpolicy.NativeHandoff},
		Stage: reconpolicy.Release, Mode: reconpolicy.Native, Trigger: reconpolicy.DirectEvent, Source: live.Source, Now: time.Now()}
	facts := reconpolicy.Evidence{Slack: live, ReadAt: readAt,
		Native: reconpolicy.NativeRead{State: reconpolicy.Verified,
			Binding: reconpolicy.NativeBinding{Guest: p.Guest, Sandbox: p.SandboxID, Runtime: p.Runtime}},
		TeamRelease: reconpolicy.TeamReleaseRead{Kind: reconpolicy.TeamThread, State: reconpolicy.Verified}}
	auth, decision := reconpolicy.Validate(member, reconpolicy.RepoGrant{}, req, facts)
	if decision.Outcome != reconpolicy.Allowed || auth.TeamRelease() != reconpolicy.TeamThread {
		return false, fmt.Errorf("%w: %s", assignment.ErrHeld, decision.Reason)
	}
	resume := nativeThreadResume(state, thread, attempt)
	if rec == nil && (resume == "" || resume != latest.Native.Session) {
		return false, assignment.ErrStale
	}
	args := g.args(p, resume)
	if rec == nil {
		target := attempt.Trigger.Subject
		args[len(args)-1] += fmt.Sprintf(" Read the updated GitHub discussion for %s #%d in %s, in the context of Slack channel %s thread %s.",
			target.Kind, target.Number, p.Repo, thread.Channel, thread.Root)
	} else {
		args[len(args)-1] += fmt.Sprintf(" Read the exact Slack request %s in channel %s thread %s.", live.Source.Key.MessageTS, thread.Channel, thread.Root)
	}
	args[len(args)-1] += (sessionTicket{EventActor: live.Source.Actor}).markerInstructions()
	cmd := exec.Command("sbx", args...)
	cmd.Env = []string{"PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	cmd.ExtraFiles = []*os.File{lock}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return false, err
	}
	defer stdout.Close()
	start, cancel := context.WithDeadline(ctx, auth.ExpiresAt())
	defer cancel()
	gate, err := authorizationGate(start, f.dir)
	if err != nil {
		return false, err
	}
	defer gate.Close()
	current, currentConfig, err := rt.currentSlackRole(f, thread.Member)
	if err != nil || current != p || currentConfig.Since != cfg.Since || !slices.Equal(currentConfig.Senders, cfg.Senders) || g.paused(f.dir) {
		return false, errors.Join(assignment.ErrHeld, err)
	}
	enrollment, err := reviewConfig(f.dir, current)
	if err != nil || enrollment == nil || enrollment.eventGrant(current, thread.Root) != g ||
		enrollment.EventsSince != native.EventsSince || enrollment.Since != native.Since ||
		enrollment.RecoverEvent != native.RecoverEvent || enrollment.Operator != native.Operator {
		return false, errors.Join(assignment.ErrStale, err)
	}
	if err := checkGenericSource(f.dir, current, live.Source.Actor, live.Source.Key.MessageTS); err != nil {
		return false, err
	}
	effect.Native = &attempt
	effect.Effect.State = assignment.EffectDispatched
	effect.Effect.Proof = reconciliationDigest("native-thread-dispatch", fmt.Sprintf("%x", effect.Key().ID), fmt.Sprintf("%x", attempt.Nonce))
	if rec == nil {
		err = rt.writeNativeThreadRead(start, versions, effect, forgeRead)
	} else {
		err = rt.writeSlackRole(start, versions, effect, nil)
	}
	if err != nil {
		return true, err
	}
	if start.Err() != nil || !time.Now().Before(auth.ExpiresAt()) {
		err := rt.retryExpiredNativeThread(ctx, effect)
		return !errors.Is(err, errSelectedNoStart), err
	}
	if err := cmd.Start(); err != nil {
		err = errors.Join(err, rt.rejectUnstartedThread(ctx, effect, rec))
		return !errors.Is(err, errSelectedNoStart), err
	}
	_ = gate.Close()
	st := SessionStatus{Session: resume, Updated: time.Now()}
	var summary, nativeID string
	result, streamErr := sessionEvents(stdout, p.Runtime, &st, func() error { return nil }, &summary, func(id string) error {
		nativeID = id
		return nil
	})
	if streamErr != nil {
		_, _ = io.Copy(io.Discard, stdout)
	}
	waitErr := cmd.Wait()
	if streamErr != nil || waitErr != nil || nativeID == "" {
		// The dispatched attempt remains held for exact independent recovery.
		return true, errors.Join(interrupted, streamErr, waitErr)
	}
	return true, rt.finishNativeThread(ctx, p, state, effect, rec, latest, st, nativeID, result, resume)
}

func (rt *selectedRuntime) readNativeThreadSource(ctx context.Context, s service, cfg mentionConfig, native *reviewEnrollment, ref assignment.EventRef) (reconpolicy.SlackRead, reconpolicy.MemberPolicy, error) {
	var member reconpolicy.MemberPolicy
	live, err := s.reviewSlackRead(ctx, ref)
	if err != nil {
		return live, member, err
	}
	if live.Message != reconpolicy.Verified || live.Membership != reconpolicy.Verified || live.Addressed != reconpolicy.Verified {
		return live, member, changed
	}
	source := ref.Recipient.Source.Slack
	input, found, err := exactSlackInput(ctx, s, source.RootTS, source.MessageTS)
	if err != nil {
		return live, member, err
	}
	target, reason := slackAssociation(s.Policy, input)
	if !found || !addressed(input, s.Bot) || slackReviewEvent(ref.Recipient.Member, slackSource(s.Policy, input)) != ref ||
		target.number != 0 || reason != "" || len(input.Text) > 8000 || sensitive.MatchString(input.Text) {
		return live, member, changed
	}
	// A conversation-only extra sender cannot select the native envelope.
	if !cfg.allowed(s.Policy, input.User) || !native.accepts(s.Policy, input.User, input.Ts) {
		return live, member, errSlackRoleProof
	}
	var recovery reconpolicy.SlackSource
	if !slackTime(input.Ts).After(slackTime(native.EventsSince)) {
		var journal Journal
		if err := readPrivate(filepath.Join(native.dir, "journal.json"), &journal); err != nil {
			return live, member, errors.Join(errSlackRoleProof, err)
		}
		previous := journal.Mentions[input.Ts]
		if journal.Policy.Workspace != s.Workspace || journal.Policy.Channel != s.Channel || journal.Policy.Bot != s.Bot ||
			journal.Policy.Handle != s.Handle || previous == nil || !native.recoverEvent(s.Policy, previous) ||
			previous.Execution != key("mention", s.Workspace, s.Channel, s.Bot, input.Ts) ||
			previous.SourceRevision == "" || !previous.matchesSlack(s.Policy, input) ||
			journal.Writes[key(previous.Execution, "reply")] != "sent" || journal.ThreadSessions[source.RootTS].Event == input.Ts {
			return live, member, errSlackRoleProof
		}
		recovery = live.Source
	}
	return live, rt.roleMemberPolicy(s.Policy, cfg, native, recovery), nil
}

func threadBoundToIssue(state reconstore.State, thread assignment.ThreadKey) bool {
	for k, row := range state.Assignments {
		if k.Member != thread.Member {
			continue
		}
		matches := func(ref assignment.EventRef) bool {
			source := ref.Recipient.Source.Slack
			return source.Workspace == thread.Workspace && source.Channel == thread.Channel && source.RootTS == thread.Root
		}
		if matches(row.Authority) || matches(row.SlackAuthority) {
			return true
		}
		for ref := range row.Events {
			if matches(ref) {
				return true
			}
		}
	}
	return false
}

func nativeThreadResume(state reconstore.State, thread assignment.ThreadKey, bind reconstore.NativeThreadAttempt) string {
	latest := newestNativeThreads(state, thread.Member)[thread].Native
	if latest != nil && reconstore.SameNativeResumeBinding(latest, &bind) && latest.Waiting && sessionUUID.MatchString(latest.Session) {
		return latest.Session
	}
	return ""
}
