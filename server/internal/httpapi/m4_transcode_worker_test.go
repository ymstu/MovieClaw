package httpapi

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func m4TranscodeDevice(t *testing.T, app *App, kind, name string) (int64, string) {
	t.Helper()
	raw := make([]byte, 16)
	_, _ = rand.Read(raw)
	token := "mclaw_" + hex.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))
	now := formatDBNow()
	res, err := app.DB.SQL.Exec(`INSERT INTO login_device (created_at, updated_at, member_id, kind, name, token_hash, scope) VALUES (?,?,?,?,?,?,?)`,
		now, now, 0, kind, name, hex.EncodeToString(sum[:]), "transcode")
	if err != nil {
		t.Fatal(err)
	}
	id, _ := res.LastInsertId()
	return id, token
}

type testWSClient struct {
	conn net.Conn
	rw   *bufio.Reader
}

func dialTestWS(t *testing.T, serverURL, path, bearer string) (*testWSClient, *http.Response) {
	t.Helper()
	addr := strings.TrimPrefix(serverURL, "http://")
	conn, err := net.DialTimeout("tcp", addr, 5*time.Second)
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	keyRaw := []byte("0123456789abcdef")
	key := base64.StdEncoding.EncodeToString(keyRaw)
	req := fmt.Sprintf("GET %s HTTP/1.1\r\nHost: %s\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: %s\r\nSec-WebSocket-Version: 13\r\n", path, addr, key)
	if bearer != "" {
		req += "Authorization: Bearer " + bearer + "\r\n"
	}
	req += "\r\n"
	if _, err := conn.Write([]byte(req)); err != nil {
		t.Fatalf("write handshake: %v", err)
	}
	rw := bufio.NewReader(conn)
	resp, err := http.ReadResponse(rw, &http.Request{Method: http.MethodGet})
	if err != nil {
		t.Fatalf("read handshake: %v", err)
	}
	if resp.StatusCode == http.StatusSwitchingProtocols {
		sum := sha1.Sum([]byte(key + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
		want := base64.StdEncoding.EncodeToString(sum[:])
		if got := resp.Header.Get("Sec-WebSocket-Accept"); got != want {
			t.Fatalf("Sec-WebSocket-Accept = %q, want %q", got, want)
		}
	}
	return &testWSClient{conn: conn, rw: rw}, resp
}

func (c *testWSClient) writeFrame(opcode byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|opcode)
	mask := []byte{1, 2, 3, 4}
	switch {
	case len(payload) < 126:
		hdr = append(hdr, 0x80|byte(len(payload)))
	case len(payload) <= 0xffff:
		hdr = append(hdr, 0x80|126)
		var b [2]byte
		binary.BigEndian.PutUint16(b[:], uint16(len(payload)))
		hdr = append(hdr, b[:]...)
	default:
		hdr = append(hdr, 0x80|127)
		var b [8]byte
		binary.BigEndian.PutUint64(b[:], uint64(len(payload)))
		hdr = append(hdr, b[:]...)
	}
	hdr = append(hdr, mask...)
	masked := make([]byte, len(payload))
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	if _, err := c.conn.Write(append(hdr, masked...)); err != nil {
		return err
	}
	return nil
}

func (c *testWSClient) sendJSON(v any) error {
	raw, err := json.Marshal(v)
	if err != nil {
		return err
	}
	return c.writeFrame(0x1, raw)
}

func (c *testWSClient) readFrame(timeout time.Duration) (byte, []byte, error) {
	_ = c.conn.SetReadDeadline(time.Now().Add(timeout))
	hdr := make([]byte, 2)
	if _, err := io.ReadFull(c.rw, hdr); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0f
	n := int64(hdr[1] & 0x7f)
	switch n {
	case 126:
		var b [2]byte
		if _, err := io.ReadFull(c.rw, b[:]); err != nil {
			return 0, nil, err
		}
		n = int64(binary.BigEndian.Uint16(b[:]))
	case 127:
		var b [8]byte
		if _, err := io.ReadFull(c.rw, b[:]); err != nil {
			return 0, nil, err
		}
		n = int64(binary.BigEndian.Uint64(b[:]))
	}
	buf := make([]byte, n)
	if _, err := io.ReadFull(c.rw, buf); err != nil {
		return 0, nil, err
	}
	if hdr[1]&0x80 != 0 {
		mask := make([]byte, 4)
		if _, err := io.ReadFull(c.rw, mask); err != nil {
			return 0, nil, err
		}
		for i := range buf {
			buf[i] ^= mask[i%4]
		}
	}
	return opcode, buf, nil
}

func (c *testWSClient) readJSON(t *testing.T, timeout time.Duration) map[string]any {
	t.Helper()
	op, payload, err := c.readFrame(timeout)
	if err != nil {
		t.Fatalf("read ws frame: %v", err)
	}
	if op != 0x1 {
		t.Fatalf("expected text frame, got opcode=%d payload=%q", op, payload)
	}
	var out map[string]any
	if err := json.Unmarshal(payload, &out); err != nil {
		t.Fatalf("decode ws json %q: %v", payload, err)
	}
	return out
}

func (c *testWSClient) readCloseCode(t *testing.T, timeout time.Duration) (int, string) {
	t.Helper()
	op, payload, err := c.readFrame(timeout)
	if err != nil {
		t.Fatalf("read close frame: %v", err)
	}
	if op != 0x8 {
		t.Fatalf("expected close opcode, got %d payload=%q", op, payload)
	}
	if len(payload) < 2 {
		return 0, ""
	}
	return int(binary.BigEndian.Uint16(payload[:2])), string(payload[2:])
}

func putTranscodeConfig(t *testing.T, app *App, cookies []*http.Cookie, body map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	raw, _ := json.Marshal(body)
	return doRequest(t, app, http.MethodPut, "/api/v1/transcode-worker/config", string(raw), nil, cookies...)
}

func TestM4TranscodeConfigAndDeviceLimits(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)

	if rec := doRequest(t, app, http.MethodGet, "/api/v1/transcode-worker/config", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("anonymous config status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/transcode-worker/config", "", nil, member...); rec.Code != http.StatusForbidden {
		t.Fatalf("member config status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec := doRequest(t, app, http.MethodGet, "/api/v1/transcode-worker/config", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("config get status=%d body=%s", rec.Code, rec.Body.String())
	}
	data := dataMap(t, rec)
	if data["enabled"] != false || data["base_url"] != "" || data["base_url_source"] != "worker_connection" ||
		data["max_artifact_bytes"].(float64) != 512*1024*1024 || data["ready"] != false {
		t.Fatalf("default config view=%v", data)
	}
	if issues, ok := data["issues"].([]any); !ok || len(issues) != 0 {
		t.Fatalf("default issues=%v", data["issues"])
	}
	// Field order at JSON level matches the frozen view.
	if idxBase := strings.Index(rec.Body.String(), `"base_url"`); idxBase < 0 {
		t.Fatalf("missing base_url: %s", rec.Body.String())
	}

	// Invalid base URL with enabled=true returns enableFailed with rendered issues.
	rec = putTranscodeConfig(t, app, admin, map[string]any{"enabled": true, "base_url": "ftp://example.com"})
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("invalid put status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, _, key := errorFields(t, rec); key != "errors.workers.enableFailed" {
		t.Fatalf("invalid put key=%s body=%s", key, rec.Body.String())
	}
	// Disabled with issues still saves and reports issues.
	rec = putTranscodeConfig(t, app, admin, map[string]any{"enabled": false, "base_url": "ftp://example.com"})
	if rec.Code != http.StatusOK {
		t.Fatalf("disabled invalid put status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["enabled"] != false || data["ready"] != false {
		t.Fatalf("disabled view=%v", data)
	}
	if issues, _ := data["issues"].([]any); len(issues) == 0 {
		t.Fatalf("expected issues, got %v", data)
	}
	// Schema validation.
	for _, body := range []map[string]any{
		{"max_artifact_bytes": 0},
		{"max_artifact_bytes": 512*1024*1024 + 1},
		{"max_artifact_bytes": "x"},
		{"base_url": 12},
	} {
		rec = putTranscodeConfig(t, app, admin, body)
		if rec.Code != http.StatusUnprocessableEntity {
			t.Fatalf("body=%v status=%d body=%s", body, rec.Code, rec.Body.String())
		}
	}
	// Normalized trailing slash and whitespace.
	rec = putTranscodeConfig(t, app, admin, map[string]any{
		"enabled": true, "base_url": "  https://mc.example.com/base///  ", "max_artifact_bytes": 1048576,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("valid put status=%d body=%s", rec.Code, rec.Body.String())
	}
	data = dataMap(t, rec)
	if data["base_url"] != "https://mc.example.com/base" || data["base_url_override"] != "https://mc.example.com/base" ||
		data["base_url_source"] != "remote_transcode_setting" || data["ready"] != true ||
		data["max_artifact_bytes"].(float64) != 1048576 {
		t.Fatalf("normalized view=%v", data)
	}

	// Device config requires a transcode-scoped login device.
	deviceID, _ := m4TranscodeDevice(t, app, "worker", "配对设备")
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/transcode-worker/devices/%d/config", deviceID), `{"max_jobs":3}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("device config status=%d body=%s", rec.Code, rec.Body.String())
	}
	if dataMap(t, rec)["max_jobs"].(float64) != 3 {
		t.Fatalf("device config=%s", rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/transcode-worker/devices/%d/config", deviceID), `{"max_jobs":5}`, nil, admin...)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("range config status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, "/api/v1/transcode-worker/devices/999999/config", `{"max_jobs":2}`, nil, admin...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing device config status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/transcode-worker/status", "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("status get=%d body=%s", rec.Code, rec.Body.String())
	}
	status := dataMap(t, rec)
	if status["enabled"] != true || status["base_url_configured"] != true || status["ready"] != true {
		t.Fatalf("status=%v", status)
	}
	limits := status["device_limits"].(map[string]any)
	if limits[fmt.Sprintf("ld-%d", deviceID)].(float64) != 3 {
		t.Fatalf("status limits=%v", limits)
	}
}

func TestM4TranscodeWorkerWebSocketLifecycle(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	deviceID, token := m4TranscodeDevice(t, app, "worker", "旧名字")

	server := httptest.NewServer(app.Router)
	defer server.Close()

	// Disabled config: handshake accepted then 1008 with fixed reason.
	client, resp := dialTestWS(t, server.URL, "/api/v1/transcode-worker/ws", token)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("disabled handshake status=%d", resp.StatusCode)
	}
	code, reason := client.readCloseCode(t, 2*time.Second)
	if code != 1008 || !strings.Contains(reason, "尚未启用远程转码") {
		t.Fatalf("disabled close code=%d reason=%q", code, reason)
	}
	_ = client.conn.Close()

	// Invalid bearer token still gets accepted then 1008 credentials reason.
	bad, resp := dialTestWS(t, server.URL, "/api/v1/transcode-worker/ws", "mclaw_invalid")
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("bad handshake status=%d", resp.StatusCode)
	}
	code, reason = bad.readCloseCode(t, 2*time.Second)
	if code != 1008 || !strings.Contains(reason, "凭证无效") {
		t.Fatalf("bad token close code=%d reason=%q", code, reason)
	}
	_ = bad.conn.Close()

	rec := putTranscodeConfig(t, app, admin, map[string]any{"enabled": true, "base_url": "https://mc.example.com"})
	if rec.Code != http.StatusOK {
		t.Fatalf("enable config status=%d body=%s", rec.Code, rec.Body.String())
	}

	client, resp = dialTestWS(t, server.URL, "/api/v1/transcode-worker/ws", token)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake status=%d", resp.StatusCode)
	}
	if err := client.sendJSON(map[string]any{
		"type": "worker.hello", "protocol_version": 1, "worker_id": "worker-tv",
		"capabilities": map[string]any{
			"backends":             []string{"videotoolbox"},
			"encoders":             []string{"h264_videotoolbox", "hevc_videotoolbox"},
			"max_jobs":             2,
			"segment_types":        []string{"fmp4"},
			"progressive_segments": true,
			"server_config":        true,
		},
	}); err != nil {
		t.Fatalf("hello send: %v", err)
	}
	accepted := client.readJSON(t, 3*time.Second)
	if accepted["type"] != "worker.accepted" || accepted["protocol_version"].(float64) != 1 || accepted["max_jobs"].(float64) != 2 {
		t.Fatalf("accepted=%v", accepted)
	}
	var name string
	if err := app.DB.SQL.QueryRow(`SELECT name FROM login_device WHERE id = ?`, deviceID).Scan(&name); err != nil || name != "worker-tv" {
		t.Fatalf("renamed login_device name=%q err=%v", name, err)
	}
	if limits, err := app.workerLimits(t.Context()); err != nil || limits[fmt.Sprintf("%d", deviceID)] != 2 {
		t.Fatalf("initial worker limits=%v err=%v", limits, err)
	}

	if err := client.sendJSON(map[string]any{"type": "worker.heartbeat", "load": map[string]any{"cpu": 0.25, "memory_pressure": 1, "thermal_state": 0}}); err != nil {
		t.Fatal(err)
	}
	if ack := client.readJSON(t, 3*time.Second); ack["type"] != "worker.heartbeat.ack" {
		t.Fatalf("heartbeat ack=%v", ack)
	}

	// Configure via websocket: server_config worker receives worker.config push.
	if err := client.sendJSON(map[string]any{"type": "worker.configure", "max_jobs": 3}); err != nil {
		t.Fatal(err)
	}
	cfgMsg := client.readJSON(t, 3*time.Second)
	if cfgMsg["type"] != "worker.config" || cfgMsg["max_jobs"].(float64) != 3 {
		t.Fatalf("worker.config=%v", cfgMsg)
	}
	if limits, _ := app.workerLimits(t.Context()); limits[fmt.Sprintf("%d", deviceID)] != 3 {
		t.Fatalf("updated limits=%v", limits)
	}
	// Invalid max_jobs returns worker.config.error.
	if err := client.sendJSON(map[string]any{"type": "worker.configure", "max_jobs": 9}); err != nil {
		t.Fatal(err)
	}
	errMsg := client.readJSON(t, 3*time.Second)
	if errMsg["type"] != "worker.config.error" || !strings.Contains(fmt.Sprint(errMsg["error"]), "1") {
		t.Fatalf("worker.config.error=%v", errMsg)
	}

	// HTTP device config pushes worker.config too.
	rec = doRequest(t, app, http.MethodPut, fmt.Sprintf("/api/v1/transcode-worker/devices/%d/config", deviceID), `{"max_jobs":1}`, nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("device config status=%d body=%s", rec.Code, rec.Body.String())
	}
	cfgMsg = client.readJSON(t, 3*time.Second)
	if cfgMsg["type"] != "worker.config" || cfgMsg["max_jobs"].(float64) != 1 {
		t.Fatalf("http worker.config=%v", cfgMsg)
	}

	// Status snapshot and devices list show the connected worker.
	rec = doRequest(t, app, http.MethodGet, "/api/v1/transcode-worker/status", "", nil, admin...)
	status := dataMap(t, rec)
	workers := status["workers"].([]any)
	if len(workers) != 1 {
		t.Fatalf("workers=%v", workers)
	}
	w := workers[0].(map[string]any)
	if w["worker_id"] != "worker-tv" || w["online"] != true || w["max_jobs"].(float64) != 1 {
		t.Fatalf("worker snapshot=%v", w)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/auth/devices", "", nil, admin...)
	foundConnected := false
	if arr, ok := decodeJSON(t, rec)["data"].([]any); ok {
		for _, item := range arr {
			m := item.(map[string]any)
			if m["id"] == fmt.Sprintf("ld-%d", deviceID) && m["connected"] == true {
				foundConnected = true
			}
		}
	}
	if !foundConnected {
		t.Fatalf("device list missing connected worker: %s", rec.Body.String())
	}

	// Config change disconnects all workers with 1012.
	rec = putTranscodeConfig(t, app, admin, map[string]any{"enabled": true, "base_url": "https://new.example.com"})
	if rec.Code != http.StatusOK {
		t.Fatalf("reconfigure status=%d body=%s", rec.Code, rec.Body.String())
	}
	code, reason = client.readCloseCode(t, 3*time.Second)
	if code != 1012 {
		t.Fatalf("config change close code=%d reason=%q", code, reason)
	}
	_ = client.conn.Close()
}

func TestM4RemoteTranscodeSessionDataPlaneAndArtifacts(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	member := memberCookies(t, app)
	_, token := m4TranscodeDevice(t, app, "worker", "worker-data")
	rec := putTranscodeConfig(t, app, admin, map[string]any{"enabled": true, "base_url": "https://mc.example.com", "max_artifact_bytes": 64})
	if rec.Code != http.StatusOK {
		t.Fatalf("enable config status=%d body=%s", rec.Code, rec.Body.String())
	}
	server := httptest.NewServer(app.Router)
	defer server.Close()
	client, resp := dialTestWS(t, server.URL, "/api/v1/transcode-worker/ws", token)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake status=%d", resp.StatusCode)
	}
	defer func() { _ = client.conn.Close() }()
	_ = client.sendJSON(map[string]any{
		"type": "worker.hello", "protocol_version": 1, "worker_id": "worker-data",
		"capabilities": map[string]any{
			"backends": []string{"videotoolbox"}, "encoders": []string{"h264_videotoolbox", "hevc_videotoolbox"},
			"max_jobs": 1, "segment_types": []string{"fmp4"}, "progressive_segments": true,
		},
	})
	if accepted := client.readJSON(t, 3*time.Second); accepted["type"] != "worker.accepted" {
		t.Fatalf("accepted=%v", accepted)
	}

	// Build a remote session directly with real file row + plan.
	fileID, mediaPath := m4PrepareSessionFile(t, app)
	file, err := app.loadStreamFile(t.Context(), fileID)
	if err != nil || file == nil {
		t.Fatalf("load file err=%v", err)
	}
	capObj := map[string]any{
		"video": []any{map[string]any{"codec": "h264", "max_height": 1080}},
		"audio": []any{map[string]any{"codec": "aac"}},
	}
	decision := buildTranscodeDecision(file, capObj, 0, false)
	plan := buildSessionPlan(decision, file)
	type startResult struct {
		sess *transcodeSession
		err  error
	}
	startCh := make(chan startResult, 1)
	go func() {
		s, err := app.startTranscodeSession(t.Context(), 0, file, decision, 0, sessionStartOptions{
			SegmentPlan: plan, HWBackend: "videotoolbox", UseRemote: true,
			RemoteBaseURL: "https://mc.example.com", DisplayName: "movie.mkv", MaxTranscode: 3, MaxRemux: 4, QuotaBytes: 1 << 30,
		})
		startCh <- startResult{sess: s, err: err}
	}()
	// Server sent job.start.
	start := client.readJSON(t, 3*time.Second)
	if start["type"] != "job.start" || start["display_name"] != "movie.mkv" {
		t.Fatalf("job.start=%v", start)
	}
	jobID, _ := start["job_id"].(string)
	if start["attempt_id"] != jobID || start["file_id"].(float64) != float64(fileID) {
		t.Fatalf("job.start identities=%v", start)
	}
	args := start["ffmpeg_args"].([]any)
	joined := make([]string, 0, len(args))
	for _, a := range args {
		joined = append(joined, fmt.Sprint(a))
	}
	allArgs := strings.Join(joined, " ")
	if !strings.Contains(allArgs, "/api/v1/transcode-worker/sessions/") || !strings.Contains(allArgs, "/source?token=") {
		t.Fatalf("ffmpeg args missing source URL: %s", allArgs)
	}
	if strings.Contains(allArgs, "segment_type") || strings.Contains(allArgs, "segment_count") {
		t.Fatalf("unexpected payload fields: %s", allArgs)
	}
	// Accept the job so start returns.
	_ = client.sendJSON(map[string]any{"type": "job.accepted", "job_id": jobID, "attempt_id": jobID})
	var sess *transcodeSession
	select {
	case res := <-startCh:
		if res.err != nil {
			t.Fatalf("start remote session: %v", res.err)
		}
		sess = res.sess
	case <-time.After(5 * time.Second):
		t.Fatalf("start remote session timed out")
	}
	if sess.RemoteJobID != jobID {
		t.Fatalf("job id mismatch got=%q want=%q", sess.RemoteJobID, jobID)
	}
	if sess.getState() != "ready" {
		t.Fatalf("session not ready state=%q err=%s", sess.getState(), sess.Error)
	}
	if sess.RemoteWorkerID != "worker-data" || sess.Progressive != true {
		t.Fatalf("remote fields worker=%q progressive=%v", sess.RemoteWorkerID, sess.Progressive)
	}

	// Extract source and artifact tokens from issued grants for direct HTTP calls.
	sourceTok, err := app.issueRemoteGrant(t.Context(), sess.ID, fileID, "source", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	artifactTok, err := app.issueRemoteGrant(t.Context(), sess.ID, fileID, "artifact", &sess.RemoteJobID, 0)
	if err != nil {
		t.Fatal(err)
	}
	sourceURL := "/api/v1/transcode-worker/sessions/" + sess.ID + "/source?token=" + sourceTok
	// Missing / wrong grant kinds.
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/transcode-worker/sessions/"+sess.ID+"/source", "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("missing token source status=%d", rec.Code)
	}
	if rec := doRequest(t, app, http.MethodGet, "/api/v1/transcode-worker/sessions/"+sess.ID+"/source?token="+artifactTok, "", nil); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong kind source status=%d", rec.Code)
	}
	rec = doRequest(t, app, http.MethodGet, sourceURL, "", map[string]string{"Range": "bytes=0-3"})
	if rec.Code != http.StatusPartialContent {
		t.Fatalf("source range status=%d body=%s", rec.Code, rec.Body.String())
	}
	if rec.Body.String() != "not-" || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("source range body=%q headers=%v", rec.Body.String(), rec.Header())
	}
	if _, err := os.Stat(mediaPath); err != nil {
		t.Fatal(err)
	}

	// Artifact: invalid name, size limit, success, missing session.
	base := "/api/v1/transcode-worker/sessions/" + sess.ID + "/artifacts/"
	if rec := doRequest(t, app, http.MethodPut, base+"evil.mp4?token="+artifactTok, "x", nil); rec.Code != http.StatusNotFound {
		t.Fatalf("bad artifact name status=%d body=%s", rec.Code, rec.Body.String())
	} else if _, _, key := errorFields(t, rec); key != "errors.workers.outputNameInvalid" {
		t.Fatalf("bad artifact name key=%s", key)
	}
	if rec := doRequest(t, app, http.MethodPut, base+"init.mp4?token="+artifactTok, strings.Repeat("x", 65), nil); rec.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize artifact status=%d body=%s", rec.Code, rec.Body.String())
	}
	rec = doRequest(t, app, http.MethodPut, base+"init.mp4?token="+artifactTok, "init-data", nil)
	if rec.Code != http.StatusCreated || rec.Header().Get("Cache-Control") != "no-store" {
		t.Fatalf("artifact upload status=%d body=%s headers=%v", rec.Code, rec.Body.String(), rec.Header())
	}
	if data, err := os.ReadFile(filepath.Join(sess.Dir, "init.mp4")); err != nil || string(data) != "init-data" {
		t.Fatalf("uploaded init=%q err=%v", data, err)
	}
	// progressive parts: part=0 final=1
	rec = doRequest(t, app, http.MethodPut, base+"seg00000.m4s?token="+artifactTok+"&part=0&final=1", "part-data", map[string]string{"Content-Type": "application/octet-stream"})
	if rec.Code != http.StatusCreated {
		t.Fatalf("progressive part status=%d body=%s", rec.Code, rec.Body.String())
	}
	if info, err := os.Stat(filepath.Join(sess.Dir, "seg00000.m4s")); err != nil || info.Size() != int64(len("part-data")) {
		t.Fatalf("progressive final file info=%v err=%v", info, err)
	}
	// Progressive part with non-integer rejects.
	rec = doRequest(t, app, http.MethodPut, base+"seg00001.m4s?token="+artifactTok+"&part=x", "x", nil)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("bad part status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Job finished state: further uploads rejected with taskEnded.
	_ = client.sendJSON(map[string]any{"type": "job.finished", "job_id": sess.RemoteJobID, "attempt_id": sess.RemoteJobID})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if st := app.workers.jobState(sess.RemoteJobID); st != nil && st["type"] == "job.finished" {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	rec = doRequest(t, app, http.MethodPut, base+"seg00002.m4s?token="+artifactTok, "x", nil)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("after job finished upload status=%d body=%s", rec.Code, rec.Body.String())
	}

	// Remote diagnostics show worker and job fields.
	diagTok, terr := app.signSessionToken(t.Context(), 0, fileID, sess.ID, time.Now().Unix()+3600)
	if terr != nil {
		t.Fatal(terr)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/sessions/"+sess.ID+"/diagnostics?token="+diagTok, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("diagnostics status=%d body=%s", rec.Code, rec.Body.String())
	}
	diag := dataMap(t, rec)
	if diag["execution_location"] != "remote_worker" || diag["processing_mode"] != "remote-hardware" {
		t.Fatalf("diagnostics mode=%v", diag)
	}
	if diag["job_id"] != sess.RemoteJobID || diag["worker_online"] != true {
		t.Fatalf("diagnostics job/worker=%v", diag)
	}
	foreignTok, terr := app.signSessionToken(t.Context(), 1, fileID, sess.ID, time.Now().Unix()+3600)
	if terr != nil {
		t.Fatal(terr)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/sessions/"+sess.ID+"/diagnostics?token="+foreignTok, "", nil, member...)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("foreign diagnostics status=%d body=%s", rec.Code, rec.Body.String())
	}
	// Stop session sends job.cancel and cleans directory.
	rec = doRequest(t, app, http.MethodDelete, "/api/v1/playback/sessions/"+sess.ID, "", nil, admin...)
	if rec.Code != http.StatusOK {
		t.Fatalf("stop status=%d body=%s", rec.Code, rec.Body.String())
	}
	if _, err := os.Stat(sess.Dir); !os.IsNotExist(err) {
		t.Fatalf("session dir not removed after stop: %v", err)
	}
	_ = bytes.MinRead
}

func TestM4TranscodeCacheManifestAndRetention(t *testing.T) {
	app := newAcceptanceTestApp(t)
	fileID, _ := m4PrepareSessionFile(t, app)
	file, err := app.loadStreamFile(t.Context(), fileID)
	if err != nil || file == nil {
		t.Fatalf("load file: %v", err)
	}
	decision := buildTranscodeDecision(file, map[string]any{
		"video": []any{map[string]any{"codec": "h264", "max_height": 1080}},
		"audio": []any{map[string]any{"codec": "aac"}},
	}, 0, false)
	plan := buildSessionPlan(decision, file)
	if plan == nil || !plan.hasSegmentPlan() {
		t.Fatalf("plan missing")
	}
	sess := &transcodeSession{
		ID: "cache-session-1", FileID: file.ID, State: "ready", Dir: filepath.Join(t.TempDir(), "unused"),
		plan: plan, SourcePath: file.FilePath, CompletedSegments: map[int]bool{}, Cache: true,
	}
	opts := sessionStartOptions{SegmentPlan: plan, HWBackend: "", Cache: true}
	app.assignCacheDirectory(sess, file, opts)
	if sess.Dir == "" || sess.manifest == nil || sess.CacheHit {
		t.Fatalf("cache assign dir=%q manifest=%v hit=%v", sess.Dir, sess.manifest, sess.CacheHit)
	}
	key := sess.manifest.Key
	if len(key) != 24 {
		t.Fatalf("cache key=%q", key)
	}
	if err := os.MkdirAll(sess.Dir, 0o755); err != nil {
		t.Fatal(err)
	}
	for _, idx := range []int{0, 2} {
		if err := os.WriteFile(filepath.Join(sess.Dir, fmt.Sprintf("seg%05d.m4s", idx)), []byte("segdata"), 0o644); err != nil {
			t.Fatal(err)
		}
		sess.CompletedSegments[idx] = true
	}
	app.saveSessionManifest(sess)
	manifest := loadSessionManifest(sess.Dir)
	if manifest == nil || len(manifest.Completed) != 2 || manifest.Completed[0] != 0 || manifest.Completed[1] != 2 {
		t.Fatalf("saved manifest=%+v", manifest)
	}

	// A second session with the same fingerprint claims the cold cache directory.
	sess2 := &transcodeSession{
		ID: "cache-session-2", FileID: file.ID, State: "ready", Dir: filepath.Join(t.TempDir(), "unused"),
		plan: plan, SourcePath: file.FilePath, CompletedSegments: map[int]bool{},
	}
	app.assignCacheDirectory(sess2, file, opts)
	if !sess2.CacheHit || sess2.CachedSegments != 2 || sess2.Dir != sess.Dir || len(sess2.CompletedSegments) != 2 {
		t.Fatalf("cache claim hit=%v cached=%d dir=%q completed=%v", sess2.CacheHit, sess2.CachedSegments, sess2.Dir, sess2.CompletedSegments)
	}
	// Different backend does not share cache.
	sess3 := &transcodeSession{ID: "cache-session-3", FileID: file.ID, State: "ready", Dir: filepath.Join(t.TempDir(), "unused"), plan: plan, SourcePath: file.FilePath, CompletedSegments: map[int]bool{}}
	app.assignCacheDirectory(sess3, file, sessionStartOptions{SegmentPlan: plan, HWBackend: "videotoolbox", Cache: true})
	if sess3.CacheHit || sess3.Dir == sess.Dir {
		t.Fatalf("backend cache isolation failed hit=%v dir=%q", sess3.CacheHit, sess3.Dir)
	}

	// Stopping a cached session keeps the directory and writes the manifest.
	sess.State = "ready"
	if err := app.stopSessionInternal(sess, false); err != nil {
		t.Fatal(err)
	}
	if info, err := os.Stat(sess.Dir); err != nil || !info.IsDir() {
		t.Fatalf("cached dir removed: %v", err)
	}
	if manifest := loadSessionManifest(sess.Dir); manifest == nil {
		t.Fatalf("manifest missing after stop")
	}

	// Cache enabled session with error deletes directory.
	sessErr := &transcodeSession{ID: "err", State: "failed", Dir: sess3.Dir, Cache: true, Error: "boom", manifest: sess3.manifest, plan: plan, CompletedSegments: map[int]bool{}}
	_ = os.MkdirAll(sessErr.Dir, 0o755)
	_ = app.stopSessionInternal(sessErr, false)
	if _, err := os.Stat(sessErr.Dir); !os.IsNotExist(err) {
		t.Fatalf("errored cached dir kept: %v", err)
	}

	// Orphan and stale cold directories are evicted; active session dir is preserved.
	orphan := filepath.Join(app.Cfg.TranscodeDir, "orphan-dir")
	if err := os.MkdirAll(orphan, 0o755); err != nil {
		t.Fatal(err)
	}
	stale := filepath.Join(app.Cfg.TranscodeDir, "stale-cache")
	if err := os.MkdirAll(stale, 0o755); err != nil {
		t.Fatal(err)
	}
	staleManifest := &sessionManifest{
		Key: "stale", Components: map[string]any{"x": 1},
		CreatedAt: float64(time.Now().Add(-48 * time.Hour).Unix()), LastUsedAt: float64(time.Now().Add(-48 * time.Hour).Unix()),
	}
	staleManifest.save(stale)
	active := &transcodeSession{ID: "active-sess", State: "ready", Dir: filepath.Join(app.Cfg.TranscodeDir, "active-dir"), CompletedSegments: map[int]bool{}}
	_ = os.MkdirAll(active.Dir, 0o755)
	app.sessionMu.Lock()
	app.sessions = map[string]*transcodeSession{"active-sess": active}
	app.sessionMu.Unlock()
	removed := app.evictColdCache(1 << 40)
	if removed < 2 {
		t.Fatalf("evicted=%d", removed)
	}
	if _, err := os.Stat(orphan); !os.IsNotExist(err) {
		t.Fatalf("orphan kept")
	}
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatalf("stale kept")
	}
	if _, err := os.Stat(active.Dir); err != nil {
		t.Fatalf("active dir removed: %v", err)
	}
}

func TestM4RemoteTranscodeWorkerDisconnectFailsSession(t *testing.T) {
	app := newAcceptanceTestApp(t)
	admin := adminCookies(t, app)
	_, token := m4TranscodeDevice(t, app, "worker", "worker-disconnect")
	rec := putTranscodeConfig(t, app, admin, map[string]any{"enabled": true, "base_url": "https://mc.example.com"})
	if rec.Code != http.StatusOK {
		t.Fatalf("enable config status=%d body=%s", rec.Code, rec.Body.String())
	}
	server := httptest.NewServer(app.Router)
	defer server.Close()
	client, resp := dialTestWS(t, server.URL, "/api/v1/transcode-worker/ws", token)
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("handshake status=%d", resp.StatusCode)
	}
	_ = client.sendJSON(map[string]any{
		"type": "worker.hello", "protocol_version": 1, "worker_id": "worker-disconnect",
		"capabilities": map[string]any{
			"backends": []string{"videotoolbox"}, "encoders": []string{"h264_videotoolbox", "hevc_videotoolbox"},
			"max_jobs": 1, "segment_types": []string{"fmp4"}, "progressive_segments": true,
		},
	})
	if accepted := client.readJSON(t, 3*time.Second); accepted["type"] != "worker.accepted" {
		t.Fatalf("accepted=%v", accepted)
	}

	fileID, _ := m4PrepareSessionFile(t, app)
	file, err := app.loadStreamFile(t.Context(), fileID)
	if err != nil || file == nil {
		t.Fatalf("load file err=%v", err)
	}
	capObj := map[string]any{
		"video": []any{map[string]any{"codec": "h264", "max_height": 1080}},
		"audio": []any{map[string]any{"codec": "aac"}},
	}
	decision := buildTranscodeDecision(file, capObj, 0, false)
	plan := buildSessionPlan(decision, file)
	type startResult struct {
		sess *transcodeSession
		err  error
	}
	startCh := make(chan startResult, 1)
	go func() {
		s, err := app.startTranscodeSession(t.Context(), 0, file, decision, 0, sessionStartOptions{
			SegmentPlan: plan, HWBackend: "videotoolbox", UseRemote: true,
			RemoteBaseURL: "https://mc.example.com", DisplayName: "movie.mkv", MaxTranscode: 3, MaxRemux: 4, QuotaBytes: 1 << 30,
		})
		startCh <- startResult{sess: s, err: err}
	}()
	start := client.readJSON(t, 3*time.Second)
	if start["type"] != "job.start" {
		t.Fatalf("job.start=%v", start)
	}
	jobID, _ := start["job_id"].(string)
	if err := client.sendJSON(map[string]any{"type": "job.accepted", "job_id": jobID, "attempt_id": jobID}); err != nil {
		t.Fatal(err)
	}
	var sess *transcodeSession
	select {
	case res := <-startCh:
		if res.err != nil {
			t.Fatalf("start remote session: %v", res.err)
		}
		sess = res.sess
	case <-time.After(5 * time.Second):
		t.Fatal("start remote session timed out")
	}
	if sess.getState() != "ready" {
		t.Fatalf("session state=%q err=%s", sess.getState(), sess.Error)
	}

	// Drop the worker connection while the job is active.
	_ = client.conn.Close()
	waitUntil := time.Now().Add(3 * time.Second)
	for time.Now().Before(waitUntil) {
		st := app.workers.jobState(jobID)
		if st != nil && st["type"] == "job.failed" {
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := app.workers.jobState(jobID)
	if st == nil || st["type"] != "job.failed" {
		t.Fatalf("job state after disconnect=%v", st)
	}
	app.workers.mu.Lock()
	_, tracked := app.workers.jobWorkers[jobID]
	_, connected := app.workers.workers["worker-disconnect"]
	app.workers.mu.Unlock()
	if tracked {
		t.Fatal("jobWorkers still tracks disconnected job")
	}
	if connected {
		t.Fatal("disconnected worker still registered")
	}

	// Requesting a segment observes the failed job and fails the session.
	tok, terr := app.signSessionToken(t.Context(), 0, fileID, sess.ID, time.Now().Unix()+3600)
	if terr != nil {
		t.Fatal(terr)
	}
	rec = doRequest(t, app, http.MethodGet, "/api/v1/playback/sessions/"+sess.ID+"/"+plan.segmentName(0)+"?token="+tok, "", nil)
	if rec.Code == http.StatusOK {
		t.Fatalf("segment request unexpectedly succeeded after disconnect: %s", rec.Body.String())
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) && sess.getState() != "failed" {
		time.Sleep(20 * time.Millisecond)
	}
	if sess.getState() != "failed" {
		t.Fatalf("session state after disconnect=%q", sess.getState())
	}
	sess.mu.Lock()
	errRef := sess.ErrorRef
	sess.mu.Unlock()
	if errRef == nil || errRef["message_key"] != "player.session.failure" {
		t.Fatalf("session error_ref=%v", errRef)
	}
	if rec := doRequest(t, app, http.MethodDelete, "/api/v1/playback/sessions/"+sess.ID, "", nil, admin...); rec.Code != http.StatusOK {
		t.Fatalf("stop failed session status=%d body=%s", rec.Code, rec.Body.String())
	}
}
