package pan115

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
)

// DirEntry is one item returned by the 115 file listing API.
type DirEntry struct {
	ID    string `json:"id"`
	Name  string `json:"name"`
	Size  int64  `json:"size"`
	IsDir bool   `json:"is_dir"`
	Sha1  string `json:"sha1,omitempty"`
}

// OwnedShare is a share created by the configured account itself.
type OwnedShare struct {
	ShareCode   string `json:"share_code"`
	ReceiveCode string `json:"receive_code"`
	ShareURL    string `json:"share_url"`
}

func cookieUID(cookie string) string {
	normalized, err := ParseCookie(cookie)
	if err != nil {
		return ""
	}
	for _, part := range strings.Split(normalized, ";") {
		key, value, ok := strings.Cut(strings.TrimSpace(part), "=")
		if ok && strings.EqualFold(strings.TrimSpace(key), "UID") {
			value = strings.TrimSpace(value)
			// 115 UID cookies look like "341972467_A1_xxx"; the web APIs
			// expect only the numeric account id as user_id.
			if head, _, found := strings.Cut(value, "_"); found {
				value = strings.TrimSpace(head)
			}
			return value
		}
	}
	return ""
}

func (c *Client) webapiJSON(ctx context.Context, method, path, cookie, userAgent string, values url.Values) (map[string]any, error) {
	normalized, err := ParseCookie(cookie)
	if err != nil {
		return nil, &Error{Kind: KindAuth, Message: "115 Cookie 无效"}
	}
	if userAgent == "" {
		userAgent = DefaultUA
	}
	target := c.cfg.WebAPIBase + path
	if method == http.MethodGet && values != nil {
		target += "?" + values.Encode()
	}
	body, err := c.withAccount(ctx, normalized, func() ([]byte, error) {
		var reader io.Reader
		contentType := ""
		if method == http.MethodPost {
			reader = strings.NewReader(formEncode(values))
			contentType = "application/x-www-form-urlencoded"
		}
		return c.do(ctx, method, target, normalized, userAgent, reader, contentType)
	})
	if err != nil {
		return nil, err
	}
	env, err := parseEnvelope(body)
	if err != nil {
		if IsKind(err, KindParse) {
			err = &Error{Kind: KindParse, Message: fmt.Sprintf("115 接口 %s 返回了无法识别的数据（HTTP 响应开头：%s）", path, responseSnippet(body))}
		}
		c.markError(normalized, err)
		return nil, err
	}
	var raw map[string]any
	if err := json.Unmarshal(body, &raw); err != nil {
		return nil, &Error{Kind: KindParse, Message: "115 返回了无法识别的数据"}
	}
	if msg := strings.TrimSpace(env.ErrorMsg); msg != "" {
		werr := classifyMessage(msg, env.Error, env.Errno)
		c.markError(normalized, werr)
		return nil, werr
	}
	if msg := strings.TrimSpace(env.Error); msg != "" {
		werr := classifyMessage(env.ErrorMsg, msg, env.Errno)
		c.markError(normalized, werr)
		return nil, werr
	}
	return raw, nil
}

// ListDir lists one folder of the account's own drive.
func (c *Client) ListDir(ctx context.Context, cookie, userAgent, cid string) ([]DirEntry, error) {
	if strings.TrimSpace(cid) == "" {
		cid = "0"
	}
	out := []DirEntry{}
	offset := 0
	for page := 0; page < 20; page++ {
		q := url.Values{}
		q.Set("aid", "1")
		q.Set("cid", cid)
		q.Set("show_dir", "1")
		q.Set("limit", "1000")
		q.Set("offset", strconv.Itoa(offset))
		q.Set("format", "json")
		raw, err := c.webapiJSON(ctx, http.MethodGet, "/files", cookie, userAgent, q)
		if err != nil {
			return nil, err
		}
		items, _ := raw["data"].([]any)
		for _, item := range items {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			name := anyString(m["n"])
			if name == "" {
				continue
			}
			if fid := anyString(m["fid"]); fid != "" {
				out = append(out, DirEntry{ID: fid, Name: name, Size: anyInt64(m["s"]), IsDir: false, Sha1: anyString(m["sha"])})
				continue
			}
			if dirID := anyString(m["cid"]); dirID != "" && dirID != "0" {
				out = append(out, DirEntry{ID: dirID, Name: name, IsDir: true})
			}
		}
		count := int(anyInt64(raw["count"]))
		offset += len(items)
		if len(items) == 0 || offset >= count || len(items) < 1000 {
			break
		}
	}
	return out, nil
}

// EnsureDir finds or creates a folder under parentID and returns its id.
func (c *Client) EnsureDir(ctx context.Context, cookie, userAgent, parentID, name string) (string, error) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", &Error{Kind: KindParse, Message: "目录名不能为空"}
	}
	if strings.TrimSpace(parentID) == "" {
		parentID = "0"
	}
	find := func() (string, error) {
		entries, err := c.ListDir(ctx, cookie, userAgent, parentID)
		if err != nil {
			return "", err
		}
		for _, e := range entries {
			if e.IsDir && e.Name == name {
				return e.ID, nil
			}
		}
		return "", nil
	}
	if id, err := find(); err != nil || id != "" {
		return id, err
	}
	form := url.Values{}
	form.Set("pid", parentID)
	form.Set("cname", name)
	raw, err := c.webapiJSON(ctx, http.MethodPost, "/files/add", cookie, userAgent, form)
	if err != nil {
		if id, lerr := find(); lerr == nil && id != "" {
			return id, nil
		}
		return "", err
	}
	id := anyString(raw["cid"])
	if id == "" {
		id = anyString(raw["file_id"])
	}
	if id == "" {
		if data, ok := raw["data"].(map[string]any); ok {
			id = anyString(data["cid"])
			if id == "" {
				id = anyString(data["file_id"])
			}
		}
	}
	if id == "" {
		if id, lerr := find(); lerr == nil && id != "" {
			return id, nil
		}
		return "", &Error{Kind: KindParse, Message: "115 创建目录未返回目录 ID"}
	}
	return id, nil
}

// TransferShareEntries saves selected entries from a share into targetDirID.
func (c *Client) TransferShareEntries(ctx context.Context, cookie, userAgent, shareCode, receiveCode string, fileIDs []string, targetDirID string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	if strings.TrimSpace(targetDirID) == "" {
		targetDirID = "0"
	}
	form := url.Values{}
	if uid := cookieUID(cookie); uid != "" {
		form.Set("user_id", uid)
	}
	form.Set("share_code", shareCode)
	form.Set("receive_code", receiveCode)
	form.Set("file_id", strings.Join(fileIDs, ","))
	form.Set("cid", targetDirID)
	_, err := c.webapiJSON(ctx, http.MethodPost, "/share/receive", cookie, userAgent, form)
	return err
}

// CreateShare creates a share for fileIDs and optionally marks it permanent.
func (c *Client) CreateShare(ctx context.Context, cookie, userAgent string, fileIDs []string, permanent bool) (*OwnedShare, error) {
	if len(fileIDs) == 0 {
		return nil, &Error{Kind: KindParse, Message: "缺少要分享的文件"}
	}
	form := url.Values{}
	if uid := cookieUID(cookie); uid != "" {
		form.Set("user_id", uid)
	}
	form.Set("file_ids", strings.Join(fileIDs, ","))
	form.Set("ignore_warn", "1")
	form.Set("is_asc", "0")
	form.Set("order", "user_ptime")
	raw, err := c.webapiJSON(ctx, http.MethodPost, "/share/send", cookie, userAgent, form)
	if err != nil {
		return nil, err
	}
	data, _ := raw["data"].(map[string]any)
	pick := func(key string) string {
		if data != nil {
			if v := anyString(data[key]); v != "" {
				return v
			}
		}
		return anyString(raw[key])
	}
	shareCode := pick("share_code")
	receiveCode := pick("receive_code")
	shareURL := pick("share_url")
	if shareCode == "" {
		return nil, &Error{Kind: KindParse, Message: "115 创建分享未返回分享码"}
	}
	if receiveCode == "" && shareURL != "" {
		if u, perr := url.Parse(shareURL); perr == nil {
			receiveCode = u.Query().Get("password")
		}
	}
	if shareURL == "" {
		shareURL = "https://115cdn.com/s/" + shareCode
		if receiveCode != "" {
			shareURL += "?password=" + receiveCode
		}
	}
	if permanent {
		up := url.Values{}
		up.Set("share_code", shareCode)
		up.Set("auto_fill_recvcode", "1")
		up.Set("receive_user_limit", "")
		up.Set("share_duration", "-1")
		if _, err := c.webapiJSON(ctx, http.MethodPost, "/share/updateshare", cookie, userAgent, up); err != nil {
			_ = c.CancelShare(ctx, cookie, userAgent, shareCode)
			return nil, err
		}
	}
	return &OwnedShare{ShareCode: shareCode, ReceiveCode: receiveCode, ShareURL: shareURL}, nil
}

// CancelShare cancels one of the account's own shares.
func (c *Client) CancelShare(ctx context.Context, cookie, userAgent, shareCode string) error {
	form := url.Values{}
	if uid := cookieUID(cookie); uid != "" {
		form.Set("user_id", uid)
	}
	form.Set("share_code", shareCode)
	form.Set("action", "cancel")
	form.Set("format", "json")
	_, err := c.webapiJSON(ctx, http.MethodPost, "/share/updateshare", cookie, userAgent, form)
	return err
}

// DeleteFiles moves files/folders in parentID to the recycle bin.
func (c *Client) DeleteFiles(ctx context.Context, cookie, userAgent, parentID string, fileIDs []string) error {
	if len(fileIDs) == 0 {
		return nil
	}
	form := url.Values{}
	if strings.TrimSpace(parentID) != "" {
		form.Set("pid", parentID)
	}
	form.Set("ignore_warn", "1")
	for i, id := range fileIDs {
		form.Set(fmt.Sprintf("fid[%d]", i), id)
	}
	_, err := c.webapiJSON(ctx, http.MethodPost, "/rb/delete", cookie, userAgent, form)
	if err == nil || !IsKind(err, KindParse) || strings.TrimSpace(parentID) == "" {
		return err
	}
	// The delete may have succeeded even when the response was not JSON.
	entries, lerr := c.ListDir(ctx, cookie, userAgent, parentID)
	if lerr != nil {
		return err
	}
	remaining := make(map[string]bool, len(entries))
	for _, e := range entries {
		remaining[e.ID] = true
	}
	for _, id := range fileIDs {
		if remaining[id] {
			return err
		}
	}
	return nil
}

// RecycleEntry is one item in the account's 115 recycle bin.
type RecycleEntry struct {
	ID         string `json:"id"`
	Name       string `json:"name"`
	ParentID   string `json:"parent_id"`
	ParentName string `json:"parent_name"`
	Size       int64  `json:"size"`
	DeletedAt  int64  `json:"deleted_at"`
}

// ListRecycleBin lists one page of the account's recycle bin, newest first.
func (c *Client) ListRecycleBin(ctx context.Context, cookie, userAgent string, offset, limit int) ([]RecycleEntry, int, error) {
	if limit <= 0 {
		limit = 100
	}
	if offset < 0 {
		offset = 0
	}
	q := url.Values{}
	q.Set("aid", "7")
	q.Set("cid", "0")
	q.Set("offset", strconv.Itoa(offset))
	q.Set("limit", strconv.Itoa(limit))
	q.Set("o", "dtime")
	q.Set("asc", "0")
	q.Set("format", "json")
	raw, err := c.webapiJSON(ctx, http.MethodGet, "/rb", cookie, userAgent, q)
	if err != nil {
		return nil, 0, err
	}
	items, _ := raw["data"].([]any)
	out := make([]RecycleEntry, 0, len(items))
	for _, item := range items {
		m, ok := item.(map[string]any)
		if !ok {
			continue
		}
		id := anyString(m["id"])
		if id == "" {
			id = anyString(m["rid"])
		}
		if id == "" {
			continue
		}
		out = append(out, RecycleEntry{
			ID:         id,
			Name:       anyString(m["file_name"]),
			ParentID:   anyString(m["cid"]),
			ParentName: anyString(m["parent_name"]),
			Size:       anyInt64(m["file_size"]),
			DeletedAt:  anyInt64(m["dtime"]),
		})
	}
	count := int(anyInt64(raw["count"]))
	if count == 0 && len(out) > 0 {
		count = offset + len(out)
	}
	return out, count, nil
}

// RevertRecycleBin restores items from the recycle bin to their original folders.
func (c *Client) RevertRecycleBin(ctx context.Context, cookie, userAgent string, rids []string) error {
	if len(rids) == 0 {
		return nil
	}
	form := url.Values{}
	for i, id := range rids {
		form.Set(fmt.Sprintf("rid[%d]", i), id)
	}
	_, err := c.webapiJSON(ctx, http.MethodPost, "/rb/revert", cookie, userAgent, form)
	return err
}

func responseSnippet(body []byte) string {
	s := strings.Join(strings.Fields(string(body)), " ")
	if len(s) > 120 {
		s = s[:120] + "..."
	}
	return s
}
