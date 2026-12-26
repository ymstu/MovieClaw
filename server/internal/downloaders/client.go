package downloaders

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// TypeInfo mirrors DownloaderTypeView for built-in adapters.
type TypeInfo struct {
	Type           string         `json:"type"`
	Title          string         `json:"title"`
	Connection     map[string]any `json:"connection"`
	URLLabel       string         `json:"url_label"`
	URLPlaceholder string         `json:"url_placeholder"`
	NeedsUsername  bool           `json:"needs_username"`
	Help           string         `json:"help"`
}

// Types returns the built-in downloader adapters in registry order.
func Types() []TypeInfo {
	return []TypeInfo{
		{
			Type:  "qbittorrent",
			Title: "qBittorrent",
			Connection: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url": map[string]any{
						"type":        "string",
						"title":       "WebUI URL",
						"description": "qBittorrent WebUI address",
						"examples":    []string{"http://192.168.1.10:8080"},
					},
					"username": map[string]any{"type": "string", "title": "Username"},
					"password": map[string]any{"type": "string", "title": "Password"},
				},
				"required": []string{"url"},
			},
			URLLabel:       "WebUI URL",
			URLPlaceholder: "http://192.168.1.10:8080",
			NeedsUsername:  true,
			Help:           "qBittorrent WebUI address, username and password.",
		},
		{
			Type:  "transmission",
			Title: "Transmission",
			Connection: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url": map[string]any{
						"type":        "string",
						"title":       "RPC URL",
						"description": "Transmission RPC address",
						"examples":    []string{"http://192.168.1.20:9091"},
					},
					"username": map[string]any{"type": "string", "title": "Username"},
					"password": map[string]any{"type": "string", "title": "Password"},
				},
				"required": []string{"url"},
			},
			URLLabel:       "RPC URL",
			URLPlaceholder: "http://192.168.1.20:9091",
			NeedsUsername:  true,
			Help:           "Transmission RPC address, username and password.",
		},
		{
			Type:  "clouddrive2",
			Title: "CloudDrive2",
			Connection: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"url": map[string]any{
						"type":        "string",
						"title":       "gRPC URL",
						"description": "CloudDrive2 gRPC address (default port 19798, plaintext h2c)",
						"examples":    []string{"http://192.168.1.10:19798"},
					},
					"password": map[string]any{
						"type":        "string",
						"title":       "API Token",
						"description": "CloudDrive2 API token",
					},
				},
				"required": []string{"url", "password"},
			},
			URLLabel:       "gRPC URL",
			URLPlaceholder: "http://192.168.1.10:19798",
			NeedsUsername:  false,
			Help:           "CloudDrive2 gRPC address and API token. Set the save path to the CD2 offline download folder.",
		},
	}
}

// Config describes a downloader connection.
type Config struct {
	Type     string
	URL      string
	Username string
	Password string
	SavePath string
	Timeout  time.Duration
}

// Torrent is a normalized live torrent state.
type Torrent struct {
	InfoHash    string   `json:"info_hash"`
	Name        string   `json:"name"`
	Progress    float64  `json:"progress"`
	SizeBytes   int64    `json:"size_bytes"`
	DLSpeed     int64    `json:"dlspeed_bytes"`
	UPSpeed     int64    `json:"upspeed_bytes"`
	Uploaded    int64    `json:"uploaded_bytes"`
	Completed   int64    `json:"completed_bytes"`
	ETASeconds  *int64   `json:"eta_seconds"`
	State       string   `json:"state"`
	SavePath    string   `json:"save_path,omitempty"`
	Category    string   `json:"category,omitempty"`
	Error       string   `json:"error_message,omitempty"`
	Ratio       float64  `json:"ratio"`
	Files       []string `json:"-"`
	AddedOn     int64    `json:"-"`
	AmountLeft  int64    `json:"-"`
	ContentPath string   `json:"-"`
}

// Limits mirrors DownloaderLimitsView.
type Limits struct {
	DownloadLimitBytes *int64 `json:"download_limit_bytes"`
	UploadLimitBytes   *int64 `json:"upload_limit_bytes"`
	AltSpeedEnabled    *bool  `json:"alt_speed_enabled"`
	QueueEnabled       *bool  `json:"queue_enabled"`
	MaxActiveDownloads *int64 `json:"max_active_downloads"`
	MaxActiveUploads   *int64 `json:"max_active_uploads"`
	MaxActiveTorrents  *int64 `json:"max_active_torrents"`
}

// LimitsUpdate is the writable subset of Limits. Nil fields keep current values,
// except the two speed fields where nil clears the limit.
type LimitsUpdate struct {
	DownloadLimitBytes *int64
	UploadLimitBytes   *int64
	AltSpeedEnabled    *bool
	QueueEnabled       *bool
	MaxActiveDownloads *int64
	MaxActiveUploads   *int64
	MaxActiveTorrents  *int64
}

// AddRequest describes a torrent submission.
type AddRequest struct {
	URL         string
	TorrentData []byte
	SavePath    string
	Category    string
	Tags        []string
	Paused      bool
}

// SubmitResult reports the result of an add call.
type SubmitResult struct {
	InfoHash      string
	Name          string
	AlreadyExists bool
}

// ErrAuth marks authentication failures.
var ErrAuth = errors.New("downloader authentication failed")

func timeoutOr(c Config) time.Duration {
	if c.Timeout > 0 {
		return c.Timeout
	}
	return 30 * time.Second
}

func newHTTPClient(c Config) *http.Client {
	return &http.Client{Timeout: timeoutOr(c)}
}

func basicAuth(req *http.Request, c Config) {
	if c.Username != "" || c.Password != "" {
		req.SetBasicAuth(c.Username, c.Password)
	}
}

func normalizeURL(u string) string { return strings.TrimRight(strings.TrimSpace(u), "/") }

// qbSession holds a qBittorrent login cookie.
type qbSession struct {
	base   string
	client *http.Client
	cookie string
}

func qbLogin(ctx context.Context, c Config) (*qbSession, error) {
	base := normalizeURL(c.URL)
	client := newHTTPClient(c)
	form := url.Values{}
	form.Set("username", c.Username)
	form.Set("password", c.Password)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/api/v2/auth/login", strings.NewReader(form.Encode()))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Referer", base+"/")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusForbidden {
		return nil, fmt.Errorf("%w: forbidden", ErrAuth)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("qBittorrent login failed: HTTP %d", resp.StatusCode)
	}
	if strings.Contains(strings.ToLower(string(body)), "fails") {
		return nil, fmt.Errorf("%w: invalid credentials", ErrAuth)
	}
	sess := &qbSession{base: base, client: client}
	for _, ck := range resp.Cookies() {
		if strings.EqualFold(ck.Name, "SID") {
			sess.cookie = ck.Name + "=" + ck.Value
		}
	}
	return sess, nil
}

func (s *qbSession) do(ctx context.Context, method, path string, body io.Reader, contentType string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, method, s.base+path, body)
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	if s.cookie != "" {
		req.Header.Set("Cookie", s.cookie)
	}
	req.Header.Set("Referer", s.base+"/")
	return s.client.Do(req)
}

func (s *qbSession) get(ctx context.Context, path string) ([]byte, error) {
	resp, err := s.do(ctx, http.MethodGet, path, nil, "")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w: HTTP %d", ErrAuth, resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("qBittorrent HTTP %d", resp.StatusCode)
	}
	return body, nil
}

func (s *qbSession) postForm(ctx context.Context, path string, form url.Values) ([]byte, error) {
	resp, err := s.do(ctx, http.MethodPost, path, strings.NewReader(form.Encode()), "application/x-www-form-urlencoded")
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return nil, fmt.Errorf("%w: HTTP %d", ErrAuth, resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("qBittorrent HTTP %d", resp.StatusCode)
	}
	return body, nil
}

// qbJSON calls a JSON endpoint.
func (s *qbSession) qbJSON(ctx context.Context, method, path string, payload any, out any) error {
	var reader io.Reader
	ct := ""
	if payload != nil {
		raw, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		reader = bytes.NewReader(raw)
		ct = "application/json"
	}
	resp, err := s.do(ctx, method, path, reader, ct)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return fmt.Errorf("%w: HTTP %d", ErrAuth, resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("qBittorrent HTTP %d", resp.StatusCode)
	}
	if out != nil && len(body) > 0 {
		if err := json.Unmarshal(body, out); err != nil {
			return err
		}
	}
	return nil
}

// ---- Transmission ----

type trSession struct {
	base   string
	client *http.Client
	config Config
	sid    string
}

func newTRSession(c Config) *trSession {
	return &trSession{base: normalizeURL(c.URL), client: newHTTPClient(c), config: c}
}

type trResponse struct {
	Result string          `json:"result"`
	Args   json.RawMessage `json:"arguments"`
}

func (s *trSession) call(ctx context.Context, method string, args any, out any) error {
	payload := map[string]any{"method": method, "arguments": args}
	raw, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	endpoint := s.base
	if !strings.HasSuffix(endpoint, "/transmission/rpc") {
		endpoint += "/transmission/rpc"
	}
	for attempt := 0; attempt < 2; attempt++ {
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(raw))
		if err != nil {
			return err
		}
		req.Header.Set("Content-Type", "application/json")
		if s.sid != "" {
			req.Header.Set("X-Transmission-Session-Id", s.sid)
		}
		basicAuth(req, s.config)
		resp, err := s.client.Do(req)
		if err != nil {
			return err
		}
		if resp.StatusCode == 409 {
			s.sid = resp.Header.Get("X-Transmission-Session-Id")
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
			continue
		}
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
		_ = resp.Body.Close()
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
			return fmt.Errorf("%w: HTTP %d", ErrAuth, resp.StatusCode)
		}
		if resp.StatusCode >= 400 {
			return fmt.Errorf("transmission HTTP %d", resp.StatusCode)
		}
		var tr trResponse
		if err := json.Unmarshal(body, &tr); err != nil {
			return err
		}
		if tr.Result != "" && tr.Result != "success" {
			if strings.Contains(strings.ToLower(tr.Result), "auth") {
				return fmt.Errorf("%w: %s", ErrAuth, tr.Result)
			}
			return fmt.Errorf("transmission error: %s", tr.Result)
		}
		if out != nil && len(tr.Args) > 0 {
			if err := json.Unmarshal(tr.Args, out); err != nil {
				return err
			}
		}
		return nil
	}
	return errors.New("transmission RPC session negotiation failed")
}

// TestConnection verifies connectivity and returns the adapter version.
func TestConnection(ctx context.Context, c Config) (string, error) {
	switch strings.ToLower(c.Type) {
	case "qbittorrent":
		s, err := qbLogin(ctx, c)
		if err != nil {
			return "", err
		}
		body, err := s.get(ctx, "/api/v2/app/version")
		if err != nil {
			return "", err
		}
		v := strings.TrimSpace(string(body))
		if v == "" {
			v = "unknown"
		}
		return v, nil
	case "transmission":
		s := newTRSession(c)
		var out struct {
			Version string `json:"version"`
		}
		if err := s.call(ctx, "session-get", nil, &out); err != nil {
			return "", err
		}
		if out.Version == "" {
			out.Version = "unknown"
		}
		return out.Version, nil
	case "clouddrive2":
		return cd2TestConnection(ctx, c)
	}
	return "", fmt.Errorf("unknown downloader type: %s", c.Type)
}

// ListTorrents returns all live torrents from the downloader.
func ListTorrents(ctx context.Context, c Config) ([]Torrent, error) {
	switch strings.ToLower(c.Type) {
	case "qbittorrent":
		s, err := qbLogin(ctx, c)
		if err != nil {
			return nil, err
		}
		var raw []struct {
			Hash        string  `json:"hash"`
			Name        string  `json:"name"`
			Progress    float64 `json:"progress"`
			Size        int64   `json:"size"`
			DLSpeed     int64   `json:"dlspeed"`
			UPSpeed     int64   `json:"upspeed"`
			Uploaded    int64   `json:"uploaded"`
			Completed   int64   `json:"completed"`
			ETA         int64   `json:"eta"`
			State       string  `json:"state"`
			SavePath    string  `json:"save_path"`
			Category    string  `json:"category"`
			AmountLeft  int64   `json:"amount_left"`
			ContentPath string  `json:"content_path"`
		}
		if err := s.qbJSON(ctx, http.MethodGet, "/api/v2/torrents/info", nil, &raw); err != nil {
			return nil, err
		}
		out := make([]Torrent, 0, len(raw))
		for _, t := range raw {
			state := normalizeQbState(t.State, t.Progress >= 1)
			var eta *int64
			if t.ETA > 0 && t.ETA < 8640000 {
				v := t.ETA
				eta = &v
			}
			var errMsg string
			if state == "error" {
				errMsg = t.State
			}
			out = append(out, Torrent{
				InfoHash: strings.ToLower(t.Hash), Name: t.Name, Progress: t.Progress,
				SizeBytes: t.Size, DLSpeed: t.DLSpeed, UPSpeed: t.UPSpeed,
				Uploaded: t.Uploaded, Completed: t.Completed, ETASeconds: eta,
				State: state, SavePath: t.SavePath, Category: t.Category,
				Error: errMsg, AmountLeft: t.AmountLeft, ContentPath: t.ContentPath,
			})
		}
		return out, nil
	case "transmission":
		s := newTRSession(c)
		var out struct {
			Torrents []struct {
				HashString     string   `json:"hashString"`
				Name           string   `json:"name"`
				PercentDone    float64  `json:"percentDone"`
				TotalSize      int64    `json:"totalSize"`
				RateDownload   int64    `json:"rateDownload"`
				RateUpload     int64    `json:"rateUpload"`
				UploadedEver   int64    `json:"uploadedEver"`
				DownloadedEver int64    `json:"downloadedEver"`
				ETA            int64    `json:"eta"`
				Status         int      `json:"status"`
				DownloadDir    string   `json:"downloadDir"`
				Error          int      `json:"error"`
				ErrorString    string   `json:"errorString"`
				LeftUntilDone  int64    `json:"leftUntilDone"`
				Labels         []string `json:"labels"`
			} `json:"torrents"`
		}
		if err := s.call(ctx, "torrent-get", map[string]any{"fields": []string{
			"hashString", "name", "percentDone", "totalSize", "rateDownload", "rateUpload",
			"uploadedEver", "downloadedEver", "eta", "status", "downloadDir", "error",
			"errorString", "leftUntilDone", "labels",
		}}, &out); err != nil {
			return nil, err
		}
		res := make([]Torrent, 0, len(out.Torrents))
		for _, t := range out.Torrents {
			var eta *int64
			if t.ETA > 0 && t.ETA < 8640000 {
				v := t.ETA
				eta = &v
			}
			state := normalizeTRState(t.Status, t.Error, t.PercentDone >= 1)
			cat := ""
			if len(t.Labels) > 0 {
				cat = t.Labels[0]
			}
			res = append(res, Torrent{
				InfoHash: strings.ToLower(t.HashString), Name: t.Name, Progress: t.PercentDone,
				SizeBytes: t.TotalSize, DLSpeed: t.RateDownload, UPSpeed: t.RateUpload,
				Uploaded: t.UploadedEver, Completed: t.DownloadedEver, ETASeconds: eta,
				State: state, SavePath: t.DownloadDir, Category: cat, Error: t.ErrorString,
				AmountLeft: t.LeftUntilDone,
			})
		}
		return res, nil
	case "clouddrive2":
		return cd2ListTorrents(ctx, c)
	}
	return nil, fmt.Errorf("unknown downloader type: %s", c.Type)
}

func normalizeQbState(s string, completed bool) string {
	s = strings.ToLower(s)
	switch {
	case strings.Contains(s, "error") || strings.Contains(s, "missing"):
		return "error"
	case s == "stalleddl" || s == "stalledup" || strings.HasPrefix(s, "stalled"):
		if completed {
			return "completed"
		}
		return "stalled"
	case strings.HasPrefix(s, "uploading") || s == "forcedup" || s == "pausedup" || s == "stoppedup":
		if completed {
			return "completed"
		}
		return "completed"
	case strings.HasPrefix(s, "downloading") || s == "forceddl" || s == "metadl":
		return "downloading"
	case s == "queueddl" || s == "queuedup" || s == "queued":
		return "queued"
	case strings.HasPrefix(s, "paused") || s == "stoppeddl" || s == "stopped":
		return "paused"
	case strings.Contains(s, "checking"):
		return "checking"
	case s == "uploading" || s == "forcedup":
		return "completed"
	}
	if completed {
		return "completed"
	}
	return "unknown"
}

func normalizeTRState(status int, trErr int, completed bool) string {
	if trErr == 3 {
		return "error"
	}
	switch status {
	case 1, 2:
		return "checking"
	case 3, 4:
		if completed {
			return "completed"
		}
		return "downloading"
	case 5:
		return "queued"
	case 6:
		if completed {
			return "completed"
		}
		return "downloading"
	case 0:
		return "paused"
	}
	if completed {
		return "completed"
	}
	return "unknown"
}

// Add submits a magnet/URL or raw torrent bytes.
func Add(ctx context.Context, c Config, req AddRequest) (SubmitResult, error) {
	switch strings.ToLower(c.Type) {
	case "qbittorrent":
		return qbAdd(ctx, c, req)
	case "transmission":
		return trAdd(ctx, c, req)
	case "clouddrive2":
		return cd2Add(ctx, c, req)
	}
	return SubmitResult{}, fmt.Errorf("unknown downloader type: %s", c.Type)
}

func qbAdd(ctx context.Context, c Config, req AddRequest) (SubmitResult, error) {
	s, err := qbLogin(ctx, c)
	if err != nil {
		return SubmitResult{}, err
	}
	var buf bytes.Buffer
	mw := multipart.NewWriter(&buf)
	if req.URL != "" {
		_ = mw.WriteField("urls", req.URL)
	}
	if req.SavePath != "" {
		_ = mw.WriteField("savepath", req.SavePath)
	}
	if req.Category != "" {
		_ = mw.WriteField("category", req.Category)
	}
	if len(req.Tags) > 0 {
		_ = mw.WriteField("tags", strings.Join(req.Tags, ","))
	}
	if req.Paused {
		_ = mw.WriteField("paused", "true")
	}
	if len(req.TorrentData) > 0 {
		fw, _ := mw.CreateFormFile("torrents", "upload.torrent")
		_, _ = fw.Write(req.TorrentData)
	}
	_ = mw.Close()
	resp, err := s.do(ctx, http.MethodPost, "/api/v2/torrents/add", &buf, mw.FormDataContentType())
	if err != nil {
		return SubmitResult{}, err
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
	if resp.StatusCode == http.StatusForbidden || resp.StatusCode == http.StatusUnauthorized {
		return SubmitResult{}, fmt.Errorf("%w: HTTP %d", ErrAuth, resp.StatusCode)
	}
	if resp.StatusCode >= 400 {
		return SubmitResult{}, fmt.Errorf("qBittorrent HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	lowered := strings.ToLower(string(body))
	if strings.Contains(lowered, "fails") {
		return SubmitResult{}, fmt.Errorf("%w: torrent rejected", ErrAuth)
	}
	return SubmitResult{}, nil
}

func trAdd(ctx context.Context, c Config, req AddRequest) (SubmitResult, error) {
	s := newTRSession(c)
	args := map[string]any{}
	if req.SavePath != "" {
		args["download-dir"] = req.SavePath
	}
	if len(req.Tags) > 0 || req.Category != "" {
		labels := []string{}
		if req.Category != "" {
			labels = append(labels, req.Category)
		}
		labels = append(labels, req.Tags...)
		args["labels"] = labels
	}
	if req.Paused {
		args["paused"] = true
	}
	if len(req.TorrentData) > 0 {
		args["metainfo"] = base64.StdEncoding.EncodeToString(req.TorrentData)
	} else {
		args["filename"] = req.URL
	}
	var out struct {
		TorrentAdded struct {
			ID         int    `json:"id"`
			Name       string `json:"name"`
			HashString string `json:"hashString"`
		} `json:"torrent-added"`
		TorrentDuplicate struct {
			ID         int    `json:"id"`
			Name       string `json:"name"`
			HashString string `json:"hashString"`
		} `json:"torrent-duplicate"`
	}
	if err := s.call(ctx, "torrent-add", args, &out); err != nil {
		return SubmitResult{}, err
	}
	if out.TorrentDuplicate.HashString != "" || out.TorrentDuplicate.ID > 0 {
		return SubmitResult{InfoHash: strings.ToLower(out.TorrentDuplicate.HashString), Name: out.TorrentDuplicate.Name, AlreadyExists: true}, nil
	}
	return SubmitResult{InfoHash: strings.ToLower(out.TorrentAdded.HashString), Name: out.TorrentAdded.Name}, nil
}

// DeleteTorrent removes a torrent task.
func DeleteTorrent(ctx context.Context, c Config, infoHash string, deleteFiles bool) error {
	switch strings.ToLower(c.Type) {
	case "qbittorrent":
		s, err := qbLogin(ctx, c)
		if err != nil {
			return err
		}
		form := url.Values{}
		form.Set("hashes", infoHash)
		form.Set("deleteFiles", strconv.FormatBool(deleteFiles))
		_, err = s.postForm(ctx, "/api/v2/torrents/delete", form)
		return err
	case "transmission":
		s := newTRSession(c)
		args := map[string]any{"ids": []string{infoHash}, "delete-local-data": deleteFiles}
		return s.call(ctx, "torrent-remove", args, nil)
	case "clouddrive2":
		return cd2DeleteTorrent(ctx, c, infoHash, deleteFiles)
	}
	return fmt.Errorf("unknown downloader type: %s", c.Type)
}

// GetLimits reads global speed/queue limits from the downloader.
func GetLimits(ctx context.Context, c Config) (Limits, error) {
	var out Limits
	switch strings.ToLower(c.Type) {
	case "qbittorrent":
		s, err := qbLogin(ctx, c)
		if err != nil {
			return out, err
		}
		var dl, ul int64
		if err := s.qbJSON(ctx, http.MethodGet, "/api/v2/transfer/downloadLimit", nil, &dl); err != nil {
			return out, err
		}
		if err := s.qbJSON(ctx, http.MethodGet, "/api/v2/transfer/uploadLimit", nil, &ul); err != nil {
			return out, err
		}
		var alt int
		if err := s.qbJSON(ctx, http.MethodGet, "/api/v2/transfer/speedLimitsMode", nil, &alt); err != nil {
			return out, err
		}
		var prefs struct {
			QueueingEnabled  bool  `json:"queueing_enabled"`
			MaxActiveDL      int64 `json:"max_active_downloads"`
			MaxActiveUL      int64 `json:"max_active_uploads"`
			MaxActiveTorrent int64 `json:"max_active_torrents"`
		}
		if err := s.qbJSON(ctx, http.MethodGet, "/api/v2/app/preferences", nil, &prefs); err != nil {
			return out, err
		}
		if dl > 0 {
			v := dl
			out.DownloadLimitBytes = &v
		}
		if ul > 0 {
			v := ul
			out.UploadLimitBytes = &v
		}
		b := alt == 1
		out.AltSpeedEnabled = &b
		out.QueueEnabled = &prefs.QueueingEnabled
		out.MaxActiveDownloads = &prefs.MaxActiveDL
		out.MaxActiveUploads = &prefs.MaxActiveUL
		out.MaxActiveTorrents = &prefs.MaxActiveTorrent
		return out, nil
	case "transmission":
		s := newTRSession(c)
		var session struct {
			SpeedLimitDown        int64 `json:"speed-limit-down"`
			SpeedLimitDownEnabled bool  `json:"speed-limit-down-enabled"`
			SpeedLimitUp          int64 `json:"speed-limit-up"`
			SpeedLimitUpEnabled   bool  `json:"speed-limit-up-enabled"`
			AltSpeedEnabled       bool  `json:"alt-speed-enabled"`
			DownloadQueueEnabled  bool  `json:"download-queue-enabled"`
			DownloadQueueSize     int64 `json:"download-queue-size"`
			SeedQueueEnabled      bool  `json:"seed-queue-enabled"`
			SeedQueueSize         int64 `json:"seed-queue-size"`
		}
		if err := s.call(ctx, "session-get", nil, &session); err != nil {
			return out, err
		}
		if session.SpeedLimitDownEnabled && session.SpeedLimitDown > 0 {
			v := session.SpeedLimitDown * 1000
			out.DownloadLimitBytes = &v
		}
		if session.SpeedLimitUpEnabled && session.SpeedLimitUp > 0 {
			v := session.SpeedLimitUp * 1000
			out.UploadLimitBytes = &v
		}
		out.AltSpeedEnabled = &session.AltSpeedEnabled
		out.QueueEnabled = &session.DownloadQueueEnabled
		out.MaxActiveDownloads = &session.DownloadQueueSize
		if session.SeedQueueEnabled {
			out.MaxActiveUploads = &session.SeedQueueSize
		}
		return out, nil
	case "clouddrive2":
		return out, errors.New("CloudDrive2 does not support speed or queue limits")
	}
	return out, fmt.Errorf("unknown downloader type: %s", c.Type)
}

// SetLimits applies limits and returns the effective values read back.
func SetLimits(ctx context.Context, c Config, u LimitsUpdate) (Limits, error) {
	switch strings.ToLower(c.Type) {
	case "qbittorrent":
		s, err := qbLogin(ctx, c)
		if err != nil {
			return Limits{}, err
		}
		if u.DownloadLimitBytes != nil {
			form := url.Values{}
			form.Set("limit", strconv.FormatInt(*u.DownloadLimitBytes, 10))
			if _, err := s.postForm(ctx, "/api/v2/transfer/downloadLimit", form); err != nil {
				return Limits{}, err
			}
		}
		if u.UploadLimitBytes != nil {
			form := url.Values{}
			form.Set("limit", strconv.FormatInt(*u.UploadLimitBytes, 10))
			if _, err := s.postForm(ctx, "/api/v2/transfer/uploadLimit", form); err != nil {
				return Limits{}, err
			}
		}
		if u.AltSpeedEnabled != nil {
			var cur int
			_ = s.qbJSON(ctx, http.MethodGet, "/api/v2/transfer/speedLimitsMode", nil, &cur)
			if (cur == 1) != *u.AltSpeedEnabled {
				if _, err := s.postForm(ctx, "/api/v2/transfer/toggleSpeedLimitsMode", url.Values{}); err != nil {
					return Limits{}, err
				}
			}
		}
		prefs := map[string]any{}
		if u.QueueEnabled != nil {
			prefs["queueing_enabled"] = *u.QueueEnabled
		}
		if u.MaxActiveDownloads != nil {
			prefs["max_active_downloads"] = *u.MaxActiveDownloads
		}
		if u.MaxActiveUploads != nil {
			prefs["max_active_uploads"] = *u.MaxActiveUploads
		}
		if u.MaxActiveTorrents != nil {
			prefs["max_active_torrents"] = *u.MaxActiveTorrents
		}
		if len(prefs) > 0 {
			form := url.Values{}
			form.Set("json", mustJSON(prefs))
			if _, err := s.postForm(ctx, "/api/v2/app/setPreferences", form); err != nil {
				return Limits{}, err
			}
		}
		return GetLimits(ctx, c)
	case "transmission":
		s := newTRSession(c)
		args := map[string]any{}
		if u.DownloadLimitBytes != nil {
			if *u.DownloadLimitBytes > 0 {
				args["speed-limit-down-enabled"] = true
				args["speed-limit-down"] = *u.DownloadLimitBytes / 1000
			} else {
				args["speed-limit-down-enabled"] = false
			}
		}
		if u.UploadLimitBytes != nil {
			if *u.UploadLimitBytes > 0 {
				args["speed-limit-up-enabled"] = true
				args["speed-limit-up"] = *u.UploadLimitBytes / 1000
			} else {
				args["speed-limit-up-enabled"] = false
			}
		}
		if u.AltSpeedEnabled != nil {
			args["alt-speed-enabled"] = *u.AltSpeedEnabled
		}
		if u.QueueEnabled != nil {
			args["download-queue-enabled"] = *u.QueueEnabled
			args["seed-queue-enabled"] = *u.QueueEnabled
		}
		if u.MaxActiveDownloads != nil {
			args["download-queue-size"] = *u.MaxActiveDownloads
		}
		if u.MaxActiveUploads != nil {
			args["seed-queue-size"] = *u.MaxActiveUploads
		}
		if len(args) > 0 {
			if err := s.call(ctx, "session-set", args, nil); err != nil {
				return Limits{}, err
			}
		}
		return GetLimits(ctx, c)
	case "clouddrive2":
		return Limits{}, errors.New("CloudDrive2 does not support speed or queue limits")
	}
	return Limits{}, fmt.Errorf("unknown downloader type: %s", c.Type)
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}
