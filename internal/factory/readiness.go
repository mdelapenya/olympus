package factory

import (
	"context"
	"errors"
	"fmt"
	"io"
)

// prepare only operates on an enrolled sandbox. It never adopts a target,
// changes the inventory or grants new permissions. Verification uses the
// same checks without installing software or starting processes.
func (s Service) prepare(ctx context.Context, directory, name string, apply bool, out io.Writer, expected *EnrollmentRecord) error {
	root, err := s.openTeamRoot(ctx, directory)
	if err != nil {
		return err
	}
	defer root.Close()
	work := func() error {
		snapshot, err := captureVerification(root)
		if err != nil {
			return err
		}

		record := adoptionRecord(metadataObject(snapshot.inventory[name]))
		sandbox, id := record.Sandbox, record.SandboxID
		role, runtime := record.Role, record.Runtime
		if expected != nil && *expected != record {
			return errors.New("Enrollment changed before sandbox preparation.")
		}
		if err = s.verifyCapturedRecord(ctx, root, name, snapshot); err != nil {
			return err
		}
		settings, err := parseVerifySettings(snapshot.settings)
		if err != nil {
			return err
		}
		if !enrollmentRole.MatchString(role) || (runtime != "codex" && runtime != "claude") {
			return errors.New("Configure a valid role and runtime before preparing this sandbox.")
		}
		// A download can take minutes. Recheck immediately before each guest
		// command, including uploads and commands carrying scoped placeholders.
		pin := func() error {
			if _, err := s.adoptionTarget(ctx, sandbox, id); err != nil {
				return err
			}
			return snapshot.unchanged(root)
		}
		guest := s
		next := s.Runner
		if next == nil {
			next = commandRunner{}
		}
		var drift error
		guest.Runner = RunnerFunc(func(c context.Context, program string, args []string, opts ExecOptions) ([]byte, error) {
			if drift == nil {
				drift = pin()
			}
			if drift != nil {
				return nil, drift
			}
			return next.Run(c, program, args, opts)
		})
		steps := []struct {
			label string
			run   func() error
		}{
			{"startup identity", func() error { return guest.readinessIdentity(ctx, sandbox, name, role, runtime, apply) }},
			{"role tools", func() error { return guest.readinessRole(ctx, sandbox, name, role, runtime, apply) }},
			{"Slack and GitHub watchers", func() error {
				return guest.readinessAutomation(ctx, sandbox, name, record.GitHubApp, record.Repository, settings.SlackChannelID, apply)
			}},
		}
		for _, step := range steps {
			err := step.run()
			if drift != nil {
				return drift
			}
			if err != nil {
				return fmt.Errorf("%s: %w", step.label, err)
			}
			if err = pin(); err != nil {
				return err
			}
			if err = writeOutput(out, name+" — "+step.label+" verified.\n"); err != nil {
				return err
			}
		}
		return nil
	}
	if apply {
		return s.WithTeamLock(ctx, root, work)
	}
	return work()
}
