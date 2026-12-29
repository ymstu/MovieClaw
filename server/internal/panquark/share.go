package panquark

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// ShareLink is a normalized Quark share address. Passcode is kept separate so
// callers can store or redact it independently.
type ShareLink struct {
	PwdID    string
	Passcode string
	URL      string
}

var quarkShareURLRe = regexp.MustCompile(`(?i)(?:https?://)?(?:pan\.quark\.cn|drive-pc\.quark\.cn)/s/([A-Za-z0-9_-]+)`)

// ParseShareURL extracts the share id and passcode from a Quark share URL.
// An explicit password overrides a ?pwd= parameter in the URL.
func ParseShareURL(raw, password string) (*ShareLink, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil, errors.New("夸克分享链接不能为空")
	}
	loc := quarkShareURLRe.FindString(raw)
	if loc == "" {
		return nil, errors.New("只支持 pan.quark.cn/s/ 分享链接")
	}
	if !strings.HasPrefix(strings.ToLower(loc), "http") {
		loc = "https://" + loc
	}
	u, err := url.Parse(loc)
	if err != nil {
		return nil, errors.New("夸克分享链接格式无效")
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	if len(parts) < 2 || !strings.EqualFold(parts[0], "s") || strings.TrimSpace(parts[1]) == "" {
		return nil, errors.New("夸克分享链接格式无效")
	}
	pwdID := strings.TrimSpace(parts[1])
	passcode := strings.TrimSpace(password)
	if passcode == "" {
		q := u.Query()
		for _, key := range []string{"pwd", "password", "passcode"} {
			if v := strings.TrimSpace(q.Get(key)); v != "" {
				passcode = v
				break
			}
		}
	}
	if passcode == "" {
		if m := regexp.MustCompile(`(?i)[?&](?:pwd|password|passcode)=([^&#\s]+)`).FindStringSubmatch(raw); len(m) == 2 {
			if decoded, derr := url.QueryUnescape(m[1]); derr == nil {
				passcode = strings.TrimSpace(decoded)
			}
		}
	}
	if passcode == "" {
		if m := regexp.MustCompile(`(?i)(?:提取码|密码|pwd|passcode)\s*[:：=]?\s*([A-Za-z0-9]{2,16})`).FindStringSubmatch(raw); len(m) == 2 {
			passcode = m[1]
		}
	}
	return &ShareLink{
		PwdID:    pwdID,
		Passcode: passcode,
		URL:      "https://pan.quark.cn/s/" + pwdID,
	}, nil
}

// ShareEntry is one file or folder inside a Quark share.
type ShareEntry struct {
	FID           string
	FileName      string
	Size          int64
	IsDir         bool
	ParentID      string
	Path          string
	ShareFIDToken string
}

func shareReferer(pwdID string) string {
	return "https://pan.quark.cn/s/" + strings.TrimSpace(pwdID)
}

// ShareToken exchanges a share id and passcode for Quark's short-lived stoken.
func (c *Client) ShareToken(ctx context.Context, cookie, userAgent, pwdID, passcode string) (string, error) {
	pwdID = strings.TrimSpace(pwdID)
	if pwdID == "" {
		return "", &Error{Kind: KindParse, Message: "夸克分享 ID 不能为空"}
	}
	body := map[string]any{
		"pwd_id":                            pwdID,
		"passcode":                          strings.TrimSpace(passcode),
		"support_visit_limit_private_share": true,
	}
	var resp struct {
		Stoken string `json:"stoken"`
		Token  string `json:"token"`
	}
	if err := c.doOfflineJSONWithReferer(ctx, http.MethodPost, "/share/sharepage/token", nil, cookie, userAgent, shareReferer(pwdID), body, false, &resp); err != nil {
		return "", err
	}
	token := firstNonEmpty(resp.Stoken, resp.Token)
	if token == "" {
		return "", &Error{Kind: KindShareInvalid, Message: "夸克没有返回分享访问令牌"}
	}
	return token, nil
}

func (c *Client) doOfflineJSONWithReferer(ctx context.Context, method, path string, query url.Values, cookie, userAgent, referer string, body any, encrypt bool, out any) error {
	_, err := c.doOfflineAPIWithReferer(ctx, method, path, query, cookie, userAgent, referer, body, encrypt, out)
	return err
}

type shareFileItem struct {
	FID           string      `json:"fid"`
	FileName      string      `json:"file_name"`
	Filename      string      `json:"filename"`
	Size          json.Number `json:"size"`
	Dir           *bool       `json:"dir"`
	File          *bool       `json:"file"`
	ShareFIDToken string      `json:"share_fid_token"`
}

// ListShareDir lists one folder of a Quark share.
func (c *Client) ListShareDir(ctx context.Context, cookie, userAgent, pwdID, stoken, parentID string) ([]ShareEntry, error) {
	pwdID = strings.TrimSpace(pwdID)
	stoken = strings.TrimSpace(stoken)
	if pwdID == "" || stoken == "" {
		return nil, &Error{Kind: KindParse, Message: "夸克分享令牌无效"}
	}
	if strings.TrimSpace(parentID) == "" {
		parentID = "0"
	}
	const pageSize = 100
	var out []ShareEntry
	for page := 1; page <= 100; page++ {
		q := url.Values{
			"pwd_id":        {pwdID},
			"stoken":        {stoken},
			"pdir_fid":      {parentID},
			"force":         {"0"},
			"_page":         {strconv.Itoa(page)},
			"_size":         {strconv.Itoa(pageSize)},
			"_fetch_banner": {"1"},
			"_fetch_share":  {"1"},
			"_fetch_total":  {"1"},
			"_sort":         {"file_type:asc,file_name:asc"},
			"ver":           {"2"},
		}
		var resp struct {
			List []shareFileItem `json:"list"`
		}
		if err := c.doOfflineJSONWithReferer(ctx, http.MethodGet, "/share/sharepage/detail", q, cookie, userAgent, shareReferer(pwdID), nil, false, &resp); err != nil {
			return nil, err
		}
		for _, item := range resp.List {
			fid := strings.TrimSpace(item.FID)
			name := strings.TrimSpace(firstNonEmpty(item.FileName, item.Filename))
			if fid == "" || name == "" {
				continue
			}
			isDir := false
			if item.Dir != nil {
				isDir = *item.Dir
			} else if item.File != nil {
				isDir = !*item.File
			}
			out = append(out, ShareEntry{
				FID: fid, FileName: name, Size: jsonInt64(item.Size), IsDir: isDir,
				ParentID: parentID, Path: name, ShareFIDToken: strings.TrimSpace(item.ShareFIDToken),
			})
		}
		if len(resp.List) < pageSize {
			break
		}
	}
	return out, nil
}

// ListShareTree recursively lists all files in a Quark share. Folders are
// traversed but omitted from the result; each file keeps its parent folder id
// and relative path so callers can transfer a single exact file.
func (c *Client) ListShareTree(ctx context.Context, cookie, userAgent, pwdID, stoken string) ([]ShareEntry, error) {
	const maxDepth = 8
	const maxEntries = 5000
	visited := map[string]bool{}
	var files []ShareEntry
	var walk func(parentID, prefix string, depth int) error
	walk = func(parentID, prefix string, depth int) error {
		if depth > maxDepth || visited[parentID] {
			return nil
		}
		visited[parentID] = true
		entries, err := c.ListShareDir(ctx, cookie, userAgent, pwdID, stoken, parentID)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			path := entry.FileName
			if prefix != "" {
				path = prefix + "/" + entry.FileName
			}
			entry.Path = path
			if entry.IsDir {
				if err := walk(entry.FID, path, depth+1); err != nil {
					return err
				}
				continue
			}
			files = append(files, entry)
			if len(files) >= maxEntries {
				return nil
			}
		}
		return nil
	}
	if err := walk("0", "", 0); err != nil {
		return nil, err
	}
	sort.SliceStable(files, func(i, j int) bool {
		if files[i].Path == files[j].Path {
			return files[i].FID < files[j].FID
		}
		return files[i].Path < files[j].Path
	})
	return files, nil
}

// SaveShareFile transfers one shared file into the target drive folder. Quark
// requires the source parent folder id (pdir_fid) for files inside a shared
// subfolder. It returns the async task id when one is created, plus any saved
// fids reported directly in the save response.
func (c *Client) SaveShareFile(ctx context.Context, cookie, userAgent, pwdID, stoken, toPdirFID string, file ShareEntry) (string, []string, error) {
	pwdID = strings.TrimSpace(pwdID)
	stoken = strings.TrimSpace(stoken)
	if pwdID == "" || stoken == "" {
		return "", nil, &Error{Kind: KindParse, Message: "夸克分享令牌无效"}
	}
	if strings.TrimSpace(file.FID) == "" || strings.TrimSpace(file.ShareFIDToken) == "" {
		return "", nil, &Error{Kind: KindParse, Message: "夸克分享文件缺少转存令牌"}
	}
	if strings.TrimSpace(toPdirFID) == "" {
		return "", nil, &Error{Kind: KindParse, Message: "夸克目标目录不能为空"}
	}
	pdirFID := strings.TrimSpace(file.ParentID)
	if pdirFID == "" {
		pdirFID = "0"
	}
	body := map[string]any{
		"fid_list":       []string{file.FID},
		"fid_token_list": []string{file.ShareFIDToken},
		"to_pdir_fid":    strings.TrimSpace(toPdirFID),
		"pwd_id":         pwdID,
		"stoken":         stoken,
		"pdir_fid":       pdirFID,
		"scene":          "link",
	}
	var resp struct {
		TaskID string `json:"task_id"`
		Status int    `json:"status"`
		Finish any    `json:"finish"`
		SaveAs struct {
			SaveAsTopFIDs []string `json:"save_as_top_fids"`
		} `json:"save_as"`
	}
	if err := c.doOfflineJSONWithReferer(ctx, http.MethodPost, "/share/sharepage/save", nil, cookie, userAgent, shareReferer(pwdID), body, false, &resp); err != nil {
		return "", nil, err
	}
	saved := make([]string, 0, len(resp.SaveAs.SaveAsTopFIDs))
	for _, fid := range resp.SaveAs.SaveAsTopFIDs {
		if fid = strings.TrimSpace(fid); fid != "" {
			saved = append(saved, fid)
		}
	}
	taskID := strings.TrimSpace(resp.TaskID)
	if taskID == "" {
		if resp.Status == 2 || resp.Finish == true || resp.Finish == float64(1) {
			return "", saved, nil
		}
		return "", saved, &Error{Kind: KindUpstream, Message: "夸克没有返回转存任务 ID"}
	}
	return taskID, saved, nil
}
