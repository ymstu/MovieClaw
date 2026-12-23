package httpapi

import (
	"fmt"
	"runtime"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

func runtimeNumCPU() int {
	if n := runtime.NumCPU(); n > 0 {
		return n
	}
	return 4
}

// playback execution backend selection and adaptive helpers.

func (a *App) availableLocalBackends() []string {
	statuses := a.probePlaybackHardware(false)
	names := []string{}
	for _, st := range statuses {
		if st.Available {
			names = append(names, st.Name)
		}
	}
	return names
}

func (r *workerRegistry) remoteBackendsAvailable(segmentType string, disc bool, strict bool) []string {
	if r == nil {
		return nil
	}
	if r.enabled != nil && !r.enabled() {
		return nil
	}
	out := []string{}
	for _, b := range remoteBackendsPriority {
		if r.hasCapableWorker(b, segmentType, disc, strict) {
			out = append(out, b)
		}
	}
	return out
}

func (r *workerRegistry) anyWorkerCanRunPlan(plan *sessionPlan, backend, segmentType string, disc bool) bool {
	if r == nil || plan == nil {
		return false
	}
	if r.enabled != nil && !r.enabled() {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	for _, c := range r.workers {
		if !containsStr(c.Caps.Backends, backend) || !c.fresh(now) || !containsStr(c.Caps.SegmentTypes, segmentType) {
			continue
		}
		if disc && !c.Caps.DiscSources {
			continue
		}
		if effectiveHWBackend(plan, backend, videoCapsFromWorker(&c.Caps)) != "" {
			return true
		}
	}
	return false
}

func tonemapReadsDolbyVision(backendName string) bool {
	def, ok := hwBackendDefs[backendName]
	if !ok {
		return false
	}
	expr := def.TonemapFilter
	if expr == "" {
		expr = def.OptionalTonemap
	}
	name := strings.SplitN(expr, "=", 2)[0]
	return name != "" && doviAwareTonemaps[name]
}

func tonemapIgnoresDolbyVision(backendName string) bool {
	def, ok := hwBackendDefs[backendName]
	if !ok {
		return false
	}
	expr := def.TonemapFilter
	if expr == "" {
		expr = def.OptionalTonemap
	}
	name := strings.SplitN(expr, "=", 2)[0]
	return name != "" && !doviAwareTonemaps[name]
}

type execBackendSelection struct {
	Backend   string
	UseRemote bool
}

func (a *App) selectExecutionBackend(plan *sessionPlan, local, available []string, remoteVideoAvailable, disc bool) execBackendSelection {
	if plan == nil || plan.Tier != 3 || plan.VideoAction != "transcode" {
		return execBackendSelection{}
	}
	segmentType := segmentTypeForPlan(plan)
	remoteOnline := []string{}
	for _, b := range remoteBackendsPriority {
		if !remoteVideoAvailable || !containsStr(available, b) {
			continue
		}
		if a.workers != nil && a.workers.anyWorkerCanRunPlan(plan, b, segmentType, disc) {
			remoteOnline = append(remoteOnline, b)
		}
	}
	usable := []string{}
	for _, b := range local {
		if effectiveHWBackend(plan, b, nil) != "" {
			usable = append(usable, b)
		}
	}
	if plan.DolbyVision == "apply" && len(remoteOnline) > 0 {
		filtered := []string{}
		for _, b := range usable {
			if tonemapReadsDolbyVision(b) {
				filtered = append(filtered, b)
			}
		}
		usable = filtered
	}
	if len(usable) > 0 {
		return execBackendSelection{Backend: usable[0]}
	}
	if len(remoteOnline) > 0 {
		return execBackendSelection{Backend: remoteOnline[0], UseRemote: true}
	}
	return execBackendSelection{}
}

func (a *App) backendOutputsHEVC(backend string, remote bool) bool {
	if backend == "" {
		return false
	}
	def, ok := hwBackendDefs[backend]
	if !ok || def.HevcEncoder == "" {
		return false
	}
	if remote {
		return a.workers != nil && a.workers.workersHaveEncoder(def.HevcEncoder, backend)
	}
	encoders := hwListEncoders()
	return encoders[def.HevcEncoder]
}

func capabilityHevcTranscodeSupported(cap map[string]any, height int) bool {
	if v, _ := cap["hevc_transcode"].(bool); !v {
		return false
	}
	vids, ok := cap["video"].([]any)
	if !ok {
		return false
	}
	for _, item := range vids {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if strings.EqualFold(stringVal(m["codec"]), "hevc") || strings.EqualFold(stringVal(m["codec"]), "h265") {
			mh, ok := jsonArgInt64(m, "max_height")
			if !ok || mh <= 0 {
				mh = 2160
			}
			return height <= int(mh)
		}
	}
	return false
}

func (a *App) preferHevcOutput(decision playbackDecisionView, cap map[string]any, backend string, remote bool) playbackDecisionView {
	if backend == "" || decision.Tier != 3 || decision.Video.Action != "transcode" {
		return decision
	}
	height := 0
	if decision.Video.Height != nil {
		height = *decision.Video.Height
	}
	if strings.HasSuffix(decision.Container, "-ts") || !capabilityHevcTranscodeSupported(cap, height) {
		return decision
	}
	if !a.backendOutputsHEVC(backend, remote) {
		return decision
	}
	codec := "hevc"
	decision.Video.Codec = &codec
	return decision
}

const (
	downlinkSafety  = 0.8
	keepHeightRatio = 0.75
	minCapBps       = 400000
	capStepBps      = 250000
)

var ladderBps = map[int]int64{2160: 16000000, 1440: 10000000, 1080: 6000000, 720: 3000000, 480: 1500000}
var hevcLadderBps = map[int]int64{2160: 10000000, 1440: 7000000, 1080: 4000000, 720: 2000000, 480: 1000000}

func sortedLadderHeights(rates map[int]int64) []int {
	out := []int{480, 720, 1080, 1440, 2160}
	_ = rates
	return out
}

func quantizeCapBps(cap int64) int64 {
	q := (cap / capStepBps) * capStepBps
	if q < minCapBps {
		q = minCapBps
	}
	return q
}

func adaptToDownlink(decision playbackDecisionView, downlinkBps *int64, locale string) playbackDecisionView {
	if downlinkBps == nil || *downlinkBps <= 0 || decision.Video.Action != "transcode" {
		return decision
	}
	budget := int64(float64(*downlinkBps) * downlinkSafety)
	rates := ladderBps
	if strings.EqualFold(derefStr(decision.Video.Codec), "hevc") || strings.EqualFold(derefStr(decision.Video.Codec), "h265") {
		rates = hevcLadderBps
	}
	steps := sortedLadderHeights(rates)
	targetHeight := 0
	height := 0
	if decision.Video.Height != nil {
		targetHeight = *decision.Video.Height
		height = targetHeight
	}
	ladder := rates[1080]
	if targetHeight > 0 {
		top := steps[len(steps)-1]
		for _, h := range steps {
			if targetHeight <= h {
				top = h
				break
			}
		}
		if budget >= int64(float64(rates[top])*keepHeightRatio) {
			height = targetHeight
			ladder = rates[top]
		} else {
			lower := []int{}
			for _, h := range steps {
				if h < top && rates[h] <= budget {
					lower = append(lower, h)
				}
			}
			if len(lower) > 0 {
				height = lower[len(lower)-1]
			} else {
				height = steps[0]
			}
			ladder = rates[height]
		}
	}
	minRate := ladder
	if budget < minRate {
		minRate = budget
	}
	capBps := quantizeCapBps(minRate)
	if capBps >= ladder && height == targetHeight {
		return decision
	}
	mbps := float64(*downlinkBps) / 1000000
	quality := ""
	if height != targetHeight {
		quality = fmt.Sprintf("，降低分辨率至 %dp", height)
	}
	note := fmt.Sprintf("实测下行 %.1f Mbps，码率上限 %.2f Mbps%s", mbps, float64(capBps)/1000000, quality)
	decision.Video.Height = &height
	decision.Video.BitrateCapBps = float64(capBps)
	if strings.TrimSpace(decision.Reason) == "" {
		decision.Reason = "按线路带宽收紧转码：" + note
	} else {
		decision.Reason = decision.Reason + "；" + note
	}
	_ = locale
	return decision
}

func dolbyVisionCaveatFor(decision playbackDecisionView, file *streamFile, hwUsed string, useRemote bool, locale string) string {
	if decision.Video.Action != "transcode" {
		return ""
	}
	if file == nil || file.DVProfile == nil || *file.DVProfile < 5 {
		return ""
	}
	if useRemote || hwUsed == "" || !tonemapIgnoresDolbyVision(hwUsed) {
		return ""
	}
	label := i18n.T(locale, "player.hw.backend."+hwUsed, nil)
	if label == "" || label == "player.hw.backend."+hwUsed {
		label = hwUsed
	}
	return i18n.T(locale, "player.plan.dvP5Caveat", map[string]any{"backend": label})
}
