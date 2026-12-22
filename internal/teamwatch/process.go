package teamwatch

import (
	"bytes"
	"context"
	"os/exec"
	"syscall"
	"time"
)

const (
	maxChildOutput = 16 * 1024 * 1024
	shutdownGrace  = 5 * time.Second
)

type childOutput struct {
	buffer bytes.Buffer
	cancel context.CancelFunc
}

func (out *childOutput) Write(data []byte) (int, error) {
	if len(data) > maxChildOutput-out.buffer.Len() {
		out.cancel()
		return 0, context.Canceled
	}
	return out.buffer.Write(data)
}

func runProcess(ctx context.Context, command string, args []string, cwd string, env []string) (string, int) {
	ctx, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	process := exec.Command(command, args...)
	process.Dir = cwd
	process.Env = env
	process.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	process.WaitDelay = shutdownGrace
	output := &childOutput{cancel: cancel}
	process.Stdout = output
	process.Stderr = &childOutput{cancel: cancel}
	if ctx.Err() != nil || process.Start() != nil {
		return "", -1
	}
	done := make(chan error, 1)
	go func() { done <- process.Wait() }()
	select {
	case err := <-done:
		if ctx.Err() != nil {
			stopProcessGroup(process.Process.Pid, nil)
			return "", -1
		}
		if err == nil {
			return output.buffer.String(), 0
		}
		if process.ProcessState != nil && process.ProcessState.ExitCode() != 0 {
			return "", process.ProcessState.ExitCode()
		}
	case <-ctx.Done():
		stopProcessGroup(process.Process.Pid, done)
	}
	return "", -1
}

// Give shells time to run EXIT traps while also interrupting subprocesses
// they may be waiting for. Escalate as a group if anything remains.
func stopProcessGroup(pid int, done <-chan error) {
	group := -pid
	if syscall.Kill(group, syscall.SIGTERM) == nil {
		timer := time.NewTimer(shutdownGrace)
		defer timer.Stop()
		select {
		case <-done:
			done = nil
			if syscall.Kill(group, 0) == nil {
				<-timer.C
				_ = syscall.Kill(group, syscall.SIGKILL)
			}
		case <-timer.C:
			_ = syscall.Kill(group, syscall.SIGKILL)
		}
	}
	if done != nil {
		<-done
	}
}
