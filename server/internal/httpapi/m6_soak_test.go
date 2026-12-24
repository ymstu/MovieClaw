package httpapi

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

func m6WaitPIDFile(t *testing.T, path string) int {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		raw, err := os.ReadFile(path)
		if err == nil {
			pid, convErr := strconv.Atoi(strings.TrimSpace(string(raw)))
			if convErr == nil && pid > 0 {
				return pid
			}
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for pid file %s", path)
	return 0
}

func m6WaitPIDGone(t *testing.T, pid int) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	_ = syscall.Kill(pid, syscall.SIGKILL)
	t.Fatalf("process %d still alive", pid)
}

func m6FakeFFmpegSpawningChild(t *testing.T, pidDir string) (leaderFile, childFile string) {
	t.Helper()
	binDir := t.TempDir()
	leaderFile = filepath.Join(pidDir, "leader.pid")
	childFile = filepath.Join(pidDir, "child.pid")
	script := fmt.Sprintf(`#!/bin/sh
case " $* " in
  *" -encoders "*) exit 0 ;;
  *" testsrc2="*) echo "hardware probe unsupported" >&2; exit 1 ;;
esac
echo $$ > '%s'
sleep 30 &
echo $! > '%s'
while true; do sleep 1; done
`, leaderFile, childFile)
	if err := os.WriteFile(filepath.Join(binDir, "ffmpeg"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	return leaderFile, childFile
}

func m6PrepareRealMagicSessionFile(t *testing.T, app *App, durationSeconds *int) int64 {
	t.Helper()
	fileID, _ := m4PrepareSessionFile(t, app)
	// Looks like an MP4 so localShouldUsePlaceholder is false and ffmpeg runs.
	media := writeMediaFile(t, t.TempDir(), "movie.mkv", []byte("\x00\x00\x00\x18ftypmp42\x00\x00\x00\x00mp42isom"))
	setFileRow(t, app, fileID, media, "mkv")
	if durationSeconds == nil {
		if _, err := app.DB.SQL.Exec(`UPDATE library_file SET duration_seconds = NULL WHERE id = ?`, fileID); err != nil {
			t.Fatal(err)
		}
	} else {
		if _, err := app.DB.SQL.Exec(`UPDATE library_file SET duration_seconds = ? WHERE id = ?`, *durationSeconds, fileID); err != nil {
			t.Fatal(err)
		}
	}
	return fileID
}

func TestM4PlaybackSessionStopReapsProcessGroup(t *testing.T) {
	app := newAcceptanceTestApp(t)
	member := memberCookies(t, app)
	pidDir := t.TempDir()
	leaderFile, childFile := m6FakeFFmpegSpawningChild(t, pidDir)
	duration := 60
	fileID := m6PrepareRealMagicSessionFile(t, app, &duration)

	data := m4StartSession(t, app, member, fileID, 0)
	sessionID := data["session_id"].(string)
	leaderPID := m6WaitPIDFile(t, leaderFile)
	childPID := m6WaitPIDFile(t, childFile)
	t.Cleanup(func() {
		_ = syscall.Kill(leaderPID, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})

	rec := doRequest(t, app, http.MethodDelete, "/api/v1/playback/sessions/"+sessionID, "", nil, member...)
	if rec.Code != http.StatusOK {
		t.Fatalf("stop session status=%d body=%s", rec.Code, rec.Body.String())
	}
	m6WaitPIDGone(t, childPID)
	m6WaitPIDGone(t, leaderPID)
}

func TestM4PlaybackSessionStartupTimeoutReapsProcessGroup(t *testing.T) {
	oldTimeout := playlistWaitTimeout
	playlistWaitTimeout = 150 * time.Millisecond
	t.Cleanup(func() { playlistWaitTimeout = oldTimeout })

	app := newAcceptanceTestApp(t)
	member := memberCookies(t, app)
	pidDir := t.TempDir()
	leaderFile, childFile := m6FakeFFmpegSpawningChild(t, pidDir)
	// No duration => live playlist path, so waitForLocalPlaylist waits for the
	// configured timeout instead of returning at the VOD fast-fail window.
	fileID := m6PrepareRealMagicSessionFile(t, app, nil)

	rec := postJSON(t, app, "/api/v1/playback/sessions", map[string]any{
		"file_id": fileID, "start_ms": 0,
		"capability": map[string]any{
			"video":      []any{map[string]any{"codec": "h264", "max_height": 1080}},
			"audio":      []any{map[string]any{"codec": "aac"}},
			"containers": []any{"mkv"},
		},
	}, member...)
	if rec.Code == http.StatusOK {
		t.Fatalf("expected startup timeout, got 200 body=%s", rec.Body.String())
	}
	leaderPID := m6WaitPIDFile(t, leaderFile)
	childPID := m6WaitPIDFile(t, childFile)
	t.Cleanup(func() {
		_ = syscall.Kill(leaderPID, syscall.SIGKILL)
		_ = syscall.Kill(childPID, syscall.SIGKILL)
	})
	m6WaitPIDGone(t, childPID)
	m6WaitPIDGone(t, leaderPID)
}
