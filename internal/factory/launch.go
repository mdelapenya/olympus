package factory

import (
	"context"
	"errors"
	"io"
)

func (s Service) Launch(ctx, attachContext context.Context, directory, name string, stdin io.Reader, stdout, stderr io.Writer) error {
	root, err := s.openTeamRoot(ctx, directory)
	if err != nil {
		return err
	}
	defer root.Close()
	snapshot, err := captureVerification(root)
	if err != nil {
		return err
	}
	record := metadataObject(snapshot.inventory[name])
	if err := s.verifyCapturedRecord(ctx, root, name, snapshot); err != nil {
		return err
	}
	sandbox := verifyString(record, "sandbox")
	id := verifyString(record, "sandboxId")
	env, err := s.slackEnv(ctx, sandbox)
	if err != nil {
		return err
	}
	runner := s.Runner
	if runner == nil {
		runner = commandRunner{}
	}
	const failure = "Could not attach to the enrolled sandbox."
	if ctx.Err() != nil {
		return errors.New(failure)
	}
	if err := s.verifySandboxID(ctx, sandbox, id); err != nil {
		return err
	}
	// Use only the record verified above. Recheck metadata after the external
	// probes so a concurrent inventory edit cannot redirect this attachment.
	if err := snapshot.unchanged(root); err != nil {
		return err
	}
	args := append([]string{"run", "--name", sandbox}, env...)

	_, err = runner.Run(attachContext, "sbx", args, ExecOptions{
		Stdin: stdin, Stdout: stdout, Stderr: stderr, Inherit: true, Failure: failure,
	})
	if err != nil {
		return errors.New(failure)
	}
	return nil
}
