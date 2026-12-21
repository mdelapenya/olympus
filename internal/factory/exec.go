package factory

import (
	"context"
	"errors"
	"io"
	"os/exec"
	"syscall"
	"time"
)

type ExecOptions struct {
	Dir            string
	Env            []string
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Timeout        time.Duration
	Failure        string
	Inherit        bool
}

type Runner interface {
	Run(context.Context, string, []string, ExecOptions) ([]byte, error)
}

type RunnerFunc func(context.Context, string, []string, ExecOptions) ([]byte, error)

func (f RunnerFunc) Run(ctx context.Context, program string, args []string, opts ExecOptions) ([]byte, error) {
	return f(ctx, program, args, opts)
}

type commandRunner struct{}

func (commandRunner) Run(ctx context.Context, program string, args []string, opts ExecOptions) ([]byte, error) {
	if !opts.Inherit && opts.Timeout == 0 {
		opts.Timeout = 240 * time.Second
	}
	if opts.Timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, opts.Timeout)
		defer cancel()
	}
	cmd := exec.CommandContext(ctx, program, args...)
	cmd.WaitDelay = time.Second
	cmd.Dir = opts.Dir
	cmd.Env = opts.Env
	cmd.Stdin = opts.Stdin
	if opts.Inherit {
		cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
		cmd.WaitDelay = 5 * time.Second
		cmd.Stdout, cmd.Stderr = opts.Stdout, opts.Stderr
		if err := cmd.Run(); err != nil {
			return nil, errors.New(opts.Failure)
		}
		return nil, nil
	}
	out, stderr := &capture{}, &capture{}
	cmd.Stdout, cmd.Stderr = out, stderr
	if err := cmd.Run(); err != nil || out.overflow || stderr.overflow {
		return nil, errors.New(opts.Failure)
	}
	return out.data, nil
}

type capture struct {
	data     []byte
	overflow bool
}

func (c *capture) Write(p []byte) (int, error) {
	const limit = 1 << 20
	remaining := limit - len(c.data)
	if len(p) > remaining {
		c.overflow = true
		return 0, errors.New("command output exceeds capture limit")
	}
	c.data = append(c.data, p...)
	return len(p), nil
}
