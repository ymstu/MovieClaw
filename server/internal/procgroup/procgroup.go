// Package procgroup starts external tools in their own process group and
// reclaims the whole group on cancellation, timeout, or completion. This keeps
// ffmpeg/ffprobe children from surviving as orphans when a request is cancelled
// or a session is stopped.
package procgroup

import (
	"context"
	"os/exec"
	"syscall"
	"time"
)

// WaitDelay bounds how long Wait waits for inherited I/O pipes after the
// process exits or is cancelled.
const WaitDelay = 5 * time.Second

// Configure puts cmd in its own process group.
func Configure(cmd *exec.Cmd) *exec.Cmd {
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

// Command creates a command in its own process group.
func Command(name string, args ...string) *exec.Cmd {
	return Configure(exec.Command(name, args...))
}

// CommandContext creates a command in its own process group whose cancellation
// kills the entire group instead of only the group leader.
func CommandContext(ctx context.Context, name string, args ...string) *exec.Cmd {
	cmd := Configure(exec.CommandContext(ctx, name, args...))
	cmd.Cancel = func() error {
		return KillGroup(cmd, syscall.SIGKILL)
	}
	cmd.WaitDelay = WaitDelay
	return cmd
}

// Kill sends SIGKILL to the process group led by cmd.
func Kill(cmd *exec.Cmd) error {
	return KillGroup(cmd, syscall.SIGKILL)
}

// KillGroup sends sig to the process group led by cmd. It treats an already
// exited group as success.
func KillGroup(cmd *exec.Cmd, sig syscall.Signal) error {
	if cmd == nil || cmd.Process == nil {
		return nil
	}
	return SignalGroup(cmd.Process.Pid, sig)
}

// SignalGroup sends sig to the process group with the given leader pid.
func SignalGroup(pid int, sig syscall.Signal) error {
	if pid <= 0 {
		return nil
	}
	err := syscall.Kill(-pid, sig)
	if err == syscall.ESRCH {
		return nil
	}
	return err
}

// Wait waits for cmd and then kills any descendants that stayed in its process
// group. Callers must use this instead of cmd.Wait so a leader exiting does not
// leave children behind.
func Wait(cmd *exec.Cmd) error {
	if cmd == nil {
		return nil
	}
	err := cmd.Wait()
	_ = KillGroup(cmd, syscall.SIGKILL)
	return err
}

// Run starts cmd, waits for it, and reaps the whole process group.
func Run(cmd *exec.Cmd) error {
	if cmd == nil {
		return nil
	}
	err := cmd.Run()
	_ = KillGroup(cmd, syscall.SIGKILL)
	return err
}

// Output starts cmd, captures stdout, waits for it, and reaps the whole group.
func Output(cmd *exec.Cmd) ([]byte, error) {
	if cmd == nil {
		return nil, nil
	}
	out, err := cmd.Output()
	_ = KillGroup(cmd, syscall.SIGKILL)
	return out, err
}
