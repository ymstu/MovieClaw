package httpapi

import (
	"fmt"
	"sort"
	"strconv"
	"strings"
)

const (
	segmentSecondsConst      = 4
	copyHLSTimeConst         = 0.001
	maxGOPFramesConst        = segmentSecondsConst * 60
	readRateTranscodeConst   = 1.5
	readRateCopyConst        = 4.0
	readRateBurstSeconds     = 60
	remoteIOTimeoutUs        = 30000000
	remoteReconnectDelayMaxS = 15
	progressiveFragmentUs    = 500000
	progressiveStreamName    = "stream.mp4"
	livePlaylistName         = "live.m3u8"
	indexPlaylistName        = "index.m3u8"
	initName                 = "init.mp4"
)

const (
	softwareTonemapExact = "tonemapx=tonemap=bt2390:desat=0:p=bt709:t=bt709:m=bt709:format=yuv420p"
	nvencTonemap         = "tonemap_cuda=tonemap=bt2390:desat=0:p=bt709:t=bt709:m=bt709:format=yuv420p"
	vaapiTonemap         = "tonemap_vaapi=format=nv12:t=bt709:m=bt709:p=bt709"
	videotoolboxTonemap  = "tonemap_videotoolbox=tonemap=bt2390:desat=0:p=bt709:t=bt709:m=bt709:format=nv12"
	qsvTonemap           = "vpp_qsv=tonemap=1:format=nv12:out_color_transfer=bt709:out_color_matrix=bt709:out_color_primaries=bt709"
	bt709FrameTags       = "setparams=colorspace=bt709:color_primaries=bt709:color_trc=bt709"
	downmixPan           = "pan=stereo|FL=0.5*FC+0.707*FL+0.707*BL|FR=0.5*FC+0.707*FR+0.707*BR"
)

var doviAwareTonemaps = map[string]bool{
	"tonemapx": true, "tonemap_videotoolbox": true, "tonemap_cuda": true, "tonemap_opencl": true,
}

type videoCaps struct {
	HWDecoders  map[string]bool
	Filters     map[string]bool
	ReadOptions map[string]bool
}

func videoCapsFromWorker(c *workerCapabilities) *videoCaps {
	if c == nil {
		return nil
	}
	out := &videoCaps{HWDecoders: map[string]bool{}, Filters: map[string]bool{}, ReadOptions: map[string]bool{}}
	for _, s := range c.HWDecoders {
		out.HWDecoders[s] = true
	}
	for _, s := range c.Filters {
		out.Filters[s] = true
	}
	for _, s := range c.ReadOptions {
		out.ReadOptions[s] = true
	}
	return out
}

type hwBackendDef struct {
	Name                string
	Encoder             string
	HevcEncoder         string
	Hwaccel             string
	HwaccelOutputFormat string
	ScaleFilter         string
	TonemapFilter       string
	ScaleFormat         string
	ScaleRange          string
	Device              string
	SwFramesOK          bool
	ForcedIDR           []string
	OptionalTonemap     string
}

var hwBackendDefs = map[string]hwBackendDef{
	"vaapi": {
		Name: "vaapi", Encoder: "h264_vaapi", HevcEncoder: "hevc_vaapi",
		Hwaccel: "vaapi", HwaccelOutputFormat: "vaapi", ScaleFilter: "scale_vaapi",
		ScaleFormat: "nv12", ScaleRange: "tv", Device: "/dev/dri/renderD128",
		SwFramesOK: false, OptionalTonemap: vaapiTonemap,
	},
	"qsv": {
		Name: "qsv", Encoder: "h264_qsv", HevcEncoder: "hevc_qsv",
		Hwaccel: "qsv", HwaccelOutputFormat: "qsv", ScaleFilter: "scale_qsv",
		TonemapFilter: qsvTonemap, ScaleFormat: "nv12", SwFramesOK: false,
		ForcedIDR: []string{"-forced_idr", "1"},
	},
	"nvenc": {
		Name: "nvenc", Encoder: "h264_nvenc", HevcEncoder: "hevc_nvenc",
		Hwaccel: "cuda", HwaccelOutputFormat: "cuda", ScaleFilter: "scale_cuda",
		ScaleFormat: "yuv420p", SwFramesOK: true,
		ForcedIDR: []string{"-forced-idr", "1"}, OptionalTonemap: nvencTonemap,
	},
	"videotoolbox": {
		Name: "videotoolbox", Encoder: "h264_videotoolbox", HevcEncoder: "hevc_videotoolbox",
		Hwaccel: "videotoolbox", HwaccelOutputFormat: "videotoolbox_vld",
		SwFramesOK: true,
	},
}

var remoteBackendsPriority = []string{"videotoolbox", "nvenc"}

const (
	vtModeNone           = ""
	vtModeGPU            = "gpu"
	vtModeSoftwareDecode = "software_decode"
)

func segmentTypeForPlan(plan *sessionPlan) string {
	if plan != nil && plan.isTS() {
		return "mpegts"
	}
	return "fmp4"
}

func colorConvertFilter(plan *sessionPlan) string {
	if plan == nil || plan.ToneMap {
		return ""
	}
	if plan.SourceColor == "BT.2020" {
		return "colorspace=ispace=bt2020ncl:iprimaries=bt2020:itrc=bt2020-10:all=bt709:format=yuv420p"
	}
	return ""
}

func planOutputsBT709(plan *sessionPlan) bool {
	if plan == nil {
		return false
	}
	return plan.ToneMap || plan.SourceColor == "BT.709" || colorConvertFilter(plan) != ""
}

func nativeTonemapFilter(backend *hwBackendDef, caps *videoCaps) string {
	if backend == nil {
		return ""
	}
	if caps == nil {
		return backend.TonemapFilter
	}
	expr := backend.OptionalTonemap
	if expr == "" {
		expr = backend.TonemapFilter
	}
	if expr == "" {
		return ""
	}
	name := strings.SplitN(expr, "=", 2)[0]
	if caps.Filters[name] {
		return expr
	}
	return ""
}

func needsSoftwareFilters(plan *sessionPlan, backend *hwBackendDef, burn bool, caps *videoCaps) bool {
	if burn {
		return true
	}
	if plan.ToneMap && nativeTonemapFilter(backend, caps) == "" {
		return true
	}
	if colorConvertFilter(plan) != "" {
		return true
	}
	if backend != nil && backend.Name == "videotoolbox" && plan.Height != nil && *plan.Height > 0 {
		if plan.SourceBitDepth == nil || (*plan.SourceBitDepth != 8 && *plan.SourceBitDepth != 10) {
			return true
		}
	}
	return false
}

func sourceBitDepthOr8(plan *sessionPlan) int {
	if plan != nil && plan.SourceBitDepth != nil {
		return *plan.SourceBitDepth
	}
	return 8
}

func effectiveHWBackend(plan *sessionPlan, hwBackend string, caps *videoCaps) string {
	if plan == nil || plan.VideoAction != "transcode" {
		return ""
	}
	if hwBackend == "" {
		return ""
	}
	backend, ok := hwBackendDefs[hwBackend]
	if !ok {
		return ""
	}
	if !backend.SwFramesOK && needsSoftwareFilters(plan, &backend, plan.BurnSubtitle != nil, caps) {
		return ""
	}
	return hwBackend
}

func tonemapStep(expr string, plan *sessionPlan) string {
	if plan == nil || expr == "" {
		return expr
	}
	name := strings.SplitN(expr, "=", 2)[0]
	if plan.DolbyVision == "ignore" && doviAwareTonemaps[name] {
		expr += ":apply_dovi=0"
	}
	if name == "tonemap_videotoolbox" && plan.DolbyVision != "apply" {
		expr = "setparams=colorspace=bt2020nc," + expr
	}
	return expr
}

func videoToolboxMode(plan *sessionPlan, backend *hwBackendDef, caps *videoCaps, burn bool) string {
	if caps == nil || backend == nil || backend.Name != "videotoolbox" || plan.VideoAction != "transcode" {
		return vtModeNone
	}
	if !caps.HWDecoders[strings.ToLower(plan.SourceVideoCodec)] {
		return vtModeSoftwareDecode
	}
	if !burn && colorConvertFilter(plan) == "" &&
		(plan.SourceBitDepth != nil && (*plan.SourceBitDepth == 8 || *plan.SourceBitDepth == 10)) &&
		caps.Filters["scale_vt"] &&
		(!plan.ToneMap || caps.Filters["tonemap_videotoolbox"]) {
		return vtModeGPU
	}
	return vtModeNone
}

func nvidiaSoftwareDecode(plan *sessionPlan, backend *hwBackendDef, caps *videoCaps) bool {
	if caps == nil || backend == nil || backend.Name != "nvenc" {
		return false
	}
	codec := strings.ToLower(plan.SourceVideoCodec)
	if !caps.HWDecoders[codec] {
		return true
	}
	return codec == "h264" && sourceBitDepthOr8(plan) > 8
}

func videoToolboxGPUChain(plan *sessionPlan) string {
	size := ""
	if plan.Height != nil && *plan.Height > 0 {
		size = fmt.Sprintf("w=trunc(iw*%d/ih/2)*2:h=%d:", *plan.Height, *plan.Height)
	}
	if plan.ToneMap {
		return fmt.Sprintf("scale_vt=%sformat=p010le,%s", size, tonemapStep(videotoolboxTonemap, plan))
	}
	chain := fmt.Sprintf("scale_vt=%sformat=nv12", size)
	if planOutputsBT709(plan) {
		chain += "," + bt709FrameTags
	}
	return chain
}

func videoFilterChain(plan *sessionPlan, backend *hwBackendDef, softwareFilters bool, vtMode string) string {
	if vtMode == vtModeGPU {
		return videoToolboxGPUChain(plan)
	}
	parts := []string{}
	frameRange := ""
	height := 0
	if plan.Height != nil {
		height = *plan.Height
	}
	if plan.ToneMap {
		native := ""
		if backend != nil && !softwareFilters {
			native = nativeTonemapFilter(backend, nil)
		}
		expr := native
		if expr == "" {
			expr = softwareTonemapExact
		}
		parts = append(parts, tonemapStep(expr, plan))
	} else if convert := colorConvertFilter(plan); convert != "" {
		parts = append(parts, convert)
	}
	if height > 0 {
		if backend != nil && backend.ScaleFilter != "" && !softwareFilters {
			opts := fmt.Sprintf("w=-2:h=%d", height)
			if backend.ScaleFormat != "" {
				opts = fmt.Sprintf("format=%s:%s", backend.ScaleFormat, opts)
			}
			if backend.ScaleRange != "" && planOutputsBT709(plan) {
				opts += ":out_range=" + backend.ScaleRange
				frameRange = backend.ScaleRange
			}
			parts = append(parts, backend.ScaleFilter+"="+opts)
		} else {
			if backend != nil && backend.Name == "videotoolbox" && !softwareFilters {
				dl := "nv12"
				if plan.SourceBitDepth != nil && *plan.SourceBitDepth == 10 {
					dl = "p010le"
				}
				parts = append(parts, "hwdownload,format="+dl)
			}
			parts = append(parts, fmt.Sprintf("scale=-2:%d", height))
			if backend != nil && backend.Name == "videotoolbox" && !softwareFilters {
				parts = append(parts, "format=yuv420p")
			}
		}
	}
	if backend != nil && backend.ScaleFilter != "" && !softwareFilters && planOutputsBT709(plan) {
		tag := bt709FrameTags
		if frameRange != "" {
			tag += ":range=" + frameRange
		}
		parts = append(parts, tag)
	}
	return strings.Join(parts, ",")
}

func audioIndexForPlan(plan *sessionPlan) *int {
	if plan == nil || plan.AudioTrackRef == nil {
		return nil
	}
	ref := *plan.AudioTrackRef
	if strings.HasPrefix(ref, "embedded:") {
		if n, err := strconv.Atoi(strings.TrimPrefix(ref, "embedded:")); err == nil {
			return &n
		}
	}
	zero := 0
	return &zero
}

func burnSubtitleIndex(plan *sessionPlan) *int {
	if plan == nil || plan.BurnSubtitle == nil {
		return nil
	}
	ref := *plan.BurnSubtitle
	if strings.HasPrefix(ref, "embedded:") {
		if n, err := strconv.Atoi(strings.TrimPrefix(ref, "embedded:")); err == nil {
			return &n
		}
	}
	zero := 0
	return &zero
}

func burnFilterGraph(plan *sessionPlan, subtitleIndex int) string {
	colorPre := ""
	if plan.ToneMap {
		colorPre = tonemapStep(softwareTonemapExact, plan)
	} else {
		colorPre = colorConvertFilter(plan)
	}
	base := "[0:v:0]"
	if colorPre != "" {
		base = fmt.Sprintf("[0:v:0]%s[tm];[tm]", colorPre)
	}
	graph := fmt.Sprintf("%s[0:s:%d]overlay=eof_action=pass:repeatlast=0", base, subtitleIndex)
	if plan.Height != nil && *plan.Height > 0 {
		graph += fmt.Sprintf("[burned];[burned]scale=-2:%d", *plan.Height)
	}
	graph += "[pre];[pre]format=yuv420p[vout]"
	return graph
}

var bitrateLadder = map[int]string{2160: "16M", 1440: "10M", 1080: "6M", 720: "3M", 480: "1.5M"}
var hevcBitrateLadder = map[int]string{2160: "10M", 1440: "7M", 1080: "4M", 720: "2M", 480: "1M"}

func maxrateForVideo(plan *sessionPlan, hevc bool) string {
	ladder := bitrateLadder
	if hevc {
		ladder = hevcBitrateLadder
	}
	height := 1080
	if plan.Height != nil && *plan.Height > 0 {
		height = *plan.Height
	}
	keys := make([]int, 0, len(ladder))
	for k := range ladder {
		keys = append(keys, k)
	}
	sort.Ints(keys)
	chosen := ladder[keys[len(keys)-1]]
	for _, k := range keys {
		if height <= k {
			chosen = ladder[k]
			break
		}
	}
	if plan.BitrateCapBps != nil && *plan.BitrateCapBps > 0 {
		ladderBps := int64(0)
		if strings.HasSuffix(chosen, "M") {
			if f, err := strconv.ParseFloat(strings.TrimSuffix(chosen, "M"), 64); err == nil {
				ladderBps = int64(f * 1000000)
			}
		}
		if *plan.BitrateCapBps < ladderBps {
			f := float64(*plan.BitrateCapBps) / 1000000
			chosen = strconv.FormatFloat(f, 'g', -1, 64) + "M"
		}
	}
	return chosen
}

func bufsizeFor(maxrate string) string {
	if strings.HasSuffix(maxrate, "M") {
		if f, err := strconv.ParseFloat(strings.TrimSuffix(maxrate, "M"), 64); err == nil {
			return strconv.FormatFloat(f*2, 'g', -1, 64) + "M"
		}
	}
	return maxrate
}

func videoArgsFor(plan *sessionPlan, backend *hwBackendDef, softwareFilters bool, skipFilters bool, vtMode string, nvidiaSoft bool) []string {
	if plan.VideoAction == "copy" {
		args := []string{"-c:v", "copy"}
		codec := strings.ToLower(plan.VideoCodec)
		if codec == "hevc" || codec == "h265" {
			if plan.DolbyVision == "keep" {
				args = append(args, "-tag:v", "dvh1", "-strict", "unofficial")
			} else {
				args = append(args, "-tag:v", "hvc1")
			}
			if plan.DolbyVision == "strip" {
				args = append(args, "-bsf:v", "filter_units=remove_types=62|63")
			}
		}
		return args
	}
	filters := ""
	if !skipFilters {
		filters = videoFilterChain(plan, backend, softwareFilters, vtMode)
	}
	args := []string{}
	if filters != "" {
		args = append(args, "-vf", filters)
	}
	gpuFrameChain := backend != nil && (backend.Name == "vaapi" || backend.Name == "qsv" || backend.Name == "nvenc")
	if vtMode == vtModeGPU || (gpuFrameChain && !softwareFilters) {
		args = append(args, "-noautoscale")
	}
	hevc := strings.EqualFold(plan.VideoCodec, "hevc") || strings.EqualFold(plan.VideoCodec, "h265")
	hevcCodec := ""
	if hevc && backend != nil {
		hevcCodec = backend.HevcEncoder
	}
	useHevc := hevc && hevcCodec != ""
	maxrate := maxrateForVideo(plan, useHevc)
	bufsize := bufsizeFor(maxrate)
	if backend != nil && useHevc {
		args = append(args, "-c:v", hevcCodec)
		if len(backend.ForcedIDR) > 0 {
			args = append(args, backend.ForcedIDR...)
		}
		args = append(args, "-profile:v", "main")
		if backend.Name == "videotoolbox" && vtMode != vtModeGPU {
			args = append(args, "-pix_fmt", "yuv420p")
		}
		args = append(args, "-tag:v", "hvc1", "-b:v", "0", "-maxrate", maxrate, "-bufsize", bufsize)
	} else if backend != nil {
		args = append(args, "-c:v", backend.Encoder)
		if len(backend.ForcedIDR) > 0 {
			args = append(args, backend.ForcedIDR...)
		}
		args = append(args, "-profile:v", "high")
		if backend.Name == "videotoolbox" && vtMode != vtModeGPU {
			args = append(args, "-pix_fmt", "yuv420p")
		} else if backend.Name == "nvenc" && nvidiaSoft {
			args = append(args, "-pix_fmt", "yuv420p")
		}
		if backend.Name == "videotoolbox" {
			args = append(args, "-a53cc", "0")
		}
		if backend.Name == "nvenc" && !containsFlag(backend.ForcedIDR, "-forced-idr") {
			args = append(args, "-forced-idr", "1")
		}
		args = append(args, "-tag:v", "avc1", "-b:v", "0", "-maxrate", maxrate, "-bufsize", bufsize)
	} else {
		args = append(args,
			"-c:v", "libx264", "-preset", "superfast", "-crf", "21",
			"-profile:v", "high", "-level:v", "4.1",
			"-pix_fmt", "yuv420p", "-tag:v", "avc1",
			"-maxrate", maxrate, "-bufsize", bufsize,
		)
	}
	args = append(args, "-g", strconv.Itoa(maxGOPFramesConst))
	args = append(args, "-force_key_frames", fmt.Sprintf("expr:gte(t,n_forced*%d)", segmentSecondsConst))
	if planOutputsBT709(plan) {
		args = append(args, "-colorspace", "bt709", "-color_primaries", "bt709", "-color_trc", "bt709", "-color_range", "tv")
	}
	return args
}

func containsFlag(list []string, want string) bool {
	for _, s := range list {
		if s == want {
			return true
		}
	}
	return false
}

func audioArgsFor(plan *sessionPlan, hasAudio bool, absoluteTS bool) []string {
	if !hasAudio {
		return nil
	}
	if plan.AudioAction == "copy" {
		return []string{"-c:a", "copy"}
	}
	codec := plan.AudioCodec
	if codec == "" {
		codec = "aac"
	}
	args := []string{"-c:a", codec}
	lower := strings.ToLower(codec)
	if lower == "aac" {
		args = append(args, "-profile:a", "aac_low")
	}
	if plan.AudioChannels != nil {
		args = append(args, "-ac", strconv.Itoa(*plan.AudioChannels))
	}
	if plan.AudioChannels != nil && *plan.AudioChannels > 2 {
		args = append(args, "-b:a", "640k")
	} else {
		args = append(args, "-b:a", "256k")
	}
	resample := "aresample=async=1:first_pts=0"
	if absoluteTS {
		resample = "aresample=async=1"
	}
	delay := 0
	switch lower {
	case "aac":
		delay = 1024
	case "eac3", "ac3":
		delay = 256
	}
	if absoluteTS && delay > 0 {
		resample += fmt.Sprintf(",asetpts=PTS+%d/SR/TB", delay)
	}
	if plan.AudioDownmix {
		args = append(args, "-af", downmixPan+","+resample)
	} else {
		args = append(args, "-af", resample)
	}
	return args
}

type hlsCommandOptions struct {
	SourcePath        string
	SessionDir        string
	StartMs           int64
	HWBackend         string
	StartNumber       *int
	OutputBaseURL     string
	OutputURLSuffix   string
	InputFormat       string
	Caps              *videoCaps
	Progressive       bool
	SeekPadS          float64
	ProtocolWhitelist string
	InputOptions      []string
}

func buildHLSCommand(plan *sessionPlan, opts hlsCommandOptions) []string {
	argv := []string{"ffmpeg", "-nostdin", "-hide_banner", "-loglevel", "warning"}
	transcodingVideo := plan.VideoAction == "transcode"
	var backend *hwBackendDef
	if transcodingVideo {
		effective := effectiveHWBackend(plan, opts.HWBackend, opts.Caps)
		if b, ok := hwBackendDefs[effective]; ok {
			backend = &b
		}
	}
	burnIndex := burnSubtitleIndex(plan)
	if !transcodingVideo {
		burnIndex = nil
	}
	vtMode := videoToolboxMode(plan, backend, opts.Caps, burnIndex != nil)
	nvidiaSoft := transcodingVideo && nvidiaSoftwareDecode(plan, backend, opts.Caps)
	softwareFilters := transcodingVideo && (vtMode == vtModeSoftwareDecode || nvidiaSoft ||
		(vtMode != vtModeGPU && needsSoftwareFilters(plan, backend, burnIndex != nil, opts.Caps)))

	if opts.StartMs > 0 {
		seekS := float64(opts.StartMs) / 1000
		if !transcodingVideo {
			pad := opts.SeekPadS
			if pad == 0 {
				pad = 0.5
			}
			seekS += pad
		}
		argv = append(argv, "-ss", fmt.Sprintf("%.3f", seekS))
	}
	if !transcodingVideo {
		argv = append(argv, "-fflags", "+genpts")
	}
	if opts.StartNumber == nil {
		rate := readRateTranscodeConst
		if !transcodingVideo {
			rate = readRateCopyConst
		}
		argv = append(argv, "-readrate", strconv.FormatFloat(rate, 'g', -1, 64),
			"-readrate_initial_burst", strconv.Itoa(readRateBurstSeconds))
	}
	if backend != nil && backend.Hwaccel != "" && vtMode != vtModeSoftwareDecode && !nvidiaSoft {
		argv = append(argv, "-hwaccel", backend.Hwaccel)
		if backend.HwaccelOutputFormat != "" && !softwareFilters {
			argv = append(argv, "-hwaccel_output_format", backend.HwaccelOutputFormat)
		}
		if backend.Device != "" {
			argv = append(argv, "-hwaccel_device", backend.Device)
		}
	}
	if opts.OutputBaseURL != "" {
		argv = append(argv, "-rw_timeout", strconv.Itoa(remoteIOTimeoutUs))
		argv = append(argv,
			"-reconnect", "1",
			"-reconnect_on_network_error", "1",
			"-reconnect_delay_max", strconv.Itoa(remoteReconnectDelayMaxS),
		)
		if opts.InputFormat != "concat" {
			if opts.Caps != nil && opts.Caps.ReadOptions["skip_estimate_duration_from_pts"] {
				argv = append(argv, "-skip_estimate_duration_from_pts", "1")
			}
		}
	}
	if opts.InputFormat == "concat" {
		argv = append(argv, "-f", "concat", "-safe", "0")
		if opts.ProtocolWhitelist != "" {
			argv = append(argv, "-protocol_whitelist", opts.ProtocolWhitelist)
		}
	}
	argv = append(argv, opts.InputOptions...)
	argv = append(argv, "-i", opts.SourcePath)
	if burnIndex != nil {
		argv = append(argv, "-filter_complex", burnFilterGraph(plan, *burnIndex), "-map", "[vout]")
	} else {
		argv = append(argv, "-map", "0:v:0")
	}
	audioIndex := audioIndexForPlan(plan)
	if audioIndex != nil {
		argv = append(argv, "-map", fmt.Sprintf("0:a:%d", *audioIndex))
	}
	argv = append(argv, "-sn", "-dn", "-map_metadata", "-1")
	argv = append(argv, videoArgsFor(plan, backend, softwareFilters, burnIndex != nil, vtMode, nvidiaSoft)...)
	argv = append(argv, audioArgsFor(plan, audioIndex != nil, opts.StartNumber != nil)...)
	if opts.StartNumber != nil {
		argv = append(argv, "-copyts", "-avoid_negative_ts", "disabled", "-start_at_zero")
	}
	progressive := opts.Progressive && opts.OutputBaseURL != "" && opts.StartNumber != nil && !plan.isTS()
	if progressive {
		argv = append(argv,
			"-rw_timeout", strconv.Itoa(remoteIOTimeoutUs),
			"-map_chapters", "-1",
			"-f", "mp4",
			"-movflags", "+frag_keyframe+delay_moov+default_base_moof+frag_discont+skip_sidx",
			"-frag_duration", strconv.Itoa(progressiveFragmentUs),
			"-method", "PUT",
			"-y",
		)
	} else {
		vodCopy := opts.StartNumber != nil && !transcodingVideo
		hlsTime := fmt.Sprintf("%d", segmentSecondsConst)
		if vodCopy {
			hlsTime = "0.001"
		}
		pattern := "seg%05d.m4s"
		if plan.isTS() {
			pattern = "seg%05d.ts"
		}
		initFile := initName
		segFile := opts.SessionDir + "/" + pattern
		if opts.OutputBaseURL != "" {
			base := strings.TrimRight(opts.OutputBaseURL, "/")
			initFile = initName + opts.OutputURLSuffix
			segFile = base + "/" + pattern + opts.OutputURLSuffix
		}
		if opts.OutputBaseURL != "" {
			argv = append(argv, "-rw_timeout", strconv.Itoa(remoteIOTimeoutUs))
		}
		argv = append(argv, "-f", "hls", "-hls_time", hlsTime)
		if plan.isTS() {
			argv = append(argv, "-hls_segment_type", "mpegts")
		} else {
			argv = append(argv, "-hls_segment_type", "fmp4", "-hls_fmp4_init_filename", initFile)
		}
		argv = append(argv, "-hls_segment_filename", segFile)
		if opts.OutputBaseURL != "" {
			argv = append(argv, "-method", "PUT")
		}
		if opts.StartNumber != nil {
			argv = append(argv, "-start_number", strconv.Itoa(*opts.StartNumber))
		}
		argv = append(argv, "-hls_playlist_type", "event", "-hls_list_size", "0", "-hls_flags", "independent_segments")
		if !plan.isTS() {
			argv = append(argv, "-hls_segment_options", "movflags=+frag_discont+skip_sidx")
		}
		argv = append(argv, "-y")
	}
	if opts.OutputBaseURL != "" {
		argv = append(argv, "-progress", "pipe:1")
	}
	playlistName := indexPlaylistName
	if opts.StartNumber != nil {
		playlistName = livePlaylistName
	}
	if progressive {
		argv = append(argv, strings.TrimRight(opts.OutputBaseURL, "/")+"/"+progressiveStreamName+opts.OutputURLSuffix)
	} else if opts.OutputBaseURL != "" {
		argv = append(argv, strings.TrimRight(opts.OutputBaseURL, "/")+"/"+playlistName+opts.OutputURLSuffix)
	} else {
		argv = append(argv, opts.SessionDir+"/"+playlistName)
	}
	return argv
}
