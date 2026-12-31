package supervisor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"

	"github.com/mdelapenya/olympus/internal/supervisor/assignment"
	reconpolicy "github.com/mdelapenya/olympus/internal/supervisor/policy"
	"github.com/mdelapenya/olympus/internal/supervisor/reconstore"
)

func provisionalSlackRoute(reason string) bool {
	return reason == "slack-only" || reason == nativeThreadRoute
}

func recipientThread(rec reconstore.Recipient) assignment.ThreadKey {
	source := rec.Delivery.Source.Slack
	return assignment.ThreadKey{Member: rec.Member, Workspace: source.Workspace, Channel: source.Channel, Root: source.RootTS}
}

type slackWorkPin struct {
	sender, request  string
	target           slackWorkTarget
	role             assignment.Role
	phase            assignment.Phase
	scope            reconpolicy.PublicationScope
	head             string
	workdir, teamDir string
}

// A private work request pin can associate an otherwise ordinary message
// with work. This lookup reserves its route; admission verifies the role.
func readSlackWorkPin(dir string, p Policy) (slackWorkPin, error) {
	grant, err := selectedSessionConfig(dir, p)
	if err != nil {
		return slackWorkPin{}, err
	}
	if grant != nil {
		pin := slackWorkPin{
			sender: grant.Sender, request: grant.Request, target: slackWorkTarget{grant.Repo, "issues", grant.Issue},
			role: assignment.Role(grant.Role), phase: assignment.Phase(grant.Phase), scope: reconpolicy.Local,
			head: grant.Head, workdir: grant.Workdir, teamDir: grant.TeamDir,
		}
		if pin.implementationReviewer() {
			pin.target = slackWorkTarget{grant.Repo, "pull", grant.PR}
		}
		if grant.Scope == "team" {
			pin.scope = reconpolicy.Team
		}
		return pin, nil
	}
	var legacy implementationGrant
	err = readPrivate(filepath.Join(dir, "author-handoff.json"), &legacy)
	if os.IsNotExist(err) {
		return slackWorkPin{}, nil
	}
	if err != nil {
		return slackWorkPin{}, err
	}
	if legacy.Repo != p.Repo || legacy.Author != p.Handle || legacy.Issue <= 0 {
		return slackWorkPin{}, nil
	}
	return slackWorkPin{
		sender: legacy.Sender, request: legacy.Request, target: slackWorkTarget{legacy.Repo, "issues", legacy.Issue},
		role: assignment.Author, phase: assignment.Implementation, scope: reconpolicy.Local,
	}, nil
}

func (pin slackWorkPin) matches(actor, ts string) bool {
	return pin.targets(ts) && pin.sender == actor
}

func (pin slackWorkPin) targets(ts string) bool {
	return pin.target.number > 0 && pin.request != "" && pin.request == ts
}

func (pin slackWorkPin) implementationReviewer() bool {
	return pin.role == assignment.Reviewer && pin.phase == assignment.Implementation
}

func (pin slackWorkPin) agreesWith(target slackWorkTarget) bool {
	return strings.EqualFold(pin.target.repo, target.repo) && pin.target.number == target.number &&
		(target.kind == "" || pin.target.kind == target.kind)
}

// Recheck the local pin under the launch gate for the already verified input.
func checkGenericSource(dir string, p Policy, actor, ts string) error {
	pin, err := readSlackWorkPin(dir, p)
	if err != nil {
		return err
	}
	if pin.matches(actor, ts) {
		return assignment.ErrHeld
	}
	return nil
}

func (pin slackWorkPin) compatibleTeamReview(g SessionGrant) bool {
	return pin.implementationReviewer() && pin.scope == reconpolicy.Team && pin.agreesWith(slackWorkTarget{g.Repo, "pull", g.PR}) &&
		pin.head == g.Head && pin.workdir == g.Workdir && pin.teamDir == g.TeamDir
}

// Only a matching exact pin can block the selected Slack continuation. Read
// its exact actor before reservation when the current pin could conflict.
func preflightTeamReviewPin(ctx context.Context, dir string, p Policy, s service, g SessionGrant, origin reconpolicy.SlackSource, trigger assignment.EventRef) error {
	pin, err := readSlackWorkPin(dir, p)
	if err != nil || pin.compatibleTeamReview(g) {
		return err
	}
	if pin.matches(origin.Actor, origin.Key.MessageTS) {
		return assignment.ErrHeld
	}
	source := trigger.Recipient.Source.Slack
	if !source.Valid() || !pin.targets(source.MessageTS) {
		return nil
	}
	live, err := s.reviewSlackRead(ctx, trigger)
	if err != nil {
		return err
	}
	if live.Message == reconpolicy.Verified && pin.matches(live.Source.Actor, live.Source.Key.MessageTS) {
		return assignment.ErrHeld
	}
	// Release still classifies a changed or ineligible exact trigger.
	return nil
}

func checkTeamReviewPin(dir string, p Policy, g SessionGrant, sources ...reconpolicy.SlackSource) error {
	pin, err := readSlackWorkPin(dir, p)
	if err != nil {
		return err
	}
	for _, source := range sources {
		if pin.matches(source.Actor, source.Key.MessageTS) && !pin.compatibleTeamReview(g) {
			return assignment.ErrHeld
		}
	}
	return nil
}

// Generic classification is provisional. A complete read of the exact
// thread can reveal an earlier work request that history or Socket Mode
// has not captured yet. Captured requests must have a disposition first.
func checkGenericThread(ctx context.Context, s service, cfg mentionConfig, state reconstore.State, rec reconstore.Recipient, dir string) error {
	thread := recipientThread(rec)
	if threadBoundToIssue(state, thread) {
		return assignment.ErrHeld
	}
	messageTS := rec.Delivery.Source.Slack.MessageTS
	if messageTS == thread.Root {
		return nil
	}
	pin, err := readSlackWorkPin(dir, s.Policy)
	if err != nil {
		return err
	}
	rootSeen, blocked := false, false
	err = s.readMessages(ctx, newSnapshot(), thread.Root, &messageScan{oldest: "0", observe: func(input message) {
		rootSeen = rootSeen || input.Ts == thread.Root
		if input.Ts == messageTS || slackTime(input.Ts).After(slackTime(messageTS)) ||
			!slackTime(input.Ts).After(slackTime(cfg.Since)) || !addressed(input, s.Bot) || !cfg.allowed(s.Policy, input.User) ||
			len(input.Text) > 8000 || sensitive.MatchString(input.Text) {
			return
		}
		event := slackReviewEvent(rec.Member, slackSource(s.Policy, input))
		if earlier, ok := state.Records[assignmentRecipient(event).Key()].Value.(reconstore.Recipient); ok {
			blocked = blocked || earlier.State == assignment.EventQueued ||
				earlier.State == assignment.EventPending && (!provisionalSlackRoute(earlier.Reason) || pin.matches(input.User, input.Ts))
			return
		}
		target, reason := slackAssociation(s.Policy, input)
		blocked = blocked || target.number != 0 || reason != "" || pin.matches(input.User, input.Ts)
	}})
	if err != nil || !rootSeen {
		return errors.Join(unavailable, err)
	}
	if blocked {
		return assignment.ErrHeld
	}
	return nil
}

func reclassifyGenericThread(state reconstore.State, rec reconstore.Recipient, pin slackWorkPin) bool {
	if !pin.targets(rec.Delivery.Source.Slack.MessageTS) && !threadBoundToIssue(state, recipientThread(rec)) {
		return false
	}
	ref := assignment.EventRef{Recipient: assignment.RecipientKey{Member: rec.Member, Source: rec.Delivery.Source}, Revision: rec.Delivery.Revision}
	for _, row := range state.Records {
		if effect, ok := row.Value.(reconstore.ThreadEffect); ok && effect.Effect.Authority == ref && unresolvedThreadEffect(effect) {
			return false
		}
	}
	return true
}
