package imagecontract

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Fake API / fake nginx helper process
// ---------------------------------------------------------------------------

func TestM6HelperProcess(t *testing.T) {
	mode := os.Getenv("M6_HELPER")
	if mode == "" {
		return
	}
	switch mode {
	case "api":
		runHelperAPI()
	case "nginx":
		runHelperNginx()
	default:
		os.Exit(2)
	}
	os.Exit(0)
}

func helperAtoi(raw string, def int) int {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return def
	}
	n, err := strconv.Atoi(raw)
	if err != nil {
		return def
	}
	return n
}

func helperDurationMS(name string, defMS int) time.Duration {
	return time.Duration(helperAtoi(os.Getenv(name), defMS)) * time.Millisecond
}

func helperIncrementState(path string) int {
	if path == "" {
		return 1
	}
	n := 0
	if raw, err := os.ReadFile(path); err == nil {
		n, _ = strconv.Atoi(strings.TrimSpace(string(raw)))
	}
	n++
	_ = os.WriteFile(path, []byte(strconv.Itoa(n)), 0o644)
	return n
}

func helperMarkOnce(path string) bool {
	if path == "" {
		return true
	}
	if _, err := os.Stat(path); err == nil {
		return false
	}
	_ = os.WriteFile(path, []byte("1"), 0o644)
	return true
}

func runHelperAPI() {
	startCount := os.Getenv("M6_API_START_COUNT")
	if startCount != "" {
		_ = helperIncrementState(startCount)
	}
	if snapshot := os.Getenv("M6_API_ENV_FILE"); snapshot != "" {
		data, _ := json.Marshal(map[string]string{
			"binary":        os.Getenv("M6_API_BINARY"),
			"app_host":      os.Getenv("APP_HOST"),
			"app_port":      os.Getenv("APP_PORT"),
			"code_source":   os.Getenv("MOVIECLAW_CODE_SOURCE"),
			"code_root":     os.Getenv("MOVIECLAW_CODE_ROOT"),
			"overlay":       os.Getenv("MOVIECLAW_OVERLAY_VERSION"),
			"web_dir":       os.Getenv("MOVIECLAW_WEB_DIR"),
			"runtime":       os.Getenv("MOVIECLAW_RUNTIME_VERSION"),
			"updates_dir":   os.Getenv("MOVIECLAW_UPDATES_DIR"),
			"data_dir":      os.Getenv("MOVIECLAW_DATA_DIR"),
			"web_port_file": os.Getenv("MOVIECLAW_WEB_PORT_FILE"),
			"process":       "api",
		})
		_ = os.WriteFile(snapshot, data, 0o644)
	}

	mode := os.Getenv("M6_API_MODE")
	if mode == "" {
		mode = "serve"
	}
	exitCode := helperAtoi(os.Getenv("M6_API_EXIT_CODE"), 17)
	switch mode {
	case "exit":
		os.Exit(exitCode)
	case "hang":
		select {}
	case "restart-once":
		if helperMarkOnce(os.Getenv("M6_API_STATE_FILE")) {
			os.Exit(42)
		}
	case "restart-twice":
		if helperIncrementState(os.Getenv("M6_API_STATE_FILE")) <= 2 {
			os.Exit(42)
		}
	case "restart-then-fail":
		if helperIncrementState(os.Getenv("M6_API_STATE_FILE")) >= 2 {
			os.Exit(exitCode)
		}
	}

	if delay := helperDurationMS("M6_API_DELAY_MS", 0); delay > 0 {
		time.Sleep(delay)
	}
	port := os.Getenv("APP_PORT")
	if port == "" {
		port = "8000"
	}
	ln, err := net.Listen("tcp", "127.0.0.1:"+port)
	if err != nil {
		fmt.Fprintln(os.Stderr, "fake api listen:", err)
		os.Exit(3)
	}
	started := time.Now()
	failAfter := helperDurationMS("M6_API_FAIL_AFTER_MS", 0)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			if failAfter > 0 && time.Since(started) >= failAfter {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte("failed"))
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if mode == "bad-health" {
				_, _ = w.Write([]byte(`{"status":"ok"}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"ok","service":"movieclaw","environment":"production","spec_hash":"dc322d18334ee750","version":"0.54.0","instance_id":null,"proof":null}`))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})
	srv := &http.Server{Handler: handler}
	if mode == "restart-after-ready-once" && helperMarkOnce(os.Getenv("M6_API_STATE_FILE")) {
		code := helperAtoi(os.Getenv("M6_API_RESTART_EXIT_CODE"), 42)
		delay := helperDurationMS("M6_API_RESTART_DELAY_MS", 1500)
		go func() {
			time.Sleep(delay)
			os.Exit(code)
		}()
	}
	if mode == "restart-then-fail" {
		delay := helperDurationMS("M6_API_RESTART_DELAY_MS", 1500)
		go func() {
			time.Sleep(delay)
			os.Exit(42)
		}()
	}
	if mode == "exit-after-ready" {
		delay := helperDurationMS("M6_API_EXIT_AFTER_READY_MS", 1500)
		go func() {
			time.Sleep(delay)
			os.Exit(exitCode)
		}()
	}
	if err := srv.Serve(ln); err != nil && err != http.ErrServerClosed {
		os.Exit(1)
	}
}

func runHelperNginx() {
	args := os.Args[1:]
	var confPath string
	reload := false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-c":
			if i+1 < len(args) {
				confPath = args[i+1]
				i++
			}
		case "-s":
			reload = true
			i++
		}
	}
	if confPath == "" {
		os.Exit(2)
	}
	if reload {
		raw, err := os.ReadFile(confPath + ".pid")
		if err != nil {
			os.Exit(1)
		}
		pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
		if pid <= 0 || syscall.Kill(pid, syscall.SIGHUP) != nil {
			os.Exit(1)
		}
		os.Exit(0)
	}
	if err := os.WriteFile(confPath+".pid", []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		os.Exit(1)
	}

	var mu sync.RWMutex
	var webPort, apiPort string
	readConf := func() error {
		raw, err := os.ReadFile(confPath)
		if err != nil {
			return err
		}
		text := string(raw)
		webMatch := regexp.MustCompile(`listen\s+[0-9.]+:(\d+)`).FindStringSubmatch(text)
		apiMatch := regexp.MustCompile(`server\s+127\.0\.0\.1:(\d+)`).FindStringSubmatch(text)
		if len(webMatch) < 2 || len(apiMatch) < 2 {
			return fmt.Errorf("cannot parse rendered nginx config")
		}
		mu.Lock()
		webPort, apiPort = webMatch[1], apiMatch[1]
		mu.Unlock()
		return nil
	}
	if err := readConf(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	client := &http.Client{Timeout: 2 * time.Second, Transport: &http.Transport{DisableKeepAlives: true}}
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.RLock()
		api := apiPort
		mu.RUnlock()
		target := "http://127.0.0.1:" + api + r.URL.RequestURI()
		req, err := http.NewRequestWithContext(r.Context(), r.Method, target, r.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadGateway)
			return
		}
		req.Header = r.Header.Clone()
		resp, err := client.Do(req)
		if err != nil {
			if strings.HasPrefix(r.URL.Path, "/api/") {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"success":false,"code":"APP_STARTING","message":"应用正在启动，请稍候","details":null}`))
			} else {
				w.Header().Set("Cache-Control", "no-store")
				w.Header().Set("X-Movieclaw-Starting", "1")
				w.WriteHeader(http.StatusOK)
				_, _ = w.Write([]byte("<html>movieclaw 正在启动</html>"))
			}
			return
		}
		defer func() { _ = resp.Body.Close() }()
		for k, vals := range resp.Header {
			for _, v := range vals {
				w.Header().Add(k, v)
			}
		}
		w.WriteHeader(resp.StatusCode)
		_, _ = io.Copy(w, resp.Body)
	})
	var (
		server *http.Server
		ln     net.Listener
	)
	startServer := func(port string) error {
		listener, err := net.Listen("tcp", "127.0.0.1:"+port)
		if err != nil {
			return err
		}
		srv := &http.Server{Handler: handler}
		ln = listener
		server = srv
		go func() { _ = srv.Serve(listener) }()
		return nil
	}
	mu.RLock()
	initialPort := webPort
	mu.RUnlock()
	if err := startServer(initialPort); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	hup := make(chan os.Signal, 1)
	signal.Notify(hup, syscall.SIGHUP)
	for range hup {
		if err := readConf(); err != nil {
			continue
		}
		if server != nil {
			_ = server.Close()
		}
		if ln != nil {
			_ = ln.Close()
		}
		mu.RLock()
		nextPort := webPort
		mu.RUnlock()
		if err := startServer(nextPort); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
}

// ---------------------------------------------------------------------------
// Test fixtures / helpers
// ---------------------------------------------------------------------------

type layout struct {
	root        string
	appRoot     string
	dataDir     string
	runtimeFile string
	updatesDir  string
	stateDir    string
	baselineBin string
	webDir      string
	script      string
}

func repoRoot(t *testing.T) string {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok {
		t.Fatal("runtime.Caller failed")
	}
	return filepath.Clean(filepath.Join(filepath.Dir(file), "..", "..", ".."))
}

func entrypointPath(t *testing.T) string {
	t.Helper()
	return filepath.Join(repoRoot(t), "docker", "entrypoint.sh")
}

func newLayout(t *testing.T) *layout {
	t.Helper()
	root := t.TempDir()
	l := &layout{
		root:        root,
		appRoot:     filepath.Join(root, "app"),
		dataDir:     filepath.Join(root, "data"),
		runtimeFile: filepath.Join(root, "runtime"),
		script:      "#!/bin/sh\nexit 0\n",
	}
	l.updatesDir = filepath.Join(l.dataDir, "updates")
	l.stateDir = filepath.Join(l.updatesDir, "state")
	l.baselineBin = filepath.Join(l.appRoot, "bin", "movieclaw")
	l.webDir = filepath.Join(l.appRoot, "web")
	for _, dir := range []string{l.appRoot, l.dataDir, filepath.Dir(l.baselineBin), l.webDir} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(l.runtimeFile, []byte("6\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(l.baselineBin, []byte(l.script), 0o755); err != nil {
		t.Fatal(err)
	}
	return l
}

func shellQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", "'\\''") + "'"
}

func wrapperScript(mode, testBin string) string {
	return fmt.Sprintf("#!/bin/sh\nexport M6_API_BINARY=\"$0\"\nM6_HELPER=%s exec %s -test.run='^TestM6HelperProcess$' -- \"$@\"\n", mode, shellQuote(testBin))
}

func testBinary(t *testing.T) string {
	t.Helper()
	bin, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	return bin
}

func baseEnv(l *layout, extras ...string) []string {
	path := os.Getenv("PATH")
	if path == "" {
		path = "/usr/local/bin:/usr/bin:/bin"
	}
	env := []string{
		"PATH=" + path,
		"HOME=" + os.Getenv("HOME"),
		"MOVIECLAW_APP_ROOT=" + l.appRoot,
		"MOVIECLAW_DATA_DIR=" + l.dataDir,
		"MOVIECLAW_RUNTIME_FILE=" + l.runtimeFile,
	}
	return append(env, extras...)
}

type overlayOptions struct {
	requiresRuntime int
	manifestText    string
	omitFiles       bool
	noBinary        bool
	nonExecutable   bool
}

func writeOverlay(t *testing.T, l *layout, version string, opts overlayOptions) string {
	t.Helper()
	vdir := filepath.Join(l.updatesDir, "versions", "v"+version)
	if err := os.MkdirAll(vdir, 0o755); err != nil {
		t.Fatal(err)
	}
	if !opts.noBinary {
		mode := os.FileMode(0o755)
		if opts.nonExecutable {
			mode = 0o644
		}
		if err := os.WriteFile(filepath.Join(vdir, "movieclaw"), []byte(l.script), mode); err != nil {
			t.Fatal(err)
		}
	}
	manifest := opts.manifestText
	if manifest == "" {
		obj := map[string]any{
			"schema":           1,
			"version":          version,
			"requires_runtime": opts.requiresRuntime,
		}
		if !opts.omitFiles {
			obj["files"] = map[string]any{
				"movieclaw.tar.gz": map[string]any{"sha256": strings.Repeat("0", 64), "size": 1},
			}
		}
		raw, err := json.Marshal(obj)
		if err != nil {
			t.Fatal(err)
		}
		manifest = string(raw)
	}
	if err := os.WriteFile(filepath.Join(vdir, "manifest.json"), []byte(manifest), 0o644); err != nil {
		t.Fatal(err)
	}
	return vdir
}

func linkOverlay(t *testing.T, l *layout, name, target string) {
	t.Helper()
	if err := os.MkdirAll(l.updatesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(l.updatesDir, name)
	_ = os.Remove(link)
	if err := os.Symlink(target, link); err != nil {
		t.Fatal(err)
	}
}

func markBad(t *testing.T, l *layout, version string) {
	t.Helper()
	if err := os.MkdirAll(l.stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(l.stateDir, "bad-"+version), nil, 0o644); err != nil {
		t.Fatal(err)
	}
}

func runResolve(t *testing.T, l *layout, extras ...string) map[string]string {
	t.Helper()
	cmd := exec.Command("bash", entrypointPath(t), "resolve")
	cmd.Env = baseEnv(l, extras...)
	raw, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("resolve failed: %v\n%s", err, raw)
	}
	out := map[string]string{}
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			out[k] = v
		}
	}
	return out
}

func freePort(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ln.Close() }()
	_, port, err := net.SplitHostPort(ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	return port
}

// ---------------------------------------------------------------------------
// Overlay resolution matrix
// ---------------------------------------------------------------------------

func TestImageResolveBaseline(t *testing.T) {
	l := newLayout(t)
	out := runResolve(t, l)
	if out["source"] != "baseline" || out["version"] != "" {
		t.Fatalf("resolve = %v", out)
	}
	if out["code_root"] != l.appRoot || out["binary"] != l.baselineBin || out["web_dir"] != l.webDir {
		t.Fatalf("baseline paths = %v", out)
	}
	if out["runtime"] != "6" || out["web_port"] != "3000" || out["web_port_source"] != "default" || out["api_port"] != "8000" {
		t.Fatalf("baseline defaults = %v", out)
	}
}

func TestImageResolveOverlayMatrix(t *testing.T) {
	cases := []struct {
		name       string
		setup      func(t *testing.T, l *layout)
		wantSource string
		wantVer    string
	}{
		{
			name: "valid current wins",
			setup: func(t *testing.T, l *layout) {
				vdir := writeOverlay(t, l, "0.2.0", overlayOptions{requiresRuntime: 6})
				linkOverlay(t, l, "current", vdir)
			},
			wantSource: "overlay", wantVer: "0.2.0",
		},
		{
			name: "runtime mismatch falls back",
			setup: func(t *testing.T, l *layout) {
				vdir := writeOverlay(t, l, "0.2.0", overlayOptions{requiresRuntime: 7})
				linkOverlay(t, l, "current", vdir)
			},
			wantSource: "baseline",
		},
		{
			name: "corrupt manifest falls back",
			setup: func(t *testing.T, l *layout) {
				vdir := writeOverlay(t, l, "0.2.0", overlayOptions{manifestText: "{oops"})
				linkOverlay(t, l, "current", vdir)
			},
			wantSource: "baseline",
		},
		{
			name: "manifest missing files falls back",
			setup: func(t *testing.T, l *layout) {
				vdir := writeOverlay(t, l, "0.2.0", overlayOptions{requiresRuntime: 6, omitFiles: true})
				linkOverlay(t, l, "current", vdir)
			},
			wantSource: "baseline",
		},
		{
			name: "missing binary falls back",
			setup: func(t *testing.T, l *layout) {
				vdir := writeOverlay(t, l, "0.2.0", overlayOptions{requiresRuntime: 6, noBinary: true})
				linkOverlay(t, l, "current", vdir)
			},
			wantSource: "baseline",
		},
		{
			name: "non executable binary falls back",
			setup: func(t *testing.T, l *layout) {
				vdir := writeOverlay(t, l, "0.2.0", overlayOptions{requiresRuntime: 6, nonExecutable: true})
				linkOverlay(t, l, "current", vdir)
			},
			wantSource: "baseline",
		},
		{
			name: "dangling current falls back",
			setup: func(t *testing.T, l *layout) {
				linkOverlay(t, l, "current", filepath.Join(l.updatesDir, "versions", "v9.9.9"))
			},
			wantSource: "baseline",
		},
		{
			name: "bad current uses previous",
			setup: func(t *testing.T, l *layout) {
				bad := writeOverlay(t, l, "0.3.0", overlayOptions{requiresRuntime: 6})
				prev := writeOverlay(t, l, "0.2.0", overlayOptions{requiresRuntime: 6})
				linkOverlay(t, l, "current", bad)
				linkOverlay(t, l, "previous", prev)
				markBad(t, l, "0.3.0")
			},
			wantSource: "overlay", wantVer: "0.2.0",
		},
		{
			name: "bad current and previous fall back",
			setup: func(t *testing.T, l *layout) {
				cur := writeOverlay(t, l, "0.3.0", overlayOptions{requiresRuntime: 6})
				prev := writeOverlay(t, l, "0.2.0", overlayOptions{requiresRuntime: 6})
				linkOverlay(t, l, "current", cur)
				linkOverlay(t, l, "previous", prev)
				markBad(t, l, "0.3.0")
				markBad(t, l, "0.2.0")
			},
			wantSource: "baseline",
		},
		{
			name: "runtime file missing disables overlay",
			setup: func(t *testing.T, l *layout) {
				_ = os.Remove(l.runtimeFile)
				vdir := writeOverlay(t, l, "0.2.0", overlayOptions{requiresRuntime: 0})
				linkOverlay(t, l, "current", vdir)
			},
			wantSource: "baseline",
		},
		{
			name: "overlay web dir wins",
			setup: func(t *testing.T, l *layout) {
				vdir := writeOverlay(t, l, "0.2.0", overlayOptions{requiresRuntime: 6})
				if err := os.MkdirAll(filepath.Join(vdir, "web"), 0o755); err != nil {
					t.Fatal(err)
				}
				linkOverlay(t, l, "current", vdir)
			},
			wantSource: "overlay", wantVer: "0.2.0",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			l := newLayout(t)
			tc.setup(t, l)
			out := runResolve(t, l)
			if out["source"] != tc.wantSource || out["version"] != tc.wantVer {
				t.Fatalf("source/version = %s/%s, want %s/%s (out=%v)", out["source"], out["version"], tc.wantSource, tc.wantVer, out)
			}
			if tc.wantSource == "overlay" {
				vdir := filepath.Join(l.updatesDir, "versions", "v"+tc.wantVer)
				resolved, _ := filepath.EvalSymlinks(vdir)
				if out["code_root"] != resolved || out["binary"] != filepath.Join(resolved, "movieclaw") {
					t.Fatalf("overlay paths = %v (vdir=%s)", out, resolved)
				}
				if tc.name == "overlay web dir wins" {
					if out["web_dir"] != filepath.Join(resolved, "web") {
						t.Fatalf("overlay web_dir = %q", out["web_dir"])
					}
				} else if out["web_dir"] != l.webDir {
					t.Fatalf("baseline web_dir = %q, want %q", out["web_dir"], l.webDir)
				}
			}
		})
	}
}

func TestImageResolveImageUpgradeIgnoresStaleOverlay(t *testing.T) {
	l := newLayout(t)
	vdir := writeOverlay(t, l, "0.3.0", overlayOptions{requiresRuntime: 1})
	linkOverlay(t, l, "current", vdir)
	linkOverlay(t, l, "previous", vdir)
	if out := runResolve(t, l); out["source"] != "baseline" {
		t.Fatalf("runtime mismatch should ignore overlay: %v", out)
	}
	if err := os.WriteFile(l.runtimeFile, []byte("2\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := runResolve(t, l); out["source"] != "baseline" || out["runtime"] != "2" {
		t.Fatalf("after image runtime bump: %v", out)
	}
	// Matching overlay remains eligible after image upgrade.
	vdir2 := writeOverlay(t, l, "0.4.0", overlayOptions{requiresRuntime: 2})
	linkOverlay(t, l, "current", vdir2)
	if out := runResolve(t, l); out["source"] != "overlay" || out["version"] != "0.4.0" {
		t.Fatalf("new runtime overlay: %v", out)
	}
}

// ---------------------------------------------------------------------------
// Port resolution
// ---------------------------------------------------------------------------

func TestImageResolvePortMatrix(t *testing.T) {
	l := newLayout(t)
	if out := runResolve(t, l, "MOVIECLAW_WEB_PORT=8096"); out["web_port"] != "8096" || out["web_port_source"] != "env" {
		t.Fatalf("env port = %v", out)
	}
	portFile := filepath.Join(l.dataDir, "config", "web-port")
	if err := os.MkdirAll(filepath.Dir(portFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(portFile, []byte("9123\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if out := runResolve(t, l, "MOVIECLAW_WEB_PORT=8096"); out["web_port"] != "9123" || out["web_port_source"] != "setting" {
		t.Fatalf("setting port = %v", out)
	}
	for _, bad := range []string{"", "abc", "0", "65536", "99999999999"} {
		if err := os.WriteFile(portFile, []byte(bad), 0o644); err != nil {
			t.Fatal(err)
		}
		if out := runResolve(t, l, "MOVIECLAW_WEB_PORT=8096"); out["web_port"] != "8096" || out["web_port_source"] != "env" {
			t.Fatalf("bad port file %q -> %v", bad, out)
		}
	}
	if out := runResolve(t, l, "MOVIECLAW_WEB_PORT=8096", "MOVIECLAW_API_PORT=13001"); out["api_port"] != "13001" || out["web_port"] != "8096" {
		t.Fatalf("custom ports = %v", out)
	}
	for _, bad := range []string{"abc", "-1", "0", "65536", "99999999999", "13001;exit"} {
		cmd := exec.Command("bash", entrypointPath(t), "resolve")
		cmd.Env = baseEnv(l, "MOVIECLAW_API_PORT="+bad)
		raw, err := cmd.CombinedOutput()
		if err == nil || !strings.Contains(string(raw), "MOVIECLAW_API_PORT") || !strings.Contains(string(raw), "非法") {
			t.Fatalf("bad api port %q err=%v output=%s", bad, err, raw)
		}
	}
}

func TestImageResolveUnbindableSettingPortIsDiscarded(t *testing.T) {
	l := newLayout(t)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = occupied.Close() }()
	_, port, _ := net.SplitHostPort(occupied.Addr().String())
	portFile := filepath.Join(l.dataDir, "config", "web-port")
	if err := os.MkdirAll(filepath.Dir(portFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(portFile, []byte(port+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := runResolve(t, l, "MOVIECLAW_WEB_PORT=8096")
	if out["web_port"] != "8096" || out["web_port_source"] != "env" {
		t.Fatalf("unbindable setting port = %v", out)
	}
	if _, err := os.Stat(portFile); !os.IsNotExist(err) {
		t.Fatalf("port file should be moved: %v", err)
	}
	raw, err := os.ReadFile(portFile + ".rejected")
	if err != nil || strings.TrimSpace(string(raw)) != port {
		t.Fatalf("rejected port file = %q err=%v", raw, err)
	}
}

func TestImageResolveUnbindableEnvPortIsKept(t *testing.T) {
	l := newLayout(t)
	occupied, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = occupied.Close() }()
	_, port, _ := net.SplitHostPort(occupied.Addr().String())
	out := runResolve(t, l, "MOVIECLAW_WEB_PORT="+port)
	if out["web_port"] != port || out["web_port_source"] != "env" {
		t.Fatalf("env port = %v", out)
	}
}

// ---------------------------------------------------------------------------
// Supervision
// ---------------------------------------------------------------------------

type supervision struct {
	l         *layout
	env       []string
	webPort   string
	apiPort   string
	nginxBin  string
	assetsDir string
	nginxRun  string
}

func newSupervision(t *testing.T) *supervision {
	t.Helper()
	l := newLayout(t)
	bin := testBinary(t)
	l.script = wrapperScript("api", bin)
	if err := os.WriteFile(l.baselineBin, []byte(l.script), 0o755); err != nil {
		t.Fatal(err)
	}
	binDir := filepath.Join(l.root, "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	nginxBin := filepath.Join(binDir, "fake-nginx")
	if err := os.WriteFile(nginxBin, []byte(wrapperScript("nginx", bin)), 0o755); err != nil {
		t.Fatal(err)
	}
	assetsDir := filepath.Join(l.root, "assets")
	if err := os.MkdirAll(assetsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(assetsDir, "starting.html"), []byte("<html>movieclaw 正在启动</html>"), 0o644); err != nil {
		t.Fatal(err)
	}
	webPort := freePort(t)
	apiPort := freePort(t)
	nginxRun := filepath.Join(l.root, "nginx-run")
	path := filepath.Dir(nginxBin) + string(os.PathListSeparator) + os.Getenv("PATH")
	s := &supervision{
		l: l, webPort: webPort, apiPort: apiPort, nginxBin: nginxBin,
		assetsDir: assetsDir, nginxRun: nginxRun,
	}
	s.env = []string{
		"PATH=" + path,
		"HOME=" + os.Getenv("HOME"),
		"MOVIECLAW_APP_ROOT=" + l.appRoot,
		"MOVIECLAW_DATA_DIR=" + l.dataDir,
		"MOVIECLAW_RUNTIME_FILE=" + l.runtimeFile,
		"MOVIECLAW_WEB_PORT=" + webPort,
		"MOVIECLAW_API_PORT=" + apiPort,
		"MOVIECLAW_NGINX_BIN=" + nginxBin,
		"MOVIECLAW_NGINX_TEMPLATE=" + filepath.Join(repoRoot(t), "docker", "nginx.conf.template"),
		"MOVIECLAW_NGINX_ASSETS_DIR=" + assetsDir,
		"MOVIECLAW_NGINX_RUN_DIR=" + nginxRun,
		"MOVIECLAW_API_STARTUP_TIMEOUT_SECONDS=6",
		"MOVIECLAW_API_RESTART_TIMEOUT_SECONDS=3",
		"MOVIECLAW_HEALTHCHECK_INTERVAL_SECONDS=1",
		"MOVIECLAW_HEALTHCHECK_FAILURE_THRESHOLD=2",
		"MOVIECLAW_SHUTDOWN_GRACE_SECONDS=1",
		"M6_TEST_BIN=" + bin,
		"M6_API_MODE=serve",
		"M6_API_START_COUNT=" + filepath.Join(l.root, "api-start-count"),
		"M6_API_ENV_FILE=" + filepath.Join(l.root, "api-env.json"),
		"M6_API_STATE_FILE=" + filepath.Join(l.root, "api-state"),
	}
	return s
}

func (s *supervision) with(key, value string) {
	prefix := key + "="
	for i, item := range s.env {
		if strings.HasPrefix(item, prefix) {
			s.env[i] = prefix + value
			return
		}
	}
	s.env = append(s.env, prefix+value)
}

func (s *supervision) frontURL(path string) string {
	return "http://127.0.0.1:" + s.webPort + path
}

func (s *supervision) frontURLAt(port, path string) string {
	return "http://127.0.0.1:" + port + path
}

func (s *supervision) apiURL(path string) string {
	return "http://127.0.0.1:" + s.apiPort + path
}

type syncBuffer struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuffer) Write(p []byte) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.Write(p)
}

func (s *syncBuffer) String() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.b.String()
}

func (s *supervision) start(t *testing.T) (*exec.Cmd, *syncBuffer) {
	t.Helper()
	var buf syncBuffer
	cmd := exec.Command("bash", entrypointPath(t))
	cmd.Env = s.env
	cmd.Stdout = &buf
	cmd.Stderr = &buf
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	return cmd, &buf
}

func waitForOutput(t *testing.T, buf *syncBuffer, substr string, timeout time.Duration) {
	t.Helper()
	waitFor(t, timeout, "entrypoint output "+substr, func() bool {
		return strings.Contains(buf.String(), substr)
	})
}

func waitExit(t *testing.T, cmd *exec.Cmd, timeout time.Duration) int {
	t.Helper()
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		_ = err
		return cmd.ProcessState.ExitCode()
	case <-time.After(timeout):
		_ = cmd.Process.Kill()
		err := <-done
		_ = err
		t.Fatalf("entrypoint did not exit within %s", timeout)
		return -1
	}
}

func stopProcess(t *testing.T, cmd *exec.Cmd) int {
	t.Helper()
	if cmd.ProcessState == nil {
		_ = cmd.Process.Signal(syscall.SIGTERM)
	}
	return waitExit(t, cmd, 8*time.Second)
}

type httpResult struct {
	Status int
	Body   string
	Header http.Header
}

func tryGet(url string) (httpResult, error) {
	client := &http.Client{Timeout: time.Second}
	resp, err := client.Get(url)
	if err != nil {
		return httpResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return httpResult{Status: resp.StatusCode, Body: string(raw), Header: resp.Header}, nil
}

func waitFor(t *testing.T, timeout time.Duration, desc string, fn func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for {
		if fn() {
			return
		}
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for %s", desc)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

func waitForHTTPStatus(t *testing.T, url string, status int, timeout time.Duration) httpResult {
	t.Helper()
	var result httpResult
	waitFor(t, timeout, fmt.Sprintf("%s -> %d", url, status), func() bool {
		r, err := tryGet(url)
		if err != nil {
			return false
		}
		if r.Status == status {
			result = r
			return true
		}
		return false
	})
	return result
}

func waitForHealth(t *testing.T, url string, timeout time.Duration) {
	t.Helper()
	waitFor(t, timeout, url+" healthy", func() bool {
		r, err := tryGet(url)
		return err == nil && r.Status == http.StatusOK && strings.Contains(r.Body, `"spec_hash"`) && strings.Contains(r.Body, `"version"`)
	})
}

func readCount(path string) int {
	raw, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	n, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	return n
}

func waitForCount(t *testing.T, path string, want int, timeout time.Duration) {
	t.Helper()
	waitFor(t, timeout, fmt.Sprintf("%s >= %d", path, want), func() bool {
		return readCount(path) >= want
	})
}

func readLastExit(t *testing.T, l *layout) map[string]any {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(l.stateDir, "last-exit.json"))
	if err != nil {
		t.Fatalf("read last-exit.json: %v", err)
	}
	var out map[string]any
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func readEnvSnapshot(t *testing.T, l *layout) map[string]string {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join(l.root, "api-env.json"))
	if err != nil {
		t.Fatalf("read api env snapshot: %v", err)
	}
	var out map[string]string
	if err := json.Unmarshal(raw, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestImagePlaceholderAndStartupOrder(t *testing.T) {
	s := newSupervision(t)
	s.with("M6_API_DELAY_MS", "2000")
	cmd, buf := s.start(t)
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()
	// nginx 必须先于服务就绪；启动窗口内页面 200 占位页、API 503。
	page := waitForHTTPStatus(t, s.frontURL("/"), http.StatusOK, 3*time.Second)
	if !strings.Contains(page.Body, "正在启动") || page.Header.Get("X-Movieclaw-Starting") != "1" {
		t.Fatalf("placeholder = %+v", page)
	}
	api := waitForHTTPStatus(t, s.frontURL("/api/v1/health"), http.StatusServiceUnavailable, 2*time.Second)
	if !strings.Contains(api.Body, "APP_STARTING") {
		t.Fatalf("api placeholder = %+v", api)
	}
	waitForHealth(t, s.frontURL("/api/v1/health"), 8*time.Second)
	waitForHealth(t, s.apiURL("/api/v1/health"), 3*time.Second)
	if cmd.ProcessState != nil {
		t.Fatalf("entrypoint exited early")
	}
	rendered, err := os.ReadFile(filepath.Join(s.nginxRun, "nginx.conf"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(rendered)
	for _, placeholder := range []string{"__WEB_PORT__", "__API_PORT__", "__ASSETS_DIR__", "__NEXT_PORT__"} {
		if strings.Contains(text, placeholder) {
			t.Fatalf("rendered nginx config still has %s", placeholder)
		}
	}
	if !strings.Contains(text, "listen 0.0.0.0:"+s.webPort) || !strings.Contains(text, "server 127.0.0.1:"+s.apiPort) {
		t.Fatalf("rendered nginx config ports mismatch:\n%s", text)
	}
	env := readEnvSnapshot(t, s.l)
	if env["app_host"] != "127.0.0.1" || env["app_port"] != s.apiPort ||
		env["code_source"] != "baseline" || env["code_root"] != s.l.appRoot ||
		env["overlay"] != "" || env["web_dir"] != s.l.webDir || env["runtime"] != "6" {
		t.Fatalf("baseline env = %v", env)
	}
	code := stopProcess(t, cmd)
	if code != 143 {
		t.Fatalf("graceful stop exit=%d output=%s", code, buf.String())
	}
	if _, err := os.Stat(filepath.Join(s.l.stateDir, "last-exit.json")); !os.IsNotExist(err) {
		t.Fatalf("graceful stop wrote last-exit.json: %v", err)
	}
}

func TestImageOverlayStartsAndExportsEnv(t *testing.T) {
	s := newSupervision(t)
	vdir := writeOverlay(t, s.l, "1.0.0", overlayOptions{requiresRuntime: 6})
	linkOverlay(t, s.l, "current", vdir)
	cmd, buf := s.start(t)
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()
	waitForHealth(t, s.frontURL("/api/v1/health"), 8*time.Second)
	env := readEnvSnapshot(t, s.l)
	resolved, _ := filepath.EvalSymlinks(vdir)
	if env["code_source"] != "overlay" || env["code_root"] != resolved ||
		env["overlay"] != "1.0.0" || env["binary"] != filepath.Join(resolved, "movieclaw") {
		t.Fatalf("overlay env = %v", env)
	}
	_ = stopProcess(t, cmd)
	_ = buf
}

func TestImageHealthRequiresSpecHashAndVersion(t *testing.T) {
	s := newSupervision(t)
	s.with("M6_API_MODE", "bad-health")
	s.with("MOVIECLAW_API_STARTUP_TIMEOUT_SECONDS", "2")
	cmd, buf := s.start(t)
	code := waitExit(t, cmd, 10*time.Second)
	if code != 124 {
		t.Fatalf("exit=%d output=%s", code, buf.String())
	}
	if !strings.Contains(buf.String(), "等待 后端 就绪超过 2s") {
		t.Fatalf("missing timeout log: %s", buf.String())
	}
	record := readLastExit(t, s.l)
	if record["reason"] != "startup_failure" || record["exit_code"].(float64) != 124 {
		t.Fatalf("last-exit = %v", record)
	}
}

func TestImageAPIExitBeforeReady(t *testing.T) {
	s := newSupervision(t)
	s.with("M6_API_MODE", "exit")
	s.with("M6_API_EXIT_CODE", "17")
	cmd, buf := s.start(t)
	code := waitExit(t, cmd, 10*time.Second)
	if code != 17 {
		t.Fatalf("exit=%d output=%s", code, buf.String())
	}
	if !strings.Contains(buf.String(), "后端 在就绪前退出（exit=17）") {
		t.Fatalf("missing startup log: %s", buf.String())
	}
	record := readLastExit(t, s.l)
	if record["reason"] != "startup_failure" || record["exit_code"].(float64) != 17 {
		t.Fatalf("last-exit = %v", record)
	}
}

func TestImageOverlayBadFallbackAndBaselineClearsMarks(t *testing.T) {
	s := newSupervision(t)
	vdir := writeOverlay(t, s.l, "1.0.0", overlayOptions{requiresRuntime: 6})
	linkOverlay(t, s.l, "current", vdir)
	s.with("M6_API_MODE", "exit")
	s.with("M6_API_EXIT_CODE", "3")
	cmd, buf := s.start(t)
	code := waitExit(t, cmd, 15*time.Second)
	output := buf.String()
	if code != 3 {
		t.Fatalf("exit=%d output=%s", code, output)
	}
	if !strings.Contains(output, "标记为坏版本并回落") || !strings.Contains(output, "清除之前的坏版本标记") {
		t.Fatalf("missing fallback logs:\n%s", output)
	}
	entries, _ := os.ReadDir(s.l.stateDir)
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "bad-") || strings.HasPrefix(entry.Name(), "failures-") {
			t.Fatalf("stale marker left after baseline failure: %s", entry.Name())
		}
	}
	if out := runResolve(t, s.l); out["source"] != "overlay" || out["version"] != "1.0.0" {
		t.Fatalf("resolve after baseline failure = %v", out)
	}
}

func TestImageRestartCodeBeforeReadyIsStartupFailure(t *testing.T) {
	s := newSupervision(t)
	s.with("M6_API_MODE", "restart-once")
	cmd, buf := s.start(t)
	code := waitExit(t, cmd, 10*time.Second)
	if code != 42 {
		t.Fatalf("exit=%d output=%s", code, buf.String())
	}
	if !strings.Contains(buf.String(), "启动阶段失败（exit=42）") {
		t.Fatalf("missing startup failure log: %s", buf.String())
	}
	record := readLastExit(t, s.l)
	if record["reason"] != "startup_failure" || record["exit_code"].(float64) != 42 {
		t.Fatalf("last-exit = %v", record)
	}
}

func TestImageOverlayStartup42MarksBadAndFallsBack(t *testing.T) {
	s := newSupervision(t)
	vdir := writeOverlay(t, s.l, "1.0.0", overlayOptions{requiresRuntime: 6})
	linkOverlay(t, s.l, "current", vdir)
	s.with("M6_API_MODE", "restart-twice")
	s.with("M6_API_STATE_FILE", filepath.Join(s.l.root, "restart-state"))
	cmd, buf := s.start(t)
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()
	waitForHealth(t, s.frontURL("/api/v1/health"), 10*time.Second)
	if _, err := os.Stat(filepath.Join(s.l.stateDir, "bad-1.0.0")); err != nil {
		t.Fatalf("bad marker missing: %v", err)
	}
	if !strings.Contains(buf.String(), "标记为坏版本并回落") {
		t.Fatalf("missing fallback log: %s", buf.String())
	}
	env := readEnvSnapshot(t, s.l)
	if env["code_source"] != "baseline" {
		t.Fatalf("should fall back to baseline: %v", env)
	}
	_ = stopProcess(t, cmd)
}

func TestImageRestart42KeepsNginxAndSource(t *testing.T) {
	s := newSupervision(t)
	vdir := writeOverlay(t, s.l, "1.0.0", overlayOptions{requiresRuntime: 6})
	linkOverlay(t, s.l, "current", vdir)
	s.with("M6_API_MODE", "restart-after-ready-once")
	s.with("M6_API_RESTART_EXIT_CODE", "42")
	s.with("M6_API_RESTART_DELAY_MS", "1200")
	cmd, buf := s.start(t)
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()
	waitForHealth(t, s.frontURL("/api/v1/health"), 8*time.Second)
	pidPath := filepath.Join(s.nginxRun, "nginx.conf.pid")
	firstPID, _ := os.ReadFile(pidPath)
	waitForCount(t, filepath.Join(s.l.root, "api-start-count"), 2, 10*time.Second)
	waitForHealth(t, s.frontURL("/api/v1/health"), 8*time.Second)
	secondPID, _ := os.ReadFile(pidPath)
	if string(firstPID) != string(secondPID) || len(firstPID) == 0 {
		t.Fatalf("nginx restarted on 42: %q -> %q", firstPID, secondPID)
	}
	if !strings.Contains(buf.String(), "后端请求重启（exit=42）") {
		t.Fatalf("missing 42 log: %s", buf.String())
	}
	env := readEnvSnapshot(t, s.l)
	if env["code_source"] != "overlay" || env["overlay"] != "1.0.0" {
		t.Fatalf("42 changed source: %v", env)
	}
	if _, err := os.Stat(filepath.Join(s.l.stateDir, "last-exit.json")); !os.IsNotExist(err) {
		t.Fatalf("successful 42 wrote last-exit: %v", err)
	}
	_ = stopProcess(t, cmd)
}

func TestImageRestart42FailureEscalatesToFullRestart(t *testing.T) {
	s := newSupervision(t)
	s.with("M6_API_MODE", "restart-then-fail")
	s.with("M6_API_RESTART_DELAY_MS", "1800")
	cmd, buf := s.start(t)
	code := waitExit(t, cmd, 15*time.Second)
	output := buf.String()
	if code != 17 {
		t.Fatalf("exit=%d output=%s", code, output)
	}
	if !strings.Contains(output, "服务重启后未能就绪，升级为完整重启") {
		t.Fatalf("missing escalation log:\n%s", output)
	}
	record := readLastExit(t, s.l)
	if record["reason"] != "startup_failure" || record["exit_code"].(float64) != 17 ||
		!strings.Contains(record["detail"].(string), "设置页重启后应用未能重新就绪") {
		t.Fatalf("last-exit = %v", record)
	}
}

func TestImageRestart43ResolvesNewOverlayAndPort(t *testing.T) {
	s := newSupervision(t)
	s.with("M6_API_MODE", "restart-after-ready-once")
	s.with("M6_API_RESTART_EXIT_CODE", "43")
	s.with("M6_API_RESTART_DELAY_MS", "1800")
	cmd, buf := s.start(t)
	defer func() {
		if cmd.ProcessState == nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	}()
	waitForHealth(t, s.frontURL("/api/v1/health"), 8*time.Second)
	vdir := writeOverlay(t, s.l, "2.0.0", overlayOptions{requiresRuntime: 6})
	linkOverlay(t, s.l, "current", vdir)
	newPort := freePort(t)
	portFile := filepath.Join(s.l.dataDir, "config", "web-port")
	if err := os.MkdirAll(filepath.Dir(portFile), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(portFile, []byte(newPort+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	waitForCount(t, filepath.Join(s.l.root, "api-start-count"), 2, 12*time.Second)
	waitForHealth(t, s.frontURLAt(newPort, "/api/v1/health"), 10*time.Second)
	env := readEnvSnapshot(t, s.l)
	resolved, _ := filepath.EvalSymlinks(vdir)
	if env["code_source"] != "overlay" || env["overlay"] != "2.0.0" || env["code_root"] != resolved {
		t.Fatalf("43 did not resolve new overlay: %v", env)
	}
	if !strings.Contains(buf.String(), "前门已切换到新的对外端口 "+newPort) {
		t.Fatalf("missing port switch log: %s", buf.String())
	}
	if _, err := os.Stat(filepath.Join(s.l.stateDir, "last-exit.json")); !os.IsNotExist(err) {
		t.Fatalf("successful 43 wrote last-exit: %v", err)
	}
	_ = stopProcess(t, cmd)
}

func TestImageWatchdogUnhealthyExitsContainer(t *testing.T) {
	s := newSupervision(t)
	s.with("M6_API_FAIL_AFTER_MS", "2500")
	cmd, buf := s.start(t)
	code := waitExit(t, cmd, 15*time.Second)
	output := buf.String()
	if code != 1 {
		t.Fatalf("exit=%d output=%s", code, output)
	}
	if !strings.Contains(output, "完整健康链路连续失败") || !strings.Contains(output, "后端直连亦失败") {
		t.Fatalf("missing watchdog log:\n%s", output)
	}
	record := readLastExit(t, s.l)
	if record["reason"] != "watchdog_unhealthy" {
		t.Fatalf("last-exit = %v", record)
	}
}

func TestImageNginxExitStopsContainer(t *testing.T) {
	s := newSupervision(t)
	cmd, buf := s.start(t)
	waitForHealth(t, s.frontURL("/api/v1/health"), 8*time.Second)
	waitForOutput(t, buf, "运行期健康看门狗已启动", 5*time.Second)
	pidPath := filepath.Join(s.nginxRun, "nginx.conf.pid")
	waitFor(t, 3*time.Second, "nginx pid file", func() bool {
		_, err := os.Stat(pidPath)
		return err == nil
	})
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		t.Fatal(err)
	}
	pid, _ := strconv.Atoi(strings.TrimSpace(string(raw)))
	if pid <= 0 {
		t.Fatalf("bad nginx pid %q", raw)
	}
	if err := syscall.Kill(pid, syscall.SIGKILL); err != nil {
		t.Fatal(err)
	}
	code := waitExit(t, cmd, 10*time.Second)
	if code != 137 {
		t.Fatalf("exit=%d output=%s", code, buf.String())
	}
	if !strings.Contains(buf.String(), "nginx 前门退出") {
		t.Fatalf("missing nginx crash log: %s", buf.String())
	}
	record := readLastExit(t, s.l)
	if record["reason"] != "nginx_crash" {
		t.Fatalf("last-exit = %v", record)
	}
}

// ---------------------------------------------------------------------------
// nginx template contract (Go replacement for Python route checks)
// ---------------------------------------------------------------------------

func TestImageNginxTemplateContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join(repoRoot(t), "docker", "nginx.conf.template"))
	if err != nil {
		t.Fatal(err)
	}
	text := string(raw)
	for _, token := range []string{"__WEB_PORT__", "__API_PORT__", "__ASSETS_DIR__"} {
		if !strings.Contains(text, token) {
			t.Fatalf("nginx template missing placeholder %s", token)
		}
	}
	for _, forbidden := range []string{"__NEXT_PORT__", "movieclaw_web", "127.0.0.1:3001"} {
		if strings.Contains(text, forbidden) {
			t.Fatalf("nginx template still contains Next assumption %s", forbidden)
		}
	}
	for _, ns := range []string{
		"system", "users", "userviews", "useritems", "userplayeditems",
		"userfavoriteitems", "items", "persons", "livestreams", "videos",
		"shows", "playingitems", "branding", "quickconnect", "plugins",
		"packages", "mediasegments", "displaypreferences", "emby",
	} {
		if !strings.Contains(text, ns) {
			t.Fatalf("nginx template missing Jellyfin namespace %s", ns)
		}
	}
	for _, location := range []string{"^/search/hints", "^/sessions", "^/library/"} {
		if !strings.Contains(text, location) {
			t.Fatalf("nginx template missing subpath location %s", location)
		}
	}
	ws := regexp.MustCompile(`(?s)location\s*=\s*/api/v1/transcode-worker/ws\s*\{(.*?)\n\s*\}`)
	match := ws.FindStringSubmatch(text)
	if len(match) < 2 {
		t.Fatal("nginx template missing transcode-worker websocket location")
	}
	for _, directive := range []string{
		"proxy_http_version 1.1;",
		"proxy_set_header Upgrade $http_upgrade;",
		"proxy_set_header Connection $movieclaw_connection_upgrade;",
		"proxy_set_header Host $http_host;",
		"proxy_set_header X-Real-IP $remote_addr;",
		"proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;",
		"proxy_set_header X-Forwarded-Proto $movieclaw_forwarded_proto;",
		"proxy_set_header X-Forwarded-Host $movieclaw_forwarded_host;",
	} {
		if !strings.Contains(match[1], directive) {
			t.Fatalf("websocket location missing %s", directive)
		}
	}
	if !strings.Contains(text, "location ~* ^/mcp(/|$)") {
		t.Fatal("nginx template missing /mcp location")
	}
}
