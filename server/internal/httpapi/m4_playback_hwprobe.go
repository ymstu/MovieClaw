package httpapi

import (
	"bytes"
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/procgroup"
)

type hwMessage struct {
	Key    string
	Params map[string]any
}

func hwRef(key string, params ...map[string]any) hwMessage {
	msg := hwMessage{Key: key}
	if len(params) > 0 && params[0] != nil {
		msg.Params = params[0]
	}
	return msg
}

func renderHWMessage(locale string, msg hwMessage) string {
	params := map[string]any{}
	for k, v := range msg.Params {
		if nested, ok := v.(hwMessage); ok {
			params[k] = renderHWMessage(locale, nested)
		} else {
			params[k] = v
		}
	}
	return i18n.T(locale, msg.Key, params)
}

type hwBackendStatus struct {
	Name      string
	Label     hwMessage
	Available bool
	Detail    hwMessage
	Remote    bool
}

type hwBackendSpec struct {
	Name      string
	Encoder   string
	ForcedIDR []string
	Filters   []string
}

var hwBackends = []hwBackendSpec{
	{
		Name: "vaapi", Encoder: "h264_vaapi",
		Filters: []string{"-vaapi_device", "/dev/dri/renderD128", "-vf", "format=nv12,hwupload"},
	},
	{
		Name: "qsv", Encoder: "h264_qsv", ForcedIDR: []string{"-forced_idr", "1"},
		Filters: []string{"-init_hw_device", "qsv=hw", "-filter_hw_device", "hw", "-vf", "format=nv12,hwupload=extra_hw_frames=64"},
	},
	{
		Name: "nvenc", Encoder: "h264_nvenc", ForcedIDR: []string{"-forced-idr", "1"},
		Filters: []string{"-vf", "format=yuv420p"},
	},
	{
		Name: "videotoolbox", Encoder: "h264_videotoolbox",
		Filters: []string{"-vf", "format=nv12"},
	},
}

var hwBackendLabels = map[string]string{
	"vaapi":        "player.hw.backend.vaapi",
	"qsv":          "player.hw.backend.qsv",
	"nvenc":        "player.hw.backend.nvenc",
	"videotoolbox": "player.hw.backend.videotoolbox",
}

const (
	hwProbeSource  = "testsrc2=size=320x240:rate=25:duration=1"
	hwProbeTimeout = 20 * time.Second
)

func (a *App) probePlaybackHardware(force bool) []hwBackendStatus {
	a.hwProbeMu.Lock()
	defer a.hwProbeMu.Unlock()
	if a.hwProbeCached && !force {
		return a.hwProbeCache
	}
	statuses := probeHWBackends()
	a.hwProbeCache = statuses
	a.hwProbeCached = true
	return statuses
}

func probeHWBackends() []hwBackendStatus {
	statuses := make([]hwBackendStatus, 0, len(hwBackends))
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		for _, spec := range hwBackends {
			statuses = append(statuses, hwBackendStatus{
				Name: spec.Name, Label: hwRef(hwBackendLabels[spec.Name]),
				Available: false, Detail: hwRef("player.hw.noFfmpeg"),
			})
		}
		return statuses
	}
	encoders := hwListEncoders()
	for _, spec := range hwBackends {
		statuses = append(statuses, hwProbeOne(spec, encoders))
	}
	return statuses
}

func hwProbeOne(spec hwBackendSpec, encoders map[string]bool) hwBackendStatus {
	label := hwRef(hwBackendLabels[spec.Name])
	status := func(available bool, detail hwMessage) hwBackendStatus {
		return hwBackendStatus{Name: spec.Name, Label: label, Available: available, Detail: detail}
	}
	if !encoders[spec.Encoder] {
		hintKey := "player.hw.buildHint"
		if spec.Name == "videotoolbox" {
			hintKey = "player.hw.macOnly"
		}
		return status(false, hwRef("player.hw.missingEncoder", map[string]any{
			"encoder": spec.Encoder,
			"hint":    hwRef(hintKey),
		}))
	}
	if problem, bad := hwDeviceProblem(spec.Name); bad {
		return status(false, problem)
	}
	if spec.Name == "vaapi" {
		lowPowerArgs := []string{"-low_power", "1", "-profile:v", "high", "-b:v", "0", "-maxrate", "8M", "-bufsize", "16M"}
		if proc := hwRunProbe(spec.Encoder, spec.Filters, lowPowerArgs); proc != nil && proc.returncode == 0 {
			return status(true, hwRef("player.hw.verifiedLowPower"))
		}
	}
	proc := hwRunProbe(spec.Encoder, spec.Filters, spec.ForcedIDR)
	if proc == nil {
		return status(false, hwRef("player.hw.probeTimeout"))
	}
	if proc.returncode == 0 {
		return status(true, hwRef("player.hw.verified"))
	}
	return status(false, hwExplainProbeFailure(proc.stderr))
}

type hwProbeResult struct {
	returncode int
	stderr     string
}

func hwRunProbe(encoder string, filters, encoderArgs []string) *hwProbeResult {
	ctx, cancel := context.WithTimeout(context.Background(), hwProbeTimeout)
	defer cancel()
	args := []string{"-hide_banner", "-v", "error", "-f", "lavfi", "-i", hwProbeSource}
	args = append(args, filters...)
	args = append(args, "-c:v", encoder)
	args = append(args, encoderArgs...)
	args = append(args, "-f", "null", "-")
	cmd := procgroup.CommandContext(ctx, "ffmpeg", args...)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := procgroup.Run(cmd)
	if ctx.Err() == context.DeadlineExceeded {
		return nil
	}
	if err != nil {
		if _, ok := err.(*exec.ExitError); !ok {
			return nil
		}
	}
	return &hwProbeResult{returncode: cmd.ProcessState.ExitCode(), stderr: stderr.String()}
}

func hwExplainProbeFailure(stderr string) hwMessage {
	lowered := strings.ToLower(stderr)
	if strings.Contains(lowered, "permission denied") {
		return hwRef("player.hw.driverPermission")
	}
	if strings.Contains(lowered, "no such file or directory") || strings.Contains(lowered, "cannot open") {
		return hwRef("player.hw.driverCannotOpen")
	}
	if strings.Contains(lowered, "not supported") || strings.Contains(lowered, "unsupported") {
		return hwRef("player.hw.driverUnsupported")
	}
	if strings.Contains(lowered, "failed to initialise") || strings.Contains(lowered, "failed to initialize") {
		return hwRef("player.hw.driverInitFailed")
	}
	summary := strings.Join(strings.Fields(stderr), " ")
	summary = truncateRunes(summary, 200)
	var summaryArg any = summary
	if summary == "" {
		summaryArg = hwRef("player.hw.noReason")
	}
	return hwRef("player.hw.probeFailed", map[string]any{"summary": summaryArg})
}

func hwListEncoders() map[string]bool {
	ctx, cancel := context.WithTimeout(context.Background(), hwProbeTimeout)
	defer cancel()
	cmd := procgroup.CommandContext(ctx, "ffmpeg", "-hide_banner", "-loglevel", "error", "-encoders")
	var stdout bytes.Buffer
	cmd.Stdout = &stdout
	if err := procgroup.Run(cmd); err != nil {
		if ctx.Err() == context.DeadlineExceeded {
			return map[string]bool{}
		}
		if _, ok := err.(*exec.ExitError); !ok {
			return map[string]bool{}
		}
		if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 0 {
			return map[string]bool{}
		}
	}
	names := map[string]bool{}
	for _, line := range strings.Split(stdout.String(), "\n") {
		parts := strings.Fields(line)
		if len(parts) >= 2 && len(parts[0]) == 6 {
			names[parts[1]] = true
		}
	}
	return names
}

func hwDeviceProblem(name string) (hwMessage, bool) {
	if name == "videotoolbox" {
		return hwMessage{}, false
	}
	if name == "nvenc" {
		if _, err := os.Stat("/dev/nvidia0"); err != nil {
			if _, err2 := os.Stat("/dev/nvidiactl"); err2 != nil {
				return hwRef("player.hw.noNvidia"), true
			}
		}
		return hwMessage{}, false
	}
	entries, err := os.ReadDir("/dev/dri")
	if err != nil {
		return hwRef("player.hw.noDri"), true
	}
	var nodes []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "renderD") {
			nodes = append(nodes, filepath.Join("/dev/dri", e.Name()))
		}
	}
	sort.Strings(nodes)
	if len(nodes) == 0 {
		return hwRef("player.hw.noRenderNode"), true
	}
	accessible := false
	for _, node := range nodes {
		f, err := os.OpenFile(node, os.O_RDWR, 0)
		if err == nil {
			_ = f.Close()
			accessible = true
			break
		}
	}
	if accessible {
		return hwMessage{}, false
	}
	var hint any = ""
	if gid, ok := hwNodeGID(nodes[0]); ok {
		hint = hwRef("player.hw.gidHint", map[string]any{"gid": gid})
	}
	return hwRef("player.hw.noPermission", map[string]any{"node": nodes[0], "hint": hint}), true
}

func hwNodeGID(path string) (uint32, bool) {
	info, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := info.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return st.Gid, true
}

func hwAvailableNames(statuses []hwBackendStatus) []string {
	names := make([]string, 0, len(statuses))
	for _, s := range statuses {
		if s.Available {
			names = append(names, s.Name)
		}
	}
	return names
}

func hwStatusView(locale string, s hwBackendStatus) map[string]any {
	return map[string]any{
		"name":      s.Name,
		"label":     renderHWMessage(locale, s.Label),
		"available": s.Available,
		"detail":    renderHWMessage(locale, s.Detail),
		"remote":    s.Remote,
	}
}

func hwProbeView(locale string, statuses []hwBackendStatus) map[string]any {
	backends := make([]map[string]any, 0, len(statuses))
	available := false
	for _, s := range statuses {
		backends = append(backends, hwStatusView(locale, s))
		if s.Available {
			available = true
		}
	}
	return map[string]any{"backends": backends, "hardware_available": available}
}
