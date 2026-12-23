package httpapi

import (
	"regexp"
	"strings"
	"sync"
	"time"
)

// playbackClientInfo mirrors movieclaw_playback.events.ClientInfo.
type playbackClientInfo struct {
	Name       string
	DeviceName string
	DeviceID   string
	Version    string
}

var (
	appUserAgentRe    = regexp.MustCompile(`MovieClaw-(iOS|tvOS|macOS|AndroidTV|Android|HarmonyOS)/([0-9A-Za-z._+\-]+)`)
	appSystemRe       = regexp.MustCompile(`\b(iOS|iPadOS|tvOS|macOS|Android) ([0-9.]+)`)
	appHarmonyRe      = regexp.MustCompile(`\b(OpenHarmony|HarmonyOS)[- ]([0-9.]+)`)
	appModelRe        = regexp.MustCompile(`MovieClaw-[^/]+/\S+ \(([^;)]+);`)
	appPlatformClient = map[string][2]string{
		"iOS":       {"MovieClaw iOS", "iPhone"},
		"tvOS":      {"MovieClaw Apple TV", "Apple TV"},
		"macOS":     {"MovieClaw Mac", "Mac"},
		"Android":   {"MovieClaw Android", "Android"},
		"AndroidTV": {"MovieClaw Android TV", "Android TV"},
		"HarmonyOS": {"MovieClaw HarmonyOS", "HarmonyOS"},
	}
)

var uaPlatforms = [][2]string{
	{"iPhone", "iPhone"},
	{"iPad", "iPad"},
	{"Android", "Android"},
	{"Windows", "Windows"},
	{"Macintosh", "macOS"},
	{"CrOS", "ChromeOS"},
	{"Linux", "Linux"},
}

// webClientInfo mirrors playback/watch.web_client_info.
func webClientInfo(deviceID, ua string) playbackClientInfo {
	ua = strings.TrimSpace(ua)
	if m := appUserAgentRe.FindStringSubmatch(ua); m != nil {
		info := appPlatformClient[m[1]]
		device := info[1]
		if m[1] == "iOS" {
			for _, p := range uaPlatforms {
				if strings.Contains(ua, p[0]) {
					device = p[1]
					break
				}
			}
		} else if strings.HasPrefix(m[1], "Android") || m[1] == "HarmonyOS" {
			if mm := appModelRe.FindStringSubmatch(ua); mm != nil {
				if model := strings.TrimSpace(mm[1]); model != "" {
					device = model
				}
			}
		}
		if sys := appSystemRe.FindStringSubmatch(ua); sys != nil {
			device = combineDeviceOS(device, sys[1], sys[2])
		} else if sys := appHarmonyRe.FindStringSubmatch(ua); sys != nil {
			name := sys[1]
			if name == "OpenHarmony" {
				name = "HarmonyOS"
			}
			device = combineDeviceOS(device, name, sys[2])
		}
		return playbackClientInfo{
			Name: info[0], DeviceName: device, DeviceID: deviceID, Version: m[2],
		}
	}
	_, device := describePlaybackUserAgent(ua)
	return playbackClientInfo{
		Name: "MovieClaw Web", DeviceName: device, DeviceID: deviceID,
	}
}

func combineDeviceOS(device, osName, version string) string {
	label := osName + " " + version
	if device == osName {
		return label
	}
	return device + " · " + label
}

// --- activity registry (movieclaw_playback.activity) ---

const (
	activitySessionTTL = 300 * time.Second
	activityEndGrace   = 60 * time.Second
	activityRateWindow = 8 * time.Second
	streamKindPlay     = "play"
	streamKindDownload = "download"
)

type playbackUnitKey struct {
	ItemID  int64
	Season  int64
	Episode int64
}

type playbackSession struct {
	DeviceID         string
	MemberID         int64
	Client           playbackClientInfo
	Unit             playbackUnitKey
	PositionMs       *int64
	Paused           bool
	StartedAt        time.Time
	LastReportAt     time.Time
	LocalStreamed    bool
	BytesTransferred int64
	LastActivity     time.Time
}

type streamSample struct {
	At    time.Time
	Bytes int64
}

type streamMeter struct {
	DeviceID    string
	Kind        string
	MemberID    int64
	Unit        playbackUnitKey
	FileID      *int64
	FileName    string
	SizeBytes   int64
	Client      playbackClientInfo
	StartOffset int64
	ExportID    *string
	StartedAt   time.Time
	BytesSent   int64
	samples     []streamSample
}

func (m *streamMeter) add(count int64) {
	if count <= 0 {
		return
	}
	now := time.Now()
	m.BytesSent += count
	m.samples = append(m.samples, streamSample{At: now, Bytes: count})
	m.prune(now)
}

func (m *streamMeter) prune(now time.Time) {
	i := 0
	for i < len(m.samples) && now.Sub(m.samples[i].At) > activityRateWindow {
		i++
	}
	if i > 0 {
		m.samples = append([]streamSample(nil), m.samples[i:]...)
	}
}

func (m *streamMeter) positionBytes() int64 { return m.StartOffset + m.BytesSent }

func (m *streamMeter) rate(now time.Time) float64 {
	m.prune(now)
	if len(m.samples) == 0 {
		return 0
	}
	var total int64
	for _, s := range m.samples {
		total += s.Bytes
	}
	span := now.Sub(m.samples[0].At).Seconds()
	if span < 1.0 {
		span = 1.0
	}
	return float64(total) / span
}

type playbackActivity struct {
	mu         sync.Mutex
	sessions   map[string]*playbackSession
	meters     []*streamMeter
	endedUntil map[string]time.Time
}

func newPlaybackActivity() *playbackActivity {
	return &playbackActivity{
		sessions:   map[string]*playbackSession{},
		endedUntil: map[string]time.Time{},
	}
}

func (a *playbackActivity) reset() {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.sessions = map[string]*playbackSession{}
	a.meters = nil
	a.endedUntil = map[string]time.Time{}
}

func (a *playbackActivity) endDevice(deviceID string) {
	if a == nil || deviceID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, deviceID)
	a.endedUntil[deviceID] = time.Now().Add(activityEndGrace)
}

func (a *playbackActivity) deviceEnded(deviceID string) bool {
	if a == nil || deviceID == "" {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.deviceEndedLocked(deviceID, time.Now())
}

func (a *playbackActivity) deviceEndedLocked(deviceID string, now time.Time) bool {
	until, ok := a.endedUntil[deviceID]
	if !ok {
		return false
	}
	if !now.Before(until) {
		delete(a.endedUntil, deviceID)
		return false
	}
	return true
}

func (a *playbackActivity) reportStart(deviceID string, memberID int64, client playbackClientInfo, unit playbackUnitKey) {
	if a == nil || deviceID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.endedUntil, deviceID)
	now := time.Now()
	if existing := a.sessions[deviceID]; existing != nil && existing.Unit == unit {
		existing.MemberID = memberID
		existing.Client = client
		existing.LastReportAt = now.UTC()
		existing.LastActivity = now
		return
	}
	a.sessions[deviceID] = &playbackSession{
		DeviceID: deviceID, MemberID: memberID, Client: client, Unit: unit,
		StartedAt: now.UTC(), LastReportAt: now.UTC(), LastActivity: now,
	}
}

func (a *playbackActivity) reportProgress(deviceID string, memberID int64, client playbackClientInfo, unit playbackUnitKey, positionMs *int64, paused *bool) {
	if a == nil || deviceID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if a.deviceEndedLocked(deviceID, now) {
		return
	}
	session := a.sessions[deviceID]
	if session == nil || session.Unit != unit {
		session = &playbackSession{
			DeviceID: deviceID, MemberID: memberID, Client: client, Unit: unit,
			StartedAt: now.UTC(), LastActivity: now,
		}
		a.sessions[deviceID] = session
	}
	if positionMs != nil {
		v := *positionMs
		session.PositionMs = &v
	}
	if paused != nil {
		session.Paused = *paused
	}
	session.LastReportAt = now.UTC()
	session.LastActivity = now
}

func (a *playbackActivity) current(deviceID string) *playbackSession {
	if a == nil || deviceID == "" {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	session := a.sessions[deviceID]
	if session == nil || time.Since(session.LastActivity) > activitySessionTTL {
		return nil
	}
	return session
}

func (a *playbackActivity) hasSession(deviceID string) bool {
	if a == nil {
		return false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	_, ok := a.sessions[deviceID]
	return ok
}

func (a *playbackActivity) restoreSession(deviceID string, memberID int64, client playbackClientInfo, unit playbackUnitKey, positionMs *int64, startedAt *time.Time) {
	if a == nil || deviceID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	if _, ok := a.sessions[deviceID]; ok || a.deviceEndedLocked(deviceID, now) {
		return
	}
	session := &playbackSession{
		DeviceID: deviceID, MemberID: memberID, Client: client, Unit: unit,
		PositionMs: positionMs, LocalStreamed: true, StartedAt: now.UTC(),
		LastReportAt: now.UTC(), LastActivity: now,
	}
	if startedAt != nil {
		session.StartedAt = *startedAt
	}
	a.sessions[deviceID] = session
}

func (a *playbackActivity) reportStop(deviceID string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	delete(a.sessions, deviceID)
}

func (a *playbackActivity) registerStream(deviceID, kind string, memberID int64, unit playbackUnitKey, fileID *int64, fileName string, sizeBytes int64, client playbackClientInfo, startOffset int64, exportID *string) *streamMeter {
	meter := &streamMeter{
		DeviceID: deviceID, Kind: kind, MemberID: memberID, Unit: unit,
		FileID: fileID, FileName: fileName, SizeBytes: sizeBytes, Client: client,
		StartOffset: startOffset, ExportID: exportID, StartedAt: time.Now().UTC(),
	}
	if a == nil {
		return meter
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	a.meters = append(a.meters, meter)
	if kind == streamKindPlay {
		if session := a.sessions[deviceID]; session != nil && session.Unit == unit {
			session.LocalStreamed = true
			session.LastActivity = now
		}
	}
	return meter
}

func (a *playbackActivity) unregisterStream(meter *streamMeter) {
	if a == nil || meter == nil {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	found := -1
	for i, m := range a.meters {
		if m == meter {
			found = i
			break
		}
	}
	if found < 0 {
		return
	}
	a.meters = append(a.meters[:found], a.meters[found+1:]...)
	now := time.Now()
	session := a.sessions[meter.DeviceID]
	if session != nil && meter.Kind == streamKindPlay && meter.BytesSent > 0 {
		if session.Unit == meter.Unit {
			session.BytesTransferred += meter.BytesSent
		}
		session.LocalStreamed = true
		session.LastActivity = now
	}
}

func (a *playbackActivity) snapshot() ([]*playbackSession, []*streamMeter) {
	if a == nil {
		return nil, nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	now := time.Now()
	streamingDevices := map[string]bool{}
	for _, m := range a.meters {
		if m.Kind == streamKindPlay {
			streamingDevices[m.DeviceID] = true
		}
	}
	for deviceID, session := range a.sessions {
		if now.Sub(session.LastActivity) > activitySessionTTL && !streamingDevices[deviceID] {
			delete(a.sessions, deviceID)
			continue
		}
		if !session.LocalStreamed && streamingDevices[deviceID] {
			for _, m := range a.meters {
				if m.DeviceID == deviceID && m.Kind == streamKindPlay && m.Unit == session.Unit {
					session.LocalStreamed = true
					break
				}
			}
		}
	}
	sessions := make([]*playbackSession, 0, len(a.sessions))
	for _, s := range a.sessions {
		sessions = append(sessions, s)
	}
	meters := append([]*streamMeter(nil), a.meters...)
	return sessions, meters
}

func (a *playbackActivity) liveSessionLabel(deviceID string) *string {
	sessions, _ := a.snapshot()
	for _, s := range sessions {
		if s.DeviceID != deviceID {
			continue
		}
		label := s.Client.DeviceName
		if label == "" {
			label = s.Client.Name
		}
		if label == "" {
			label = deviceID
		}
		return &label
	}
	return nil
}
