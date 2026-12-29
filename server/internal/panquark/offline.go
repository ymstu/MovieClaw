package panquark

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const (
	offlineParseModeNormal = 0
	offlineAPIBasePath     = "/1/clouddrive"
	offlineReferer         = "https://pan.quark.cn/"
)

// OfflineFile is one file reported by Quark's magnet parse response.
type OfflineFile struct {
	FileNo   int    `json:"file_no"`
	FileName string `json:"file_name"`
	Size     int64  `json:"size"`
	Path     string `json:"path"`
}

// OfflineParseResult is the parsed file list for a magnet. Token is only
// consumed by SubmitOffline; it is never persisted.
type OfflineParseResult struct {
	Token     string        `json:"token"`
	Finished  bool          `json:"finished"`
	Files     []OfflineFile `json:"files"`
	Title     string        `json:"title"`
	TotalSize int64         `json:"total_size"`
	Instant   bool          `json:"instant"`
}

// OfflineTask is the current state of a Quark offline task.
type OfflineTask struct {
	TaskID    string
	Status    int // 0 queued, 1 running, 2 succeeded, 3 failed, 4 cancelled
	Progress  int // 0..100
	Files     []OfflineTaskFile
	SavedFIDs []string
	Message   string
}

// OfflineTaskFile is a file produced by a completed offline task.
type OfflineTaskFile struct {
	FID      string
	FileName string
	ParentID string
	Size     int64
}

// DirEntry is a file or folder in a Quark directory.
type DirEntry struct {
	ID     string
	Name   string
	Size   int64
	IsDir  bool
	Parent string
}

type apiEnvelope struct {
	Status  int             `json:"status"`
	Code    *int            `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data"`
}

func (e apiEnvelope) code() int {
	if e.Code == nil {
		return 0
	}
	return *e.Code
}

func (c *Client) doOfflineAPI(ctx context.Context, method, path string, query url.Values, cookie, userAgent string, body any, encrypt bool, out any) ([]byte, error) {
	return c.doOfflineAPIWithReferer(ctx, method, path, query, cookie, userAgent, offlineReferer, body, encrypt, out)
}

func (c *Client) doOfflineAPIWithReferer(ctx context.Context, method, path string, query url.Values, cookie, userAgent, referer string, body any, encrypt bool, out any) ([]byte, error) {
	if c == nil {
		return nil, &Error{Kind: KindUpstream, Message: "client not configured"}
	}
	if userAgent == "" {
		userAgent = DefaultUA
	}
	if referer == "" {
		referer = offlineReferer
	}
	u, err := url.Parse(c.cfg.DriveBase + offlineAPIBasePath + path)
	if err != nil {
		return nil, &Error{Kind: KindUpstream, Message: "无法构建夸克请求"}
	}
	q := u.Query()
	q.Set("pr", "ucpro")
	q.Set("fr", "pc")
	for k, values := range query {
		for _, v := range values {
			q.Add(k, v)
		}
	}
	u.RawQuery = q.Encode()

	var reader io.Reader
	if body != nil {
		plain, err := json.Marshal(body)
		if err != nil {
			return nil, &Error{Kind: KindParse, Message: "无法编码夸克请求"}
		}
		if encrypt {
			cipherText, err := wgEncrypt(plain)
			if err != nil {
				return nil, &Error{Kind: KindParse, Message: err.Error()}
			}
			reader = strings.NewReader(cipherText)
		} else {
			reader = bytes.NewReader(plain)
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), reader)
	if err != nil {
		return nil, &Error{Kind: KindUpstream, Message: "无法构建夸克请求"}
	}
	req.Header.Set("Accept", "application/json, text/plain, */*")
	req.Header.Set("Accept-Language", "zh-CN,zh;q=0.9")
	req.Header.Set("User-Agent", userAgent)
	req.Header.Set("Origin", "https://pan.quark.cn")
	req.Header.Set("Referer", referer)
	if cookie != "" {
		req.Header.Set("Cookie", cookie)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
		if encrypt {
			req.Header.Set("X-U-Content-Encoding", "wg")
		}
	}
	resp, err := c.httpClient.Do(req)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		return nil, &Error{Kind: KindUpstream, Message: "无法连接夸克服务"}
	}
	defer func() { _ = resp.Body.Close() }()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, &Error{Kind: KindUpstream, Message: "读取夸克响应失败", Status: resp.StatusCode}
	}
	if isWGHeader(resp.Header) {
		decoded, derr := wgDecrypt(strings.TrimSpace(string(raw)))
		if derr != nil {
			return nil, &Error{Kind: KindParse, Message: "夸克返回了无法解密的数据", Status: resp.StatusCode}
		}
		raw = decoded
	}
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return raw, &Error{Kind: KindAuth, Message: "Cookie 已失效", Status: resp.StatusCode}
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return raw, &Error{Kind: KindRiskControl, Message: "夸克请求过于频繁", Status: resp.StatusCode}
	}
	if resp.StatusCode >= 500 {
		return raw, &Error{Kind: KindUpstream, Message: fmt.Sprintf("夸克服务异常（HTTP %d）", resp.StatusCode), Status: resp.StatusCode}
	}
	var env apiEnvelope
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&env); err != nil {
		return raw, &Error{Kind: KindParse, Message: "夸克返回了无法识别的响应", Status: resp.StatusCode}
	}
	code := env.code()
	if env.Status == http.StatusUnauthorized || env.Status == http.StatusForbidden || code == 31001 || code == 11002 {
		return raw, &Error{Kind: KindAuth, Message: firstNonEmpty(env.Message, "Cookie 已失效"), Status: resp.StatusCode, Code: code}
	}
	if env.Status == http.StatusTooManyRequests || code == 429 || strings.Contains(env.Message, "风控") || strings.Contains(env.Message, "频繁") {
		return raw, &Error{Kind: KindRiskControl, Message: firstNonEmpty(env.Message, "夸克请求过于频繁"), Status: resp.StatusCode, Code: code}
	}
	// /task may return a flat task object whose "status" is the task state
	// (0..4), not an envelope status. A normal envelope uses 200; treat the
	// flat shape as valid regardless of whether it also carries a data field.
	flatTask := path == "/task" && code == 0 && env.Status >= 0 && env.Status <= 4
	if !flatTask && (env.Status != 0 && env.Status != http.StatusOK || code != 0) {
		kind := KindUpstream
		if path == "/share/sharepage/token" || path == "/share/sharepage/detail" {
			kind = KindShareInvalid
		}
		return raw, &Error{Kind: kind, Message: firstNonEmpty(env.Message, "夸克接口返回错误"), Status: resp.StatusCode, Code: code}
	}
	if out != nil {
		if len(env.Data) == 0 || string(env.Data) == "null" {
			if err := json.Unmarshal(raw, out); err != nil {
				return raw, &Error{Kind: KindParse, Message: "夸克返回了无法识别的响应", Status: resp.StatusCode}
			}
		} else if err := json.Unmarshal(env.Data, out); err != nil {
			return raw, &Error{Kind: KindParse, Message: "夸克返回了无法识别的响应", Status: resp.StatusCode}
		}
	}
	return raw, nil
}

func isWGHeader(h http.Header) bool {
	for _, key := range []string{"X-U-Content-Encoding", "Content-Encoding"} {
		if strings.EqualFold(strings.TrimSpace(h.Get(key)), "wg") {
			return true
		}
	}
	return false
}

func (c *Client) doOfflineJSON(ctx context.Context, method, path string, query url.Values, cookie, userAgent string, body any, encrypt bool, out any) error {
	_, err := c.doOfflineAPI(ctx, method, path, query, cookie, userAgent, body, encrypt, out)
	return err
}

type offlineParseFile struct {
	FileNo   int         `json:"file_no"`
	FileName string      `json:"file_name"`
	Size     json.Number `json:"size"`
	Path     string      `json:"path"`
}

type offlineParseDTO struct {
	Token        string             `json:"token"`
	Finished     bool               `json:"finished"`
	Files        []offlineParseFile `json:"files"`
	Title        string             `json:"title"`
	TotalSize    json.Number        `json:"total_size"`
	ResourceInfo struct {
		DownloadTaskFinish int `json:"download_task_finish"`
	} `json:"resource_info"`
}

// ParseMagnet asks Quark to resolve a magnet's file list. It does not create
// a download task. Quark may take a moment to resolve, so a few short retries
// are performed while the context allows.
func (c *Client) ParseMagnet(ctx context.Context, cookie, userAgent, magnetURL, title string) (*OfflineParseResult, error) {
	body := map[string]any{
		"url":             magnetURL,
		"fid":             "",
		"title":           title,
		"parse_mode":      offlineParseModeNormal,
		"cookie":          "",
		"referer":         "",
		"page_url":        "",
		"entry":           "download",
		"req_info":        map[string]any{"method": "", "body": "", "is_multipart": false},
		"conflict_mode":   4,
		"save_path":       "",
		"auto_download":   false,
		"support_v2_play": true,
	}
	q := url.Values{"api_ver": {"2"}}
	var last offlineParseDTO
	for attempt := 0; attempt < 5; attempt++ {
		var dto offlineParseDTO
		if err := c.doOfflineJSON(ctx, http.MethodPost, "/offline/download/parse", q, cookie, userAgent, body, true, &dto); err != nil {
			return nil, err
		}
		last = dto
		if dto.Finished && len(dto.Files) > 0 {
			out := &OfflineParseResult{
				Token: dto.Token, Finished: dto.Finished, Title: dto.Title,
				TotalSize: jsonInt64(dto.TotalSize), Instant: dto.ResourceInfo.DownloadTaskFinish == 1,
			}
			for _, f := range dto.Files {
				out.Files = append(out.Files, OfflineFile{
					FileNo: f.FileNo, FileName: firstNonEmpty(f.FileName, pathBase(f.Path)), Size: jsonInt64(f.Size), Path: f.Path,
				})
			}
			return out, nil
		}
		if attempt == 4 {
			break
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	if last.Finished {
		return nil, &Error{Kind: KindParse, Message: "磁力没有可下载的文件"}
	}
	return nil, &Error{Kind: KindUpstream, Message: "夸克还在解析磁力，请稍后重试"}
}

type offlineSubmitDTO struct {
	TaskID string `json:"task_id"`
	FID    string `json:"fid"`
	DirFID string `json:"dir_fid"`
}

// SubmitOffline creates an offline task for the selected parsed files. An
// empty fileNos selects everything, which callers should avoid for on-demand
// playback.
func (c *Client) SubmitOffline(ctx context.Context, cookie, userAgent, token, pdirFID, title string, fileNos []int) (taskID, fid, dirFID string, err error) {
	body := map[string]any{
		"token":          token,
		"entry":          "download",
		"parse_mode":     offlineParseModeNormal,
		"pdir_fid":       pdirFID,
		"auto_select":    false,
		"selected_files": fileNos,
		"title":          title,
	}
	var dto offlineSubmitDTO
	if err := c.doOfflineJSON(ctx, http.MethodPost, "/offline/download/submit", nil, cookie, userAgent, body, true, &dto); err != nil {
		return "", "", "", err
	}
	if strings.TrimSpace(dto.TaskID) == "" {
		return "", "", "", &Error{Kind: KindUpstream, Message: "夸克没有返回离线任务 ID"}
	}
	return dto.TaskID, dto.FID, dto.DirFID, nil
}

type offlineTaskDTO struct {
	TaskID      string `json:"task_id"`
	TaskTitle   string `json:"task_title"`
	Status      int    `json:"status"`
	Progress    int    `json:"progress"`
	Message     string `json:"message"`
	OffdlResult struct {
		List []struct {
			FID      string      `json:"fid"`
			FileName string      `json:"file_name"`
			PdirFID  string      `json:"pdir_fid"`
			Size     json.Number `json:"size"`
		} `json:"list"`
	} `json:"offdl_result"`
	SaveAs struct {
		SaveAsTopFIDs []string `json:"save_as_top_fids"`
	} `json:"save_as"`
}

// GetTask polls one Quark offline task.
func (c *Client) GetTask(ctx context.Context, cookie, userAgent, taskID string) (*OfflineTask, error) {
	q := url.Values{"task_id": {taskID}}
	var dto offlineTaskDTO
	if err := c.doOfflineJSON(ctx, http.MethodGet, "/task", q, cookie, userAgent, nil, false, &dto); err != nil {
		var pe *Error
		if errors.As(err, &pe) && pe.Code == 14013 {
			return nil, &Error{Kind: KindUpstream, Message: "夸克离线任务不存在", Code: pe.Code}
		}
		return nil, err
	}
	if strings.TrimSpace(dto.TaskID) == "" {
		dto.TaskID = taskID
	}
	progress := dto.Progress
	if progress > 100 {
		progress = progress / 10
	}
	if progress < 0 {
		progress = 0
	}
	if progress > 100 {
		progress = 100
	}
	out := &OfflineTask{TaskID: dto.TaskID, Status: dto.Status, Progress: progress, Message: dto.Message, SavedFIDs: dto.SaveAs.SaveAsTopFIDs}
	for _, f := range dto.OffdlResult.List {
		out.Files = append(out.Files, OfflineTaskFile{
			FID: f.FID, FileName: f.FileName, ParentID: f.PdirFID, Size: jsonInt64(f.Size),
		})
	}
	return out, nil
}

// CancelTask asks Quark to cancel an offline task. Already-terminal tasks may
// return a non-zero code; callers treat cancellation as best effort.
func (c *Client) CancelTask(ctx context.Context, cookie, userAgent, taskID string) error {
	body := map[string]any{"task_ids": []string{taskID}, "op_type": 0}
	return c.doOfflineJSON(ctx, http.MethodPost, "/task/status", nil, cookie, userAgent, body, false, nil)
}

type fileListItem struct {
	FID      string      `json:"fid"`
	FileName string      `json:"file_name"`
	Size     json.Number `json:"size"`
	File     *bool       `json:"file"`
	Dir      *bool       `json:"dir"`
}

// ListDir lists one Quark directory (paged).
func (c *Client) ListDir(ctx context.Context, cookie, userAgent, parentID string) ([]DirEntry, error) {
	if strings.TrimSpace(parentID) == "" {
		parentID = "0"
	}
	const pageSize = 100
	var out []DirEntry
	for page := 1; page <= 100; page++ {
		q := url.Values{
			"pdir_fid":             {parentID},
			"_size":                {strconv.Itoa(pageSize)},
			"_page":                {strconv.Itoa(page)},
			"_fetch_total":         {"1"},
			"fetch_all_file":       {"1"},
			"fetch_risk_file_name": {"1"},
		}
		var resp struct {
			List     []fileListItem `json:"list"`
			Metadata struct {
				Total int `json:"_total"`
			} `json:"metadata"`
		}
		if err := c.doOfflineJSON(ctx, http.MethodGet, "/file/sort", q, cookie, userAgent, nil, false, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.List {
			if strings.TrimSpace(item.FID) == "" {
				continue
			}
			isDir := false
			if item.Dir != nil {
				isDir = *item.Dir
			} else if item.File != nil {
				isDir = !*item.File
			}
			out = append(out, DirEntry{ID: item.FID, Name: item.FileName, Size: jsonInt64(item.Size), IsDir: isDir, Parent: parentID})
		}
		if len(resp.List) < pageSize || (resp.Metadata.Total > 0 && len(out) >= resp.Metadata.Total) {
			break
		}
	}
	return out, nil
}

// Mkdir creates a folder under parentID.
func (c *Client) Mkdir(ctx context.Context, cookie, userAgent, parentID, name string) (DirEntry, error) {
	body := map[string]any{
		"pdir_fid":      parentID,
		"file_name":     name,
		"dir_path":      "",
		"dir_init_lock": false,
	}
	var resp struct {
		FID string `json:"fid"`
	}
	if err := c.doOfflineJSON(ctx, http.MethodPost, "/file", nil, cookie, userAgent, body, false, &resp); err != nil {
		return DirEntry{}, err
	}
	if strings.TrimSpace(resp.FID) == "" {
		return DirEntry{}, &Error{Kind: KindUpstream, Message: "夸克没有返回新建目录 ID"}
	}
	return DirEntry{ID: resp.FID, Name: name, IsDir: true, Parent: parentID}, nil
}

// EnsureDir resolves an absolute folder path, creating missing folders.
func (c *Client) EnsureDir(ctx context.Context, cookie, userAgent, folderPath string) (string, error) {
	segments := strings.Split(strings.Trim(strings.ReplaceAll(folderPath, "\\", "/"), "/"), "/")
	current := "0"
	for _, raw := range segments {
		name := strings.TrimSpace(raw)
		if name == "" {
			continue
		}
		entries, err := c.ListDir(ctx, cookie, userAgent, current)
		if err != nil {
			return "", err
		}
		found := ""
		for _, e := range entries {
			if e.Name == name {
				if !e.IsDir {
					return "", &Error{Kind: KindUpstream, Message: fmt.Sprintf("夸克路径 %q 已被同名文件占用", folderPath)}
				}
				found = e.ID
				break
			}
		}
		if found == "" {
			created, err := c.Mkdir(ctx, cookie, userAgent, current, name)
			if err != nil {
				return "", err
			}
			found = created.ID
		}
		current = found
	}
	return current, nil
}

// RenameFile renames one Quark file. It is used to restore the original
// filename after an offline download and to add a short collision suffix when
// another file already occupies that name.
func (c *Client) RenameFile(ctx context.Context, cookie, userAgent, fid, newName string) error {
	body := map[string]any{"fid": fid, "file_name": newName}
	return c.doOfflineJSON(ctx, http.MethodPost, "/file/rename", nil, cookie, userAgent, body, false, nil)
}

// MoveFile moves one file or folder into another Quark folder. Quark may
// complete the move asynchronously; when needed this waits for the move task.
func (c *Client) MoveFile(ctx context.Context, cookie, userAgent, fid, destDirID string) error {
	body := map[string]any{
		"action_type":  1,
		"exclude_fids": []string{},
		"filelist":     []string{fid},
		"to_pdir_fid":  destDirID,
	}
	var resp struct {
		TaskID string `json:"task_id"`
		Finish any    `json:"finish"`
	}
	if err := c.doOfflineJSON(ctx, http.MethodPost, "/file/move", nil, cookie, userAgent, body, false, &resp); err != nil {
		return err
	}
	if resp.Finish == true || resp.Finish == float64(1) || strings.TrimSpace(resp.TaskID) == "" {
		return nil
	}
	deadline := time.Now().Add(30 * time.Second)
	for {
		var task struct {
			Status  int    `json:"status"`
			Message string `json:"message"`
		}
		if err := c.doOfflineJSON(ctx, http.MethodGet, "/task", url.Values{"task_id": {resp.TaskID}}, cookie, userAgent, nil, false, &task); err != nil {
			return err
		}
		switch task.Status {
		case 2:
			return nil
		case 3, 4:
			if msg := strings.TrimSpace(task.Message); msg != "" {
				return &Error{Kind: KindUpstream, Message: msg}
			}
			return &Error{Kind: KindUpstream, Message: "夸克移动文件失败"}
		}
		if time.Now().After(deadline) {
			return &Error{Kind: KindUpstream, Message: "等待夸克移动文件超时"}
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
}

// GetDownloadURL mints a signed Quark download URL for one file ID.
func (c *Client) GetDownloadURL(ctx context.Context, cookie, userAgent, fid string) (string, error) {
	downloadURL, err := c.mintDownloadURL(ctx, cookie, userAgent, fid)
	if err == nil || userAgent == DownloadUA || !isDownloadSizeLimit(err) {
		return downloadURL, err
	}
	return c.mintDownloadURL(ctx, cookie, DownloadUA, fid)
}

func (c *Client) mintDownloadURL(ctx context.Context, cookie, userAgent, fid string) (string, error) {
	body := map[string]any{"fids": []string{fid}}
	var resp []struct {
		FID         string `json:"fid"`
		DownloadURL string `json:"download_url"`
	}
	if err := c.doOfflineJSON(ctx, http.MethodPost, "/file/download", nil, cookie, userAgent, body, false, &resp); err != nil {
		return "", err
	}
	for _, item := range resp {
		if strings.TrimSpace(item.DownloadURL) != "" {
			return item.DownloadURL, nil
		}
	}
	return "", &Error{Kind: KindUpstream, Message: "夸克没有返回下载直链"}
}

func isDownloadSizeLimit(err error) bool {
	var qe *Error
	if !errors.As(err, &qe) {
		return false
	}
	return qe.Code == 23018 || strings.Contains(strings.ToLower(qe.Message), "download file size limit")
}

func jsonInt64(v json.Number) int64 {
	if strings.TrimSpace(v.String()) == "" {
		return 0
	}
	n, err := v.Int64()
	if err != nil {
		f, ferr := v.Float64()
		if ferr != nil {
			return 0
		}
		return int64(f)
	}
	return n
}

func pathBase(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = strings.TrimRight(p, "/")
	if i := strings.LastIndexByte(p, '/'); i >= 0 {
		return p[i+1:]
	}
	return p
}
