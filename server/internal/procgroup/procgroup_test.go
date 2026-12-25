package procgroup

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// TestProcgroupHelper is re-executed as a child process by the tests below. It
// starts a descendant that inherits the process group, records its pid, and
// either exits immediately (leaving the descendant) or waits to be cancelled.
func TestProcgroupHelper(t *testing.T) {
	mode := os.Getenv("PROCGROUP_HELPER")
	if mode == "" {
		return
	}
	child := exec.Command("sleep", "30")
	if err := child.Start(); err != nil {
		os.Exit(2)
	}
	pidFile := os.Getenv("PROCGROUP_PID_FILE")
	if err := os.WriteFile(pidFile, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
		os.Exit(3)
	}
	if mode == "wait" {
		time.Sleep(30 * time.Second)
	}
	os.Exit(0)
}

func waitPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil && strings.TrimSpace(string(raw)) != "" {
			pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
			if err == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pid file %s", path)
	return 0
}

func waitGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		err := syscall.Kill(pid, 0)
		if err == syscall.ESRCH {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("descendant pid %d still alive", pid)
}

func helperCommand(t *testing.T, mode string, ctx context.Context) (*exec.Cmd, string) {
	t.Helper()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	var cmd *exec.Cmd
	if ctx != nil {
		cmd = CommandContext(ctx, os.Args[0], "-test.run=^TestProcgroupHelper$")
	} else {
		cmd = Command(os.Args[0], "-test.run=^TestProcgroupHelper$")
	}
	cmd.Env = append(os.Environ(), "PROCGROUP_HELPER="+mode, "PROCGROUP_PID_FILE="+pidFile)
	return cmd, pidFile
}

func TestCommandContextKillsProcessGroupOnCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cmd, pidFile := helperCommand(t, "wait", ctx)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start helper: %v", err)
	}
	pid := waitPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	cancel()
	done := make(chan error, 1)
	go func() { done <- Wait(cmd) }()
	select {
	case err := <-done:
		_ = err
	case <-time.After(5 * time.Second):
		t.Fatal("helper did not exit after cancel")
	}
	waitGone(t, pid)
}

func TestRunReapsDescendantsAfterLeaderExits(t *testing.T) {
	cmd, pidFile := helperCommand(t, "exit", nil)
	if err := Run(cmd); err != nil {
		t.Fatalf("run helper: %v", err)
	}
	pid := waitPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	waitGone(t, pid)
}

func TestCommandContextReapsDescendantsAfterNaturalExit(t *testing.T) {
	ctx := context.Background()
	pidFile := filepath.Join(t.TempDir(), "child.pid")
	cmd := CommandContext(ctx, os.Args[0], "-test.run=^TestProcgroupHelper$")
	cmd.Env = append(os.Environ(), "PROCGROUP_HELPER=exit", "PROCGROUP_PID_FILE="+pidFile)
	if err := Run(cmd); err != nil {
		t.Fatalf("run helper: %v", err)
	}
	pid := waitPIDFile(t, pidFile)
	t.Cleanup(func() { _ = syscall.Kill(pid, syscall.SIGKILL) })
	waitGone(t, pid)
}
