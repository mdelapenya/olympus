package factory

import (
	"context"
	"errors"
	"io"
)

func (s Service) Launch(ctx, attachContext context.Context, directory, name string, stdin io.Reader, stdout, stderr io.Writer) error {
	if err := s.Verify(ctx, directory, name); err != nil {
		return err
	}
	env, err := s.slackEnv(ctx, name)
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
	args := append([]string{"run", "--name", name}, env...)
	_, err = runner.Run(attachContext, "sbx", args, ExecOptions{
		Stdin: stdin, Stdout: stdout, Stderr: stderr, Inherit: true, Failure: failure,
	})
	if err != nil {
		return errors.New(failure)
	}
	return nil
}
