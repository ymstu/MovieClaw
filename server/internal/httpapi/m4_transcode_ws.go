package httpapi

import (
	"bufio"
	"context"
	"crypto/sha1"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/auth"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
)

const remoteWorkerProtocolVersion = 1

var remoteWorkerIDRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,63}$`)

// --- minimal RFC6455 websocket ---

type wsConn struct {
	conn net.Conn
	rw   *bufio.Reader
	wmu  sync.Mutex
	mu   sync.Mutex
	dead bool
}

type wsCloseError struct {
	Code   int
	Reason string
}

func (e *wsCloseError) Error() string { return fmt.Sprintf("websocket closed %d %s", e.Code, e.Reason) }

func acceptWebSocket(w http.ResponseWriter, r *http.Request) (*wsConn, error) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		return nil, errors.New("not a websocket upgrade")
	}
	key := strings.TrimSpace(r.Header.Get("Sec-WebSocket-Key"))
	if key == "" {
		return nil, errors.New("missing websocket key")
	}
	hj, ok := w.(http.Hijacker)
	if !ok {
		return nil, errors.New("hijack unsupported")
	}
	conn, rw, err := hj.Hijack()
	if err != nil {
		return nil, err
	}
	sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	accept := base64.StdEncoding.EncodeToString(sum[:])
	version := r.Header.Get("Sec-WebSocket-Version")
	if version == "" {
		version = "13"
	}
	resp := "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + accept + "\r\nSec-WebSocket-Version: " + version + "\r\n\r\n"
	if _, err := rw.WriteString(resp); err != nil {
		_ = conn.Close()
		return nil, err
	}
	if err := rw.Flush(); err != nil {
		_ = conn.Close()
		return nil, err
	}
	return &wsConn{conn: conn, rw: rw.Reader}, nil
}

func (c *wsConn) writeFrame(opcode byte, payload []byte) error {
	c.wmu.Lock()
	defer c.wmu.Unlock()
	var hdr [10]byte
	hdr[0] = 0x80 | opcode
	n := 2
	switch {
	case len(payload) < 126:
		hdr[1] = byte(len(payload))
	case len(payload) <= 0xffff:
		hdr[1] = 126
		binary.BigEndian.PutUint16(hdr[2:4], uint16(len(payload)))
		n = 4
	default:
		hdr[1] = 127
		binary.BigEndian.PutUint64(hdr[2:10], uint64(len(payload)))
		n = 10
	}
	if _, err := c.conn.Write(hdr[:n]); err != nil {
		return err
	}
	_, err := c.conn.Write(payload)
	return err
}

func (c *wsConn) WriteJSON(v any) error {
	c.mu.Lock()
	if c.dead {
		c.mu.Unlock()
		return errors.New("closed")
	}
	c.mu.Unlock()
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeFrame(0x1, raw)
}

func (c *wsConn) Close(code int, reason string) {
	c.mu.Lock()
	if c.dead {
		c.mu.Unlock()
		return
	}
	c.dead = true
	c.mu.Unlock()
	var b []byte
	b = append(b, byte(code>>8), byte(code))
	b = append(b, []byte(reason)...)
	_ = c.writeFrame(0x8, b)
	_ = c.conn.SetWriteDeadline(time.Now().Add(time.Second))
	_ = c.conn.Close()
}

func (c *wsConn) readFrame() (byte, []byte, error) {
	for {
		hdr := make([]byte, 2)
		if _, err := io.ReadFull(c.rw, hdr); err != nil {
			return 0, nil, err
		}
		fin := hdr[0]&0x80 != 0
		opcode := hdr[0] & 0x0f
		masked := hdr[1]&0x80 != 0
		length := int64(hdr[1] & 0x7f)
		switch length {
		case 126:
			var b [2]byte
			if _, err := io.ReadFull(c.rw, b[:]); err != nil {
				return 0, nil, err
			}
			length = int64(binary.BigEndian.Uint16(b[:]))
		case 127:
			var b [8]byte
			if _, err := io.ReadFull(c.rw, b[:]); err != nil {
				return 0, nil, err
			}
			length = int64(binary.BigEndian.Uint64(b[:]))
		}
		if length < 0 || length > 8<<20 {
			return 0, nil, errors.New("frame too large")
		}
		var mask [4]byte
		if masked {
			if _, err := io.ReadFull(c.rw, mask[:]); err != nil {
				return 0, nil, err
			}
		}
		payload := make([]byte, length)
		if _, err := io.ReadFull(c.rw, payload); err != nil {
			return 0, nil, err
		}
		if masked {
			for i := range payload {
				payload[i] ^= mask[i%4]
			}
		}
		switch opcode {
		case 0x8:
			code := 1000
			reason := ""
			if len(payload) >= 2 {
				code = int(binary.BigEndian.Uint16(payload[:2]))
				reason = string(payload[2:])
			}
			return 0x8, nil, &wsCloseError{Code: code, Reason: reason}
		case 0x9:
			_ = c.writeFrame(0xA, payload)
			continue
		case 0xA:
			continue
		}
		if !fin {
			// Minimal clients send one frame; still accumulate continuation frames.
			var all []byte
			all = append(all, payload...)
			for {
				nextOp, next, err := c.readFrame()
				if err != nil {
					return 0, nil, err
				}
				if nextOp == 0 {
					all = append(all, next...)
					break
				}
			}
			return opcode, all, nil
		}
		return opcode, payload, nil
	}
}

func (c *wsConn) ReadJSON() (map[string]any, error) {
	for {
		op, payload, err := c.readFrame()
		if err != nil {
			return nil, err
		}
		if op != 0x1 && op != 0x0 {
			continue
		}
		var msg map[string]any
		dec := json.NewDecoder(strings.NewReader(string(payload)))
		dec.UseNumber()
		if err := dec.Decode(&msg); err != nil {
			return nil, err
		}
		return msg, nil
	}
}

// --- registry ---

type workerCapabilities struct {
	Backends            []string
	Encoders            []string
	FFmpegVersion       *string
	Platform            *string
	MaxJobs             int
	SegmentTypes        []string
	PlaybackProgress    bool
	DiscSources         bool
	HWDecoders          []string
	Filters             []string
	ProgressiveSegments bool
	ReadOptions         []string
	ServerConfig        bool
	Hardware            map[string]any
}

type workerConnection struct {
	WorkerID        string
	Conn            *wsConn
	Caps            workerCapabilities
	ObservedBaseURL string
	WorkerVersion   *string
	Arch            *string
	LoginDeviceID   *int64
	ConnectedAt     time.Time
	LastSeen        time.Time
	Jobs            map[string]bool
	Draining        bool
	MaxJobs         int
	Load            map[string]any
	LoadSeen        time.Time
	Speeds          map[string]float64
	SpeedSamples    map[string]int
	speedOrder      []string
}

type progressSample struct {
	T   time.Time
	Out int64
}

type jobSpeed struct {
	Speed   float64
	Samples int
	Seen    time.Time
}

type workerRegistry struct {
	enabled         func() bool
	mu              sync.Mutex
	workers         map[string]*workerConnection
	jobWorkers      map[string]string
	jobAttempts     map[string]string
	jobEvents       map[string]chan map[string]any
	jobStates       map[string]map[string]any
	jobProfiles     map[string]string
	progressSamples map[string]progressSample
	jobSpeeds       map[string]jobSpeed
	pausedJobs      map[string]bool
	preemptibleJobs map[string]bool
}

func newWorkerRegistry() *workerRegistry {
	return &workerRegistry{
		workers: map[string]*workerConnection{}, jobWorkers: map[string]string{},
		jobAttempts: map[string]string{}, jobEvents: map[string]chan map[string]any{},
		jobStates: map[string]map[string]any{}, jobProfiles: map[string]string{},
		progressSamples: map[string]progressSample{}, jobSpeeds: map[string]jobSpeed{},
		pausedJobs: map[string]bool{}, preemptibleJobs: map[string]bool{},
	}
}

func strList(raw any) []string {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := []string{}
	for _, v := range arr {
		if s, ok := v.(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func nonEmptyStrList(raw any) []string {
	arr, ok := raw.([]any)
	if !ok {
		return nil
	}
	out := []string{}
	for _, v := range arr {
		if s, ok := v.(string); ok && s != "" {
			out = append(out, s)
		}
	}
	return out
}

func parseWorkerCapabilities(raw any) workerCapabilities {
	m, _ := raw.(map[string]any)
	if m == nil {
		m = map[string]any{}
	}
	caps := workerCapabilities{MaxJobs: 1, HWDecoders: []string{"h264", "hevc"}, Hardware: map[string]any{}}
	encoders := strList(m["encoders"])
	caps.Encoders = encoders
	encSet := map[string]bool{}
	for _, e := range encoders {
		encSet[e] = true
	}
	for _, b := range strList(m["backends"]) {
		if b != "videotoolbox" && b != "nvenc" {
			continue
		}
		enc := "h264_videotoolbox"
		if b == "nvenc" {
			enc = "h264_nvenc"
		}
		if encSet[enc] {
			caps.Backends = append(caps.Backends, b)
		}
	}
	if n, ok := strictIntValue(m["max_jobs"]); ok {
		if n < 1 {
			n = 1
		}
		if n > 4 {
			n = 4
		}
		caps.MaxJobs = n
	} else {
		// Python int() accepts numeric strings/floats; keep simple bounded coercion.
		if n, ok := numberIntValue(m["max_jobs"]); ok {
			if n < 1 {
				n = 1
			}
			if n > 4 {
				n = 4
			}
			caps.MaxJobs = n
		}
	}
	for _, st := range strList(m["segment_types"]) {
		if st == "fmp4" || st == "mpegts" {
			caps.SegmentTypes = append(caps.SegmentTypes, st)
		}
	}
	if len(caps.SegmentTypes) == 0 {
		caps.SegmentTypes = []string{"fmp4"}
	}
	caps.PlaybackProgress = m["playback_progress"] == true
	caps.DiscSources = m["disc_sources"] == true
	if _, present := m["hw_decoders"]; present {
		if arr, ok := m["hw_decoders"].([]any); ok {
			caps.HWDecoders = nonEmptyStrList(arr)
		}
	}
	caps.Filters = nonEmptyStrList(m["filters"])
	caps.ProgressiveSegments = m["progressive_segments"] == true
	caps.ReadOptions = nonEmptyStrList(m["read_options"])
	caps.ServerConfig = m["server_config"] == true
	if fv, ok := m["ffmpeg_version"]; ok && truthy(fv) {
		s := pyStr(fv)
		caps.FFmpegVersion = &s
	}
	if pf, ok := m["platform"]; ok && truthy(pf) {
		s := pyStr(pf)
		caps.Platform = &s
	}
	if hw, ok := m["hardware"].(map[string]any); ok {
		for k, v := range hw {
			switch k {
			case "chip":
				if s, ok := v.(string); ok && len(s) <= 128 {
					caps.Hardware[k] = s
				}
			case "cpu_cores", "memory_bytes":
				if n, ok := strictIntValue(v); ok && n > 0 {
					caps.Hardware[k] = n
				}
			}
		}
	}
	return caps
}

func truthy(v any) bool {
	switch x := v.(type) {
	case nil:
		return false
	case bool:
		return x
	case string:
		return x != ""
	case json.Number:
		f, err := x.Float64()
		return err == nil && f != 0
	case float64:
		return x != 0
	case int:
		return x != 0
	case []any:
		return len(x) > 0
	case map[string]any:
		return len(x) > 0
	}
	return true
}

func pyStr(v any) string {
	switch x := v.(type) {
	case string:
		return x
	case json.Number:
		return x.String()
	case bool:
		if x {
			return "True"
		}
		return "False"
	case nil:
		return "None"
	case float64:
		if x == math.Trunc(x) {
			return strconv.FormatInt(int64(x), 10)
		}
		return strconv.FormatFloat(x, 'g', -1, 64)
	}
	return fmt.Sprint(v)
}

func strictIntValue(v any) (int, bool) {
	switch x := v.(type) {
	case json.Number:
		if strings.ContainsAny(x.String(), ".eE") {
			return 0, false
		}
		n, err := x.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	case int:
		return x, true
	case int64:
		return int(x), true
	}
	return 0, false
}

func numberIntValue(v any) (int, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil || math.IsNaN(f) || math.IsInf(f, 0) {
			return 0, false
		}
		return int(f), true
	case int:
		return x, true
	case int64:
		return int(x), true
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return 0, false
		}
		return int(x), true
	case string:
		f, err := strconv.ParseFloat(strings.TrimSpace(x), 64)
		if err != nil {
			return 0, false
		}
		return int(f), true
	}
	return 0, false
}

func (r *workerRegistry) register(conn *wsConn, hello map[string]any, observedBaseURL string, loginDeviceID *int64, maxJobs *int) (*workerConnection, error) {
	rawID, ok := hello["worker_id"].(string)
	if !ok {
		return nil, errors.New("worker_id 必须是字符串")
	}
	workerID := strings.TrimSpace(rawID)
	if !remoteWorkerIDRe.MatchString(workerID) {
		return nil, errors.New("worker_id 为空或包含不支持的字符")
	}
	caps := parseWorkerCapabilities(hello["capabilities"])
	effectiveMax := caps.MaxJobs
	if maxJobs != nil {
		if caps.ServerConfig {
			effectiveMax = *maxJobs
		} else if *maxJobs < caps.MaxJobs {
			effectiveMax = *maxJobs
		}
	}
	now := time.Now()
	c := &workerConnection{
		WorkerID: workerID, Conn: conn, Caps: caps, ObservedBaseURL: observedBaseURL,
		LoginDeviceID: loginDeviceID, ConnectedAt: now, LastSeen: now, Jobs: map[string]bool{},
		Draining: truthy(hello["draining"]), MaxJobs: effectiveMax, Load: map[string]any{},
		Speeds: map[string]float64{}, SpeedSamples: map[string]int{},
	}
	if v, ok := hello["worker_version"]; ok && truthy(v) {
		s := pyStr(v)
		c.WorkerVersion = &s
	}
	if rawCaps, ok := hello["capabilities"].(map[string]any); ok {
		if v, ok := rawCaps["arch"]; ok && truthy(v) {
			s := pyStr(v)
			c.Arch = &s
		}
	}
	r.mu.Lock()
	previous := r.workers[workerID]
	if previous != nil {
		r.markJobsLostLocked(previous, "player.worker.replaced")
	}
	r.workers[workerID] = c
	r.mu.Unlock()
	if previous != nil && previous.Conn != nil {
		previous.Conn.Close(1012, "连接已替换")
	}
	return c, nil
}

func (r *workerRegistry) unregister(c *workerConnection) {
	r.mu.Lock()
	cur := r.workers[c.WorkerID]
	if cur != c {
		r.mu.Unlock()
		return
	}
	delete(r.workers, c.WorkerID)
	r.markJobsLostLocked(c, "player.worker.disconnected")
	r.mu.Unlock()
}

func (r *workerRegistry) markJobsLostLocked(c *workerConnection, ref string) []string {
	lost := []string{}
	for jobID, workerID := range r.jobWorkers {
		if workerID != c.WorkerID {
			continue
		}
		lost = append(lost, jobID)
		delete(r.jobWorkers, jobID)
		delete(r.jobAttempts, jobID)
		delete(r.jobProfiles, jobID)
		delete(r.progressSamples, jobID)
		delete(r.jobSpeeds, jobID)
		delete(r.pausedJobs, jobID)
		delete(r.preemptibleJobs, jobID)
		delete(c.Jobs, jobID)
		reason := sourceRenderRef(map[string]any{"message_key": ref})
		r.publishJobEventLocked(jobID, map[string]any{
			"type": "job.failed", "job_id": jobID, "error": reason,
			"error_ref": map[string]any{"message_key": ref, "params": map[string]any{}},
		})
	}
	sort.Strings(lost)
	return lost
}

func (r *workerRegistry) connectedLoginDeviceIDs() map[int64]bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := map[int64]bool{}
	for _, c := range r.workers {
		if c.LoginDeviceID != nil {
			out[*c.LoginDeviceID] = true
		}
	}
	return out
}

func (r *workerRegistry) disconnectDevice(id int64, ref string) int {
	r.mu.Lock()
	victims := []*workerConnection{}
	for _, c := range r.workers {
		if c.LoginDeviceID != nil && *c.LoginDeviceID == id {
			r.markJobsLostLocked(c, ref)
			delete(r.workers, c.WorkerID)
			victims = append(victims, c)
		}
	}
	r.mu.Unlock()
	for _, c := range victims {
		if c.Conn != nil {
			c.Conn.Close(1008, sourceRenderRef(map[string]any{"message_key": ref}))
		}
	}
	return len(victims)
}

func (r *workerRegistry) disconnectAll(ref string) {
	r.mu.Lock()
	workers := []*workerConnection{}
	for _, c := range r.workers {
		workers = append(workers, c)
		r.markJobsLostLocked(c, ref)
	}
	r.workers = map[string]*workerConnection{}
	r.jobWorkers = map[string]string{}
	r.jobAttempts = map[string]string{}
	r.mu.Unlock()
	reason := sourceRenderRef(map[string]any{"message_key": ref})
	for _, c := range workers {
		if c.Conn != nil {
			c.Conn.Close(1012, reason)
		}
	}
}

func (r *workerRegistry) shutdown() {
	r.mu.Lock()
	workers := []*workerConnection{}
	for _, c := range r.workers {
		workers = append(workers, c)
	}
	r.workers = map[string]*workerConnection{}
	r.jobWorkers = map[string]string{}
	r.jobAttempts = map[string]string{}
	r.jobEvents = map[string]chan map[string]any{}
	r.jobStates = map[string]map[string]any{}
	r.jobProfiles = map[string]string{}
	r.progressSamples = map[string]progressSample{}
	r.jobSpeeds = map[string]jobSpeed{}
	r.pausedJobs = map[string]bool{}
	r.preemptibleJobs = map[string]bool{}
	r.mu.Unlock()
	for _, c := range workers {
		if c.Conn != nil {
			c.Conn.Close(1001, "服务端关闭")
		}
	}
}

func (c *workerConnection) fresh(now time.Time) bool {
	return now.Sub(c.LastSeen) <= 45*time.Second
}

func (r *workerRegistry) selectWorker(backend, segmentType string, disc bool, profile string, yieldPreemptible bool) *workerConnection {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.selectWorkerLocked(backend, segmentType, disc, profile, yieldPreemptible)
}

func (r *workerRegistry) selectWorkerLocked(backend, segmentType string, disc bool, profile string, yieldPreemptible bool) *workerConnection {
	now := time.Now()
	pre := map[string]bool{}
	if yieldPreemptible {
		pre = r.preemptibleJobs
	}
	cands := []*workerConnection{}
	for _, c := range r.workers {
		if !containsStr(c.Caps.Backends, backend) || !containsStr(c.Caps.SegmentTypes, segmentType) {
			continue
		}
		if disc && !c.Caps.DiscSources {
			continue
		}
		occupied := 0
		for j := range c.Jobs {
			if !pre[j] {
				occupied++
			}
		}
		if occupied >= c.MaxJobs || c.Draining || !c.fresh(now) {
			continue
		}
		cands = append(cands, c)
	}
	if len(cands) == 0 {
		return nil
	}
	compareSpeed := profile != ""
	if compareSpeed {
		for _, c := range cands {
			if c.SpeedSamples[profile] < 3 {
				compareSpeed = false
				break
			}
		}
	}
	best := cands[0]
	rankLess := func(a, b *workerConnection) bool {
		pa, pb := r.pressureLocked(a, now), r.pressureLocked(b, now)
		if pa != pb {
			return pa < pb
		}
		oa, ob := float64(len(a.Jobs))/float64(max(1, a.MaxJobs)), float64(len(b.Jobs))/float64(max(1, b.MaxJobs))
		if oa != ob {
			return oa < ob
		}
		if compareSpeed && a.Speeds[profile] != b.Speeds[profile] {
			return a.Speeds[profile] > b.Speeds[profile]
		}
		if int(loadCPU(a, now)*10) != int(loadCPU(b, now)*10) {
			return int(loadCPU(a, now)*10) < int(loadCPU(b, now)*10)
		}
		return a.ConnectedAt.Before(b.ConnectedAt)
	}
	for _, c := range cands[1:] {
		if rankLess(c, best) {
			best = c
		}
	}
	return best
}

type remoteUnavailableError struct {
	ref    string
	params map[string]any
}

func (e *remoteUnavailableError) Error() string {
	return sourceRenderRef(map[string]any{"message_key": e.ref, "params": e.params})
}

func (e *remoteUnavailableError) refMap() map[string]any {
	params := e.params
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{"message_key": e.ref, "params": params}
}

func (r *workerRegistry) hasCapableWorker(backend, segmentType string, disc, strict bool) bool {
	if r.enabled != nil && !r.enabled() {
		return false
	}
	return r.selectWorker(backend, segmentType, disc, "", !strict) != nil
}

func (r *workerRegistry) reserve(jobID, backend, segmentType string, attemptID *string, disc, preemptible bool, profile string) (*workerConnection, *remoteUnavailableError) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.jobWorkers[jobID]; exists {
		return nil, &remoteUnavailableError{ref: "player.worker.jobExists"}
	}
	connection := r.selectWorkerLocked(backend, segmentType, disc, profile, false)
	if connection == nil {
		if disc && r.selectWorkerLocked(backend, segmentType, false, profile, false) != nil {
			return nil, &remoteUnavailableError{ref: "player.worker.discTooOld"}
		}
		if segmentType != "fmp4" && r.selectWorkerLocked(backend, "fmp4", false, profile, false) != nil {
			return nil, &remoteUnavailableError{ref: "player.worker.segmentTooOld", params: map[string]any{"type": segmentType}}
		}
		return nil, &remoteUnavailableError{ref: "player.worker.noneIdle", params: map[string]any{"backend": backend}}
	}
	attempt := jobID
	if attemptID != nil && *attemptID != "" {
		attempt = *attemptID
	}
	r.jobWorkers[jobID] = connection.WorkerID
	r.jobAttempts[jobID] = attempt
	connection.Jobs[jobID] = true
	if preemptible {
		r.preemptibleJobs[jobID] = true
	}
	if profile != "" {
		r.jobProfiles[jobID] = profile
	}
	return connection, nil
}

func (r *workerRegistry) pressureLocked(c *workerConnection, now time.Time) int {
	pressure := 0
	if loadFresh(c, now) {
		if v, ok := strictIntValue(c.Load["memory_pressure"]); ok && v > pressure {
			pressure = v
		}
		if v, ok := strictIntValue(c.Load["thermal_state"]); ok && v-1 > pressure {
			pressure = v - 1
		}
		if loadCPU(c, now) >= 0.9 {
			pressure = max(pressure, 1)
		}
	}
	for jobID := range c.Jobs {
		if speed, ok := r.jobSpeeds[jobID]; ok && speed.Samples >= 3 && now.Sub(speed.Seen) <= 5*time.Second && speed.Speed < 1.25 {
			pressure = max(pressure, 1)
		}
	}
	return pressure
}

func loadFresh(c *workerConnection, now time.Time) bool {
	return len(c.Load) > 0 && now.Sub(c.LoadSeen) <= 15*time.Second
}

func loadCPU(c *workerConnection, now time.Time) float64 {
	if loadFresh(c, now) {
		if v, ok := floatValue(c.Load["cpu"]); ok {
			return v
		}
	}
	return 0.5
}

func floatValue(v any) (float64, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		return f, err == nil
	case float64:
		return x, true
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	}
	return 0, false
}

func containsStr(list []string, want string) bool {
	for _, item := range list {
		if item == want {
			return true
		}
	}
	return false
}

func (r *workerRegistry) releaseJob(jobID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.releaseJobLocked(jobID)
}

func (r *workerRegistry) releaseJobLocked(jobID string) {
	workerID := r.jobWorkers[jobID]
	delete(r.jobWorkers, jobID)
	delete(r.jobAttempts, jobID)
	delete(r.jobProfiles, jobID)
	delete(r.progressSamples, jobID)
	delete(r.jobSpeeds, jobID)
	delete(r.pausedJobs, jobID)
	delete(r.preemptibleJobs, jobID)
	if workerID != "" {
		if c := r.workers[workerID]; c != nil {
			delete(c.Jobs, jobID)
		}
	}
}

func (r *workerRegistry) removeJob(jobID string) {
	r.mu.Lock()
	delete(r.jobEvents, jobID)
	delete(r.jobStates, jobID)
	r.releaseJobLocked(jobID)
	r.mu.Unlock()
}

func (r *workerRegistry) createJobWaiter(jobID string) {
	r.mu.Lock()
	r.jobEvents[jobID] = make(chan map[string]any, 8)
	r.jobStates[jobID] = map[string]any{"type": "job.pending"}
	r.mu.Unlock()
}

func (r *workerRegistry) removeJobWaiter(jobID string) {
	r.mu.Lock()
	delete(r.jobEvents, jobID)
	r.mu.Unlock()
}

func (r *workerRegistry) jobState(jobID string) map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.jobStates[jobID]
}

func (r *workerRegistry) publishJobEventLocked(jobID string, message map[string]any) {
	r.jobStates[jobID] = message
	ch := r.jobEvents[jobID]
	if ch == nil || message["type"] == "job.progress" {
		return
	}
	select {
	case ch <- message:
	default:
		select {
		case <-ch:
		default:
		}
		select {
		case ch <- message:
		default:
		}
	}
}

func (r *workerRegistry) waitJobEvent(ctx context.Context, jobID string, timeout time.Duration) (map[string]any, error) {
	r.mu.Lock()
	ch := r.jobEvents[jobID]
	r.mu.Unlock()
	if ch == nil {
		return nil, &remoteUnavailableError{ref: "player.worker.waiterMissing"}
	}
	select {
	case msg := <-ch:
		return msg, nil
	case <-time.After(timeout):
		return nil, &remoteUnavailableError{ref: "player.worker.acceptTimeout"}
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *workerRegistry) startJob(c *workerConnection, jobID string, payload map[string]any) error {
	msg := map[string]any{"type": "job.start", "job_id": jobID}
	for k, v := range payload {
		msg[k] = v
	}
	if err := c.Conn.WriteJSON(msg); err != nil {
		r.releaseJob(jobID)
		return &remoteUnavailableError{ref: "player.worker.dispatchFailed"}
	}
	return nil
}

func (r *workerRegistry) cancel(jobID string, force bool) {
	r.mu.Lock()
	workerID := r.jobWorkers[jobID]
	c := r.workers[workerID]
	r.mu.Unlock()
	if c != nil && c.Conn != nil {
		msg := map[string]any{"type": "job.stop", "job_id": jobID}
		if force {
			msg["force"] = true
		}
		_ = c.Conn.WriteJSON(msg)
	}
	r.releaseJob(jobID)
}

func (r *workerRegistry) pause(jobID string) bool { return r.sendJobControl(jobID, "job.pause", true) }
func (r *workerRegistry) resume(jobID string) bool {
	return r.sendJobControl(jobID, "job.resume", false)
}

func (r *workerRegistry) sendJobControl(jobID, typ string, pause bool) bool {
	r.mu.Lock()
	workerID := r.jobWorkers[jobID]
	c := r.workers[workerID]
	if c == nil || !c.fresh(time.Now()) {
		r.mu.Unlock()
		return false
	}
	r.mu.Unlock()
	if err := c.Conn.WriteJSON(map[string]any{"type": typ, "job_id": jobID}); err != nil {
		return false
	}
	r.mu.Lock()
	if pause {
		r.pausedJobs[jobID] = true
	} else {
		delete(r.pausedJobs, jobID)
	}
	delete(r.progressSamples, jobID)
	delete(r.jobSpeeds, jobID)
	r.mu.Unlock()
	return true
}

func (r *workerRegistry) workersHaveEncoder(encoder, backend string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	workers := []*workerConnection{}
	for _, c := range r.workers {
		if containsStr(c.Caps.Backends, backend) && c.fresh(now) {
			workers = append(workers, c)
		}
	}
	if len(workers) == 0 {
		return false
	}
	for _, c := range workers {
		if !containsStr(c.Caps.Encoders, encoder) {
			return false
		}
	}
	return true
}

func (r *workerRegistry) configureDevice(id int64, maxJobs int) {
	r.mu.Lock()
	workers := []*workerConnection{}
	for _, c := range r.workers {
		if c.LoginDeviceID != nil && *c.LoginDeviceID == id {
			if c.Caps.ServerConfig {
				c.MaxJobs = maxJobs
			} else if maxJobs < c.Caps.MaxJobs {
				c.MaxJobs = maxJobs
			} else {
				c.MaxJobs = c.Caps.MaxJobs
			}
			workers = append(workers, c)
		}
	}
	r.mu.Unlock()
	for _, c := range workers {
		if !c.Caps.ServerConfig {
			continue
		}
		done := make(chan error, 1)
		go func(conn *wsConn) {
			done <- conn.WriteJSON(map[string]any{"type": "worker.config", "max_jobs": maxJobs})
		}(c.Conn)
		select {
		case err := <-done:
			if err != nil {
				r.unregister(c)
				c.Conn.Close(1012, "配置同步失败")
			}
		case <-time.After(3 * time.Second):
			r.unregister(c)
			c.Conn.Close(1012, "配置同步失败")
		}
	}
}

func (r *workerRegistry) workerOnline(workerID string) bool {
	if workerID == "" {
		return false
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	c := r.workers[workerID]
	return c != nil && c.fresh(time.Now())
}

func (r *workerRegistry) videoCaps(workerID string) *workerCapabilities {
	if workerID == "" {
		return nil
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if c := r.workers[workerID]; c != nil {
		copy := c.Caps
		return &copy
	}
	return nil
}

func (r *workerRegistry) handleMessage(c *workerConnection, message map[string]any) map[string]any {
	r.mu.Lock()
	c.LastSeen = time.Now()
	r.mu.Unlock()
	typ, _ := message["type"].(string)
	jobID, _ := message["job_id"].(string)
	switch typ {
	case "worker.heartbeat":
		r.updateLoad(c, message["load"])
		_ = c.Conn.WriteJSON(map[string]any{"type": "worker.heartbeat.ack"})
		return nil
	case "worker.draining":
		r.mu.Lock()
		c.Draining = true
		r.mu.Unlock()
		return nil
	case "worker.ready":
		r.mu.Lock()
		c.Draining = false
		r.mu.Unlock()
		return nil
	case "worker.goodbye":
		return nil
	case "job.accepted", "job.progress", "job.failed", "job.finished", "job.artifact_failed", "job.timeline":
		if jobID == "" {
			return nil
		}
		r.mu.Lock()
		owner := r.jobWorkers[jobID] == c.WorkerID
		expected := r.jobAttempts[jobID]
		if expected == "" {
			expected = jobID
		}
		current := true
		if v, present := message["attempt_id"]; present {
			current = false
			if s, ok := v.(string); ok {
				current = s == expected
			}
		}
		r.mu.Unlock()
		if !owner || !current {
			return nil
		}
		if typ == "job.progress" {
			r.observeSpeed(c, jobID, message)
		}
		if typ == "job.artifact_failed" || typ == "job.timeline" {
			return message
		}
		r.mu.Lock()
		r.publishJobEventLocked(jobID, message)
		if typ == "job.failed" || typ == "job.finished" {
			r.releaseJobLocked(jobID)
		}
		r.mu.Unlock()
		return nil
	}
	return nil
}

func (r *workerRegistry) updateLoad(c *workerConnection, raw any) {
	m, ok := raw.(map[string]any)
	if !ok {
		return
	}
	cpu, cpuOK := floatValue(m["cpu"])
	if _, isBool := m["cpu"].(bool); isBool || !cpuOK || math.IsNaN(cpu) || math.IsInf(cpu, 0) || cpu < 0 || cpu > 1 {
		return
	}
	mem, memOK := strictIntValue(m["memory_pressure"])
	therm, thermOK := strictIntValue(m["thermal_state"])
	if !memOK || mem < 0 || mem > 2 || !thermOK || therm < 0 || therm > 3 {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	prev, prevOK := c.Load["cpu"].(float64)
	if !loadFresh(c, now) {
		prevOK = false
	}
	value := cpu
	if prevOK {
		value = prev*0.5 + cpu*0.5
	}
	load := map[string]any{"cpu": value, "memory_pressure": mem, "thermal_state": therm}
	if used, ok := strictIntValue(m["memory_used_bytes"]); ok && used >= 0 {
		load["memory_used_bytes"] = used
	}
	c.Load = load
	c.LoadSeen = now
}

func (r *workerRegistry) observeSpeed(c *workerConnection, jobID string, message map[string]any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	profile, hasProfile := r.jobProfiles[jobID]
	out, outOK := strictIntValue(message["out_time_ms"])
	if r.pausedJobs[jobID] || !outOK {
		delete(r.progressSamples, jobID)
		return
	}
	now := time.Now()
	prev, had := r.progressSamples[jobID]
	r.progressSamples[jobID] = progressSample{T: now, Out: int64(out)}
	if !had {
		return
	}
	elapsed := now.Sub(prev.T).Seconds()
	if elapsed < 0.5 || elapsed > 3 || int64(out) <= prev.Out {
		delete(r.jobSpeeds, jobID)
		return
	}
	speed := float64(int64(out)-prev.Out) / 1000 / elapsed
	old := r.jobSpeeds[jobID]
	old.Speed = old.Speed*0.5 + speed*0.5
	old.Samples++
	old.Seen = now
	if old.Samples == 1 {
		old.Speed = speed
	}
	r.jobSpeeds[jobID] = old
	if !hasProfile || len(c.Jobs) != 1 {
		return
	}
	if _, exists := c.Speeds[profile]; !exists && len(c.Speeds) >= 32 {
		oldest := c.speedOrder[0]
		c.speedOrder = c.speedOrder[1:]
		delete(c.Speeds, oldest)
		delete(c.SpeedSamples, oldest)
	}
	prevSpeed := c.Speeds[profile]
	if c.SpeedSamples[profile] == 0 {
		prevSpeed = speed
	} else {
		prevSpeed = prevSpeed*0.5 + speed*0.5
	}
	if _, exists := c.Speeds[profile]; !exists {
		c.speedOrder = append(c.speedOrder, profile)
	}
	c.Speeds[profile] = prevSpeed
	c.SpeedSamples[profile]++
}

func (r *workerRegistry) snapshot() []map[string]any {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := time.Now()
	out := make([]map[string]any, 0, len(r.workers))
	for _, c := range r.workers {
		var load any
		if loadFresh(c, now) {
			load = copyMap(c.Load)
		}
		jobs := []map[string]any{}
		ids := make([]string, 0, len(c.Jobs))
		for id := range c.Jobs {
			ids = append(ids, id)
		}
		sort.Strings(ids)
		for _, id := range ids {
			st := r.jobStates[id]
			entry := map[string]any{"job_id": id, "type": nil, "out_time_ms": nil, "speed": nil, "phase": nil}
			if st != nil {
				if v, ok := st["type"]; ok {
					entry["type"] = v
				}
				if v, ok := st["out_time_ms"]; ok {
					entry["out_time_ms"] = v
				}
				if v, ok := st["speed"]; ok {
					entry["speed"] = v
				}
				if v, ok := st["phase"]; ok {
					entry["phase"] = v
				}
			}
			jobs = append(jobs, entry)
		}
		var deviceID any
		if c.LoginDeviceID != nil {
			deviceID = *c.LoginDeviceID
		}
		out = append(out, map[string]any{
			"worker_id": c.WorkerID, "worker_version": c.WorkerVersion, "arch": c.Arch,
			"device_id": deviceID, "hardware": c.Caps.Hardware, "load": load,
			"server_config": c.Caps.ServerConfig, "platform": c.Caps.Platform,
			"ffmpeg_version": c.Caps.FFmpegVersion, "backends": nonNilStrings(c.Caps.Backends),
			"max_jobs": c.MaxJobs, "disc_sources": c.Caps.DiscSources,
			"hw_decoders": nonNilStrings(c.Caps.HWDecoders), "filters": nonNilStrings(c.Caps.Filters),
			"active_jobs": len(c.Jobs), "jobs": jobs, "draining": c.Draining,
			"last_seen_seconds": max(0.0, now.Sub(c.LastSeen).Seconds()),
			"online":            c.fresh(now),
		})
	}
	return out
}

func nonNilStrings(v []string) []string {
	if v == nil {
		return []string{}
	}
	return v
}

func copyMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = v
	}
	return out
}

func sourceRenderRef(ref map[string]any) string {
	return fmt.Sprint(resolveStoredParam("zh-Hans", ref))
}

// --- websocket route ---

func strictNumberEqual(v any, want int) (int, bool) {
	switch x := v.(type) {
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return 0, false
		}
		return int(f), f == float64(want)
	case float64:
		return int(x), x == float64(want)
	case int:
		return x, x == want
	}
	return 0, false
}

func observedBaseURL(r *http.Request) string {
	forwarded := strings.TrimSpace(strings.Split(strings.TrimSpace(r.Header.Get("X-Forwarded-Proto")), ",")[0])
	scheme := ""
	switch forwarded {
	case "http", "https":
		scheme = forwarded
	case "ws":
		scheme = "http"
	case "wss":
		scheme = "https"
	}
	if scheme == "" {
		scheme = "http"
		if r.TLS != nil {
			scheme = "https"
		}
	}
	host := strings.TrimSpace(r.Host)
	if host == "" {
		return ""
	}
	rootPath := strings.TrimRight(strings.TrimSpace(strings.Split(strings.TrimSpace(r.Header.Get("X-Forwarded-Prefix")), ",")[0]), "/")
	return scheme + "://" + host + rootPath
}

func (a *App) handleTranscodeWorkerWS(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	_ = locale
	// Resolve principal before accept; reject reasons are fixed Chinese protocol text.
	var principal *auth.Principal
	token := bearerToken(r)
	if token != "" {
		p, err := a.Auth.VerifyBearerDeviceToken(r.Context(), token, clientAddress(r), r.UserAgent(), true)
		if err == nil && p.Device != nil && p.Device.Scope == "transcode" {
			principal = p
		}
	}
	conn, err := acceptWebSocket(w, r)
	if err != nil {
		writeAppError(w, r, localeFrom(r), apperr.BadRequest("errors.workers.helloInvalid", nil))
		return
	}
	if principal == nil {
		conn.Close(1008, "凭证无效或已被吊销，请在网页「设置 → 设备」重新配对")
		return
	}
	cfg, _ := a.loadRemoteTranscodeConfig(r.Context())
	if !cfg.enabled || len(cfg.issueRefs()) > 0 {
		conn.Close(1008, "服务端尚未启用远程转码，请在网页「应用 → 远程转码」打开开关并确认地址")
		return
	}
	// Hello timeout.
	helloCh := make(chan map[string]any, 1)
	helloErr := make(chan error, 1)
	go func() {
		m, err := conn.ReadJSON()
		if err != nil {
			helloErr <- err
			return
		}
		helloCh <- m
	}()
	var hello map[string]any
	select {
	case hello = <-helloCh:
	case err := <-helloErr:
		_ = err
		_ = conn
		return
	case <-time.After(10 * time.Second):
		conn.Close(1008, i18n.T("zh-Hans", "errors.workers.helloTimeout", map[string]any{}))
		return
	}
	if hello == nil || hello["type"] != "worker.hello" {
		conn.Close(1008, i18n.T("zh-Hans", "errors.workers.helloInvalid", map[string]any{}))
		return
	}
	if _, ok := strictNumberEqual(hello["protocol_version"], remoteWorkerProtocolVersion); !ok {
		conn.Close(1008, i18n.T("zh-Hans", "errors.workers.protocolMismatch", map[string]any{
			"worker": pyStr(hello["protocol_version"]), "server": remoteWorkerProtocolVersion,
		}))
		return
	}
	var deviceID *int64
	if principal.Device != nil {
		id := principal.Device.ID
		deviceID = &id
	}
	var maxJobs *int
	caps := parseWorkerCapabilities(hello["capabilities"])
	if deviceID != nil {
		limit, err := a.ensureWorkerLimit(r.Context(), *deviceID, caps.MaxJobs)
		if err == nil {
			maxJobs = &limit
		}
	}
	connWait := make(chan struct {
		c   *workerConnection
		err error
	}, 1)
	go func() {
		c, err := a.workers.register(conn, hello, observedBaseURL(r), deviceID, maxJobs)
		connWait <- struct {
			c   *workerConnection
			err error
		}{c, err}
	}()
	var wc *workerConnection
	select {
	case res := <-connWait:
		if res.err != nil {
			conn.Close(1008, res.err.Error())
			return
		}
		wc = res.c
	case <-time.After(10 * time.Second):
		conn.Close(1008, "注册超时")
		return
	}
	if principal.Device != nil && principal.Device.Kind == "worker" && principal.Device.Name != wc.WorkerID {
		_, _ = a.DB.SQL.ExecContext(context.Background(), `UPDATE login_device SET name = ?, updated_at = ? WHERE id = ?`,
			wc.WorkerID, formatDBNow(), principal.Device.ID)
	}
	_ = conn.WriteJSON(map[string]any{"type": "worker.accepted", "protocol_version": remoteWorkerProtocolVersion, "max_jobs": wc.MaxJobs})
	workerIP := clientAddress(r)
	workerUA := r.UserAgent()
	bg := context.Background()
	for {
		message, err := conn.ReadJSON()
		if err != nil {
			break
		}
		if wc.LoginDeviceID != nil {
			ref := &auth.DeviceRef{ID: *wc.LoginDeviceID}
			_ = a.Auth.Touch(bg, ref, workerIP, workerUA)
		}
		if message["type"] == "worker.configure" {
			if wc.LoginDeviceID != nil {
				n, ok := strictIntValue(message["max_jobs"])
				if !ok || n < 1 || n > 4 {
					_ = conn.WriteJSON(map[string]any{"type": "worker.config.error", "error": i18n.T("zh-Hans", "errors.workers.maxJobsRange", map[string]any{})})
				} else {
					_ = a.saveWorkerLimit(bg, *wc.LoginDeviceID, n)
				}
			}
			continue
		}
		forwarded := a.workers.handleMessage(wc, message)
		if forwarded != nil {
			if forwarded["type"] == "job.timeline" {
				a.recordWorkerTimeline(forwarded)
			} else {
				a.recordRemoteArtifactFailure(forwarded)
			}
		}
	}
	a.workers.unregister(wc)
}

var _ = utf8.RuneLen
