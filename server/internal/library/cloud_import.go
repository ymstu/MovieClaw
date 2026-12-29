package library

import (
	"context"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/panquark"
	"github.com/movieclaw/movieclaw/server/internal/settings"
)

const (
	CloudStatePending         = "pending"
	CloudStateParsing         = "parsing"
	CloudStateNeedsSelect     = "needs_selection"
	CloudStateDownloading     = "downloading"
	CloudStateReady           = "ready"
	CloudStateFailed          = "failed"
	cloudProviderQuark        = "quark"
	cloudSourceTypeMagnet     = "magnet"
	CloudSourceTypeQuarkShare = "quark_share"
	cloudDefaultTransferPath  = "/MovieClaw/云下载"
	cloudDefaultOrganizePath  = "/MovieClaw/整理"
	cloudPlaybackPathPrefix   = "/api/v1/playback/cloud/"
)

// CloudImportInput describes adding one magnet or Quark share resource to a
// library without touching Quark. Bytes are prepared later on first play or
// immediately when SaveResource is set.
type CloudImportInput struct {
	LibraryID     int64
	AccountID     int64
	Provider      string
	SourceType    string
	MagnetURL     string
	ShareURL      string
	SharePassword string
	Title         string
	TMDBID        int64
	Year          int
	Season        int
	Episodes      []int
	BaseURL       string
	SaveResource  bool
}

// CloudFileView is the API view of one logical cloud file.
type CloudFileView struct {
	ID               int64            `json:"id"`
	SourceID         int64            `json:"source_id"`
	LibraryID        int64            `json:"library_id"`
	LibraryFileID    *int64           `json:"library_file_id"`
	PublicToken      string           `json:"public_token"`
	LogicalKey       string           `json:"logical_key"`
	Season           *int             `json:"season"`
	Episode          *int             `json:"episode"`
	DisplayName      string           `json:"display_name"`
	State            string           `json:"state"`
	ErrorMessage     *string          `json:"error_message"`
	SelectedFileName string           `json:"selected_file_name"`
	RemoteFileID     string           `json:"remote_file_id"`
	PlaybackURL      string           `json:"playback_url"`
	JobID            string           `json:"job_id,omitempty"`
	Progress         int              `json:"progress"`
	TaskState        string           `json:"task_state,omitempty"`
	Candidates       []CloudCandidate `json:"candidates,omitempty"`
	PreparedAt       *string          `json:"prepared_at"`
	SaveResource     bool             `json:"save_resource"`
}

// CloudCandidate is one file parsed from a magnet that the user may choose.
type CloudCandidate struct {
	FileNo   int    `json:"file_no"`
	FileName string `json:"file_name"`
	Size     int64  `json:"size"`
	Path     string `json:"path,omitempty"`
}

// CloudImportResult is returned by ImportCloudMagnet.
type CloudImportResult struct {
	SourceID int64           `json:"source_id"`
	Files    []CloudFileView `json:"files"`
}

// CloudFileRecord is the internal join of cloud file, source and account data
// needed by prepare/playback workers.
type CloudFileRecord struct {
	ID               int64
	SourceID         int64
	LibraryID        int64
	LibraryFileID    *int64
	PublicToken      string
	LogicalKey       string
	Season           *int
	Episode          *int
	DisplayName      string
	State            string
	ErrorMessage     *string
	SelectedFileNo   *int
	SelectedFileName string
	SelectedFileSize int64
	RemoteFileID     string
	RemotePath       string
	RemoteSize       int64
	PreparedAt       *string
	Provider         string
	AccountID        *int64
	SourceType       string
	MagnetURL        string
	ShareURL         string
	SharePassword    string
	InfoHash         string
	Title            string
	TMDBID           int64
	Year             int
	Kind             string
	RemoteDirID      string
	RemoteDirPath    string
	StrmPath         string
	KeyframePeriod   float64
	SaveResource     bool
}

// CloudTaskRecord is one persisted parse/download attempt.
type CloudTaskRecord struct {
	ID             int64
	CloudFileID    int64
	JobID          string
	QuarkTaskID    string
	State          string
	Progress       int
	CandidatesJSON string
	ErrorMessage   string
}

// ParseMagnetInfoHash extracts and canonicalizes a BT info hash from a magnet
// URL. Only urn:btih (hex or base32) is accepted.
func ParseMagnetInfoHash(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if !strings.HasPrefix(strings.ToLower(raw), "magnet:") {
		return "", errors.New("只支持 magnet 磁力链接")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("磁力链接格式无效")
	}
	for _, xt := range u.Query()["xt"] {
		lower := strings.ToLower(strings.TrimSpace(xt))
		if !strings.HasPrefix(lower, "urn:btih:") {
			continue
		}
		hash := strings.TrimSpace(xt[len("urn:btih:"):])
		if len(hash) == 40 {
			if _, err := hex.DecodeString(hash); err == nil {
				return strings.ToLower(hash), nil
			}
		}
		if len(hash) == 32 {
			decoded, err := base32.StdEncoding.WithPadding(base32.NoPadding).DecodeString(strings.ToUpper(hash))
			if err == nil && len(decoded) == 20 {
				return hex.EncodeToString(decoded), nil
			}
		}
	}
	return "", errors.New("磁力链接缺少有效的 btih")
}

func cloudSafeName(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return "Untitled"
	}
	repl := strings.NewReplacer("/", " ", "\\", " ", ":", " ", "*", " ", "?", " ", "\"", " ", "<", " ", ">", " ", "|", " ")
	s = strings.Join(strings.Fields(repl.Replace(s)), " ")
	s = strings.Trim(s, ". ")
	if s == "" {
		return "Untitled"
	}
	return s
}

type cloudTarget struct {
	logicalKey string
	season     *int
	episode    *int
	display    string
	rel        string
}

func cloudTargets(meta *LibraryRoots, title string, season int, episodes []int) ([]cloudTarget, error) {
	title = cloudSafeName(title)
	if meta.Kind == "movie" {
		return []cloudTarget{{
			logicalKey: "movie", display: title, rel: title + ".strm",
		}}, nil
	}
	if meta.Kind != "tv" {
		return nil, fmt.Errorf("library %d does not support cloud import", meta.ID)
	}
	if season < 0 {
		return nil, errors.New("季数无效")
	}
	if len(episodes) == 0 {
		return nil, errors.New("剧集库需要选择要入库的集")
	}
	seen := map[int]bool{}
	var out []cloudTarget
	for _, ep := range episodes {
		if ep <= 0 || seen[ep] {
			continue
		}
		seen[ep] = true
		seasonCopy, epCopy := season, ep
		logical := fmt.Sprintf("S%02dE%02d", season, ep)
		file := fmt.Sprintf("%s %s.strm", title, logical)
		rel := filepath.ToSlash(filepath.Join(title, fmt.Sprintf("Season %02d", season), file))
		out = append(out, cloudTarget{
			logicalKey: logical, season: &seasonCopy, episode: &epCopy,
			display: fmt.Sprintf("%s %s", title, logical), rel: rel,
		})
	}
	if len(out) == 0 {
		return nil, errors.New("没有有效的剧集")
	}
	return out, nil
}

// ImportCloudMagnet registers a magnet or Quark share resource and its logical
// library files. It never calls Quark. Normal libraries get .strm files;
// virtual libraries get library_file rows immediately.
func (s *Service) ImportCloudMagnet(ctx context.Context, in CloudImportInput) (*CloudImportResult, error) {
	ctx, _ = withImportCache(ctx)
	meta, err := s.Meta(ctx, in.LibraryID)
	if err != nil {
		return nil, err
	}
	if meta == nil {
		return nil, fmt.Errorf("library %d not found", in.LibraryID)
	}
	if meta.Source != "tmdb" || (meta.Kind != "movie" && meta.Kind != "tv") {
		return nil, fmt.Errorf("library %d does not support cloud import", in.LibraryID)
	}
	if !meta.IsVirtual && len(meta.RootPaths) == 0 {
		return nil, fmt.Errorf("library %d has no root path", in.LibraryID)
	}
	provider := strings.TrimSpace(in.Provider)
	if provider == "" {
		provider = cloudProviderQuark
	}
	if provider != cloudProviderQuark {
		return nil, fmt.Errorf("unsupported cloud provider %q", provider)
	}
	if in.AccountID <= 0 {
		return nil, errors.New("夸克账号不能为空")
	}
	sourceType := strings.TrimSpace(in.SourceType)
	shareURL := strings.TrimSpace(in.ShareURL)
	sharePassword := strings.TrimSpace(in.SharePassword)
	if sourceType == "" {
		if shareURL != "" {
			sourceType = CloudSourceTypeQuarkShare
		} else {
			sourceType = cloudSourceTypeMagnet
		}
	}
	magnetURL := strings.TrimSpace(in.MagnetURL)
	infoHash := ""
	switch sourceType {
	case cloudSourceTypeMagnet:
		infoHash, err = ParseMagnetInfoHash(magnetURL)
		if err != nil {
			return nil, err
		}
	case CloudSourceTypeQuarkShare:
		if shareURL == "" {
			return nil, errors.New("夸克分享链接不能为空")
		}
		link, perr := panquark.ParseShareURL(shareURL, sharePassword)
		if perr != nil {
			return nil, perr
		}
		shareURL = link.URL
		sharePassword = link.Passcode
		magnetURL = ""
		infoHash = "quark-share:" + link.PwdID
	default:
		return nil, fmt.Errorf("unsupported cloud source type %q", sourceType)
	}
	title := strings.TrimSpace(in.Title)
	if title == "" {
		title = meta.Name
	}
	targets, err := cloudTargets(meta, title, in.Season, in.Episodes)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(strings.TrimSpace(in.BaseURL), "/")
	if !meta.IsVirtual && base == "" {
		return nil, errors.New("cloud import requires a base URL")
	}
	now := settings.FormatDBTime(time.Now().UTC())
	nowYear := time.Now().UTC().Year()

	sourceID, err := s.upsertCloudSource(ctx, meta.ID, in.AccountID, provider, sourceType, magnetURL, shareURL, sharePassword, infoHash, title, in.TMDBID, in.Year, meta.Kind, in.SaveResource, now)
	if err != nil {
		return nil, err
	}
	result := &CloudImportResult{SourceID: sourceID, Files: make([]CloudFileView, 0, len(targets))}
	summary := &ScanSummary{LibraryID: meta.ID, Errors: []string{}, ErrorMessageList: []any{}}
	for _, target := range targets {
		cloudID, token, linkedID, err := s.upsertCloudFile(ctx, sourceID, target, now)
		if err != nil {
			return nil, err
		}
		if meta.IsVirtual {
			if !linkedID.Valid {
				root := filepath.Join("/virtual", fmt.Sprintf("%d", meta.ID))
				synthetic := filepath.Join(root, filepath.FromSlash(target.rel))
				f := scanFile{
					path: synthetic, root: root, rel: target.rel,
					info: virtualFileInfo{name: filepath.Base(synthetic), size: 0, mod: time.Now().UTC()},
				}
				if err := s.ingestPinnedScrapedFile(ctx, meta, f, "strm", now, nowYear, in.TMDBID, summary); err != nil {
					return nil, err
				}
				var fileID int64
				if err := s.DB.SQL.QueryRowContext(ctx, `SELECT id FROM library_file WHERE library_id = ? AND file_path = ? AND ignored_at IS NULL ORDER BY id DESC LIMIT 1`, meta.ID, synthetic).Scan(&fileID); err != nil {
					return nil, err
				}
				if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_cloud_file SET library_file_id = ?, updated_at = ? WHERE id = ?`, fileID, now, cloudID); err != nil {
					return nil, err
				}
				linkedID = sql.NullInt64{Int64: fileID, Valid: true}
			}
		} else {
			dest := filepath.Join(meta.RootPaths[0], filepath.FromSlash(target.rel))
			if !strings.HasPrefix(dest, filepath.Clean(meta.RootPaths[0])+string(os.PathSeparator)) {
				return nil, fmt.Errorf("invalid cloud import path")
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return nil, err
			}
			if in.TMDBID > 0 {
				if err := writePinnedIdentityNFO(strings.TrimSuffix(dest, ".strm")+".nfo", meta.Kind, in.TMDBID); err != nil {
					return nil, err
				}
			}
			content := base + cloudPlaybackPathPrefix + token + "\n"
			if existing, rerr := os.ReadFile(dest); rerr != nil || string(existing) != content {
				if err := os.WriteFile(dest, []byte(content), 0o644); err != nil {
					return nil, err
				}
			}
			if _, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_cloud_file SET strm_path = ?, updated_at = ? WHERE id = ?`, dest, now, cloudID); err != nil {
				return nil, err
			}
		}
		view, err := s.cloudFileViewByID(ctx, cloudID)
		if err != nil {
			return nil, err
		}
		result.Files = append(result.Files, *view)
	}
	if meta.IsVirtual {
		if err := s.RefreshStats(ctx, meta.ID); err != nil {
			return nil, err
		}
		s.emitFilesAdded(ctx, meta.ID, summary.addedFiles)
	}
	return result, nil
}

func (s *Service) upsertCloudSource(ctx context.Context, libraryID, accountID int64, provider, sourceType, magnetURL, shareURL, sharePassword, infoHash, title string, tmdbID int64, year int, kind string, saveResource bool, now string) (int64, error) {
	var id int64
	err := s.DB.SQL.QueryRowContext(ctx, `
SELECT id FROM library_cloud_source WHERE library_id = ? AND provider = ? AND info_hash = ?`, libraryID, provider, infoHash).Scan(&id)
	if err == nil {
		_, err = s.DB.SQL.ExecContext(ctx, `
UPDATE library_cloud_source SET account_id = ?, source_type = ?, magnet_url = ?, share_url = ?, share_password = ?, title = ?, tmdb_id = ?, year = ?, kind = ?, save_resource = ?, updated_at = ? WHERE id = ?`,
			accountID, sourceType, magnetURL, shareURL, sharePassword, title, tmdbID, year, kind, saveResource, now, id)
		return id, err
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, err
	}
	res, err := s.DB.SQL.ExecContext(ctx, `
INSERT INTO library_cloud_source (created_at, updated_at, library_id, account_id, provider, source_type, magnet_url, share_url, share_password, info_hash, title, tmdb_id, year, kind, save_resource)
VALUES (?,?,?,?,?,?,?,?,?,?,?,?,?,?,?)`,
		now, now, libraryID, accountID, provider, sourceType, magnetURL, shareURL, sharePassword, infoHash, title, tmdbID, year, kind, saveResource)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

func (s *Service) upsertCloudFile(ctx context.Context, sourceID int64, target cloudTarget, now string) (int64, string, sql.NullInt64, error) {
	token, err := newPublicToken()
	if err != nil {
		return 0, "", sql.NullInt64{}, err
	}
	var id int64
	var storedToken string
	var linked sql.NullInt64
	err = s.DB.SQL.QueryRowContext(ctx, `
INSERT INTO library_cloud_file (created_at, updated_at, source_id, public_token, logical_key, season, episode, display_name, state)
VALUES (?,?,?,?,?,?,?,?,'pending')
ON CONFLICT(source_id, logical_key) DO UPDATE SET
  updated_at = excluded.updated_at,
  season = excluded.season,
  episode = excluded.episode,
  display_name = excluded.display_name
RETURNING id, public_token, library_file_id`,
		now, now, sourceID, token, target.logicalKey, nullableInt(target.season), nullableInt(target.episode), target.display).Scan(&id, &storedToken, &linked)
	if err != nil {
		return 0, "", sql.NullInt64{}, err
	}
	return id, storedToken, linked, nil
}

func nullableInt(v *int) any {
	if v == nil {
		return nil
	}
	return *v
}

// CloudFileByLibraryFile resolves the cloud file linked to a library file.
// It returns (nil, nil) when the library file is not backed by a cloud source.
func (s *Service) CloudFileByLibraryFile(ctx context.Context, libraryFileID int64) (*CloudFileRecord, error) {
	rec, err := s.scanCloudFileRecord(s.DB.SQL.QueryRowContext(ctx, cloudFileSelect+` WHERE cf.library_file_id = ? ORDER BY cf.id LIMIT 1`, libraryFileID))
	if err == nil {
		return rec, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	rec, err = s.scanCloudFileRecord(s.DB.SQL.QueryRowContext(ctx, cloudFileSelect+`
JOIN library_file lf ON lf.id = ?
WHERE cf.strm_path = lf.file_path AND cs.library_id = lf.library_id
ORDER BY cf.id LIMIT 1`, libraryFileID))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return rec, err
}

// CloudFileByID loads a cloud file record by id.
func (s *Service) CloudFileByID(ctx context.Context, id int64) (*CloudFileRecord, error) {
	return s.scanCloudFileRecord(s.DB.SQL.QueryRowContext(ctx, cloudFileSelect+` WHERE cf.id = ?`, id))
}

// CloudPlaybackByToken loads the record needed by the relay endpoint.
func (s *Service) CloudPlaybackByToken(ctx context.Context, token string) (*CloudFileRecord, error) {
	return s.scanCloudFileRecord(s.DB.SQL.QueryRowContext(ctx, cloudFileSelect+` WHERE cf.public_token = ?`, token))
}

const cloudFileSelect = `
SELECT cf.id, cf.source_id, cs.library_id, cf.library_file_id, cf.public_token, cf.logical_key,
       cf.season, cf.episode, COALESCE(cf.display_name, ''), cf.state, cf.error_message,
       cf.selected_file_no, COALESCE(cf.selected_file_name, ''), COALESCE(cf.selected_file_size, 0),
       COALESCE(cf.remote_file_id, ''), COALESCE(cf.remote_path, ''), COALESCE(cf.remote_size, 0),
       cf.prepared_at, cs.provider, cs.account_id, cs.source_type, cs.magnet_url, COALESCE(cs.share_url, ''), COALESCE(cs.share_password, ''),
       cs.info_hash, COALESCE(cs.title, ''), cs.tmdb_id, COALESCE(cs.year, 0), cs.kind,
       COALESCE(cf.remote_dir_id, ''), COALESCE(cf.remote_dir_path, ''), COALESCE(cf.strm_path, ''),
       COALESCE(cf.keyframe_period, 0), COALESCE(cs.save_resource, 0)
FROM library_cloud_file cf
JOIN library_cloud_source cs ON cs.id = cf.source_id`

type cloudRowScanner interface{ Scan(...any) error }

func (s *Service) scanCloudFileRecord(row cloudRowScanner) (*CloudFileRecord, error) {
	var r CloudFileRecord
	var libFile, account sql.NullInt64
	var season, episode, selectedNo sql.NullInt64
	var prepared sql.NullString
	var errMsg sql.NullString
	var saveResource int
	err := row.Scan(&r.ID, &r.SourceID, &r.LibraryID, &libFile, &r.PublicToken, &r.LogicalKey,
		&season, &episode, &r.DisplayName, &r.State, &errMsg,
		&selectedNo, &r.SelectedFileName, &r.SelectedFileSize,
		&r.RemoteFileID, &r.RemotePath, &r.RemoteSize,
		&prepared, &r.Provider, &account, &r.SourceType, &r.MagnetURL, &r.ShareURL, &r.SharePassword,
		&r.InfoHash, &r.Title, &r.TMDBID, &r.Year, &r.Kind, &r.RemoteDirID, &r.RemoteDirPath, &r.StrmPath,
		&r.KeyframePeriod, &saveResource)
	if err != nil {
		return nil, err
	}
	r.SaveResource = saveResource != 0
	if libFile.Valid {
		v := libFile.Int64
		r.LibraryFileID = &v
	}
	if account.Valid {
		v := account.Int64
		r.AccountID = &v
	}
	if season.Valid {
		v := int(season.Int64)
		r.Season = &v
	}
	if episode.Valid {
		v := int(episode.Int64)
		r.Episode = &v
	}
	if selectedNo.Valid {
		v := int(selectedNo.Int64)
		r.SelectedFileNo = &v
	}
	if prepared.Valid && prepared.String != "" {
		v := prepared.String
		r.PreparedAt = &v
	}
	if errMsg.Valid {
		v := errMsg.String
		r.ErrorMessage = &v
	}
	return &r, nil
}

func (s *Service) cloudFileViewByID(ctx context.Context, id int64) (*CloudFileView, error) {
	rec, err := s.CloudFileByID(ctx, id)
	if err != nil {
		return nil, err
	}
	return s.cloudFileView(ctx, rec)
}

// CloudFileViewByID returns the API view for a cloud file id.
func (s *Service) CloudFileViewByID(ctx context.Context, id int64) (*CloudFileView, error) {
	return s.cloudFileViewByID(ctx, id)
}

func (s *Service) cloudFileView(ctx context.Context, rec *CloudFileRecord) (*CloudFileView, error) {
	v := &CloudFileView{
		ID: rec.ID, SourceID: rec.SourceID, LibraryID: rec.LibraryID, LibraryFileID: rec.LibraryFileID,
		PublicToken: rec.PublicToken, LogicalKey: rec.LogicalKey, Season: rec.Season, Episode: rec.Episode,
		DisplayName: rec.DisplayName, State: rec.State, ErrorMessage: rec.ErrorMessage,
		SelectedFileName: rec.SelectedFileName, RemoteFileID: rec.RemoteFileID,
		PlaybackURL: cloudPlaybackPathPrefix + rec.PublicToken, PreparedAt: rec.PreparedAt,
		SaveResource: rec.SaveResource,
	}
	if task, err := s.LatestCloudTask(ctx, rec.ID); err == nil && task != nil {
		v.JobID = task.JobID
		v.Progress = task.Progress
		v.TaskState = task.State
		if task.CandidatesJSON != "" {
			_ = json.Unmarshal([]byte(task.CandidatesJSON), &v.Candidates)
		}
	}
	return v, nil
}

// CloudFileViewByLibraryFile returns the API view for a library file.
// It returns (nil, nil) when the library file is not backed by a cloud source.
func (s *Service) CloudFileViewByLibraryFile(ctx context.Context, libraryFileID int64) (*CloudFileView, error) {
	rec, err := s.CloudFileByLibraryFile(ctx, libraryFileID)
	if err != nil || rec == nil {
		return nil, err
	}
	return s.cloudFileView(ctx, rec)
}

// SaveCloudSelection remembers which parsed file should be downloaded for a
// logical cloud file.
func (s *Service) SaveCloudSelection(ctx context.Context, id int64, fileNo int, fileName string, size int64) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_cloud_file SET selected_file_no = ?, selected_file_name = ?, selected_file_size = ?, state = 'pending', error_message = NULL, updated_at = ? WHERE id = ?`,
		fileNo, fileName, size, now, id)
	return err
}

// SetCloudState updates the visible preparation state and error message.
func (s *Service) SetCloudState(ctx context.Context, id int64, state, errMsg string) error {
	now := settings.FormatDBTime(time.Now().UTC())
	var msg any
	if strings.TrimSpace(errMsg) != "" {
		msg = errMsg
	}
	_, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_cloud_file SET state = ?, error_message = ?, updated_at = ? WHERE id = ?`, state, msg, now, id)
	return err
}

// MarkCloudReady records the Quark file identity once a single-file task has
// completed.
func (s *Service) MarkCloudReady(ctx context.Context, id int64, remoteFileID, remotePath string, remoteSize int64) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_cloud_file SET state = 'ready', error_message = NULL, remote_file_id = ?, remote_path = ?, remote_size = ?, prepared_at = ?, updated_at = ? WHERE id = ?`,
		remoteFileID, remotePath, remoteSize, now, now, id)
	return err
}

// SetCloudKeyframePeriod caches the probed source GOP period for a cloud file.
func (s *Service) SetCloudKeyframePeriod(ctx context.Context, id int64, period float64) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_cloud_file SET keyframe_period = ?, updated_at = ? WHERE id = ?`, period, now, id)
	return err
}

// UpdateCloudFileDir remembers the Quark folder used by one logical cloud file.
// Folder identity is per file (and therefore per season for TV) so multiple
// seasons imported from the same magnet each keep their own Season NN folder.
func (s *Service) UpdateCloudFileDir(ctx context.Context, cloudFileID int64, dirID, dirPath string) error {
	now := settings.FormatDBTime(time.Now().UTC())
	_, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_cloud_file SET remote_dir_id = ?, remote_dir_path = ?, updated_at = ? WHERE id = ?`, dirID, dirPath, now, cloudFileID)
	return err
}

// CreateCloudTask starts a task record. It returns the new task id.
func (s *Service) CreateCloudTask(ctx context.Context, cloudFileID int64, jobID, state string) (int64, error) {
	now := settings.FormatDBTime(time.Now().UTC())
	res, err := s.DB.SQL.ExecContext(ctx, `INSERT INTO library_cloud_task (created_at, updated_at, cloud_file_id, job_id, state, progress) VALUES (?,?,?,?,?,0)`,
		now, now, cloudFileID, jobID, state)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// SaveCloudCandidates records parsed candidates for a user choice.
func (s *Service) SaveCloudCandidates(ctx context.Context, cloudFileID int64, jobID string, candidates []CloudCandidate) (int64, error) {
	now := settings.FormatDBTime(time.Now().UTC())
	raw, _ := json.Marshal(candidates)
	res, err := s.DB.SQL.ExecContext(ctx, `INSERT INTO library_cloud_task (created_at, updated_at, cloud_file_id, job_id, state, progress, candidates_json, finished_at) VALUES (?,?,?,?,?,0,?,?)`,
		now, now, cloudFileID, jobID, CloudStateNeedsSelect, string(raw), now)
	if err != nil {
		return 0, err
	}
	return res.LastInsertId()
}

// UpdateCloudTask records the Quark task id / state / progress.
func (s *Service) UpdateCloudTask(ctx context.Context, taskID int64, quarkTaskID, state string, progress int, errMsg string) error {
	now := settings.FormatDBTime(time.Now().UTC())
	var msg any
	if strings.TrimSpace(errMsg) != "" {
		msg = errMsg
	}
	_, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_cloud_task SET quark_task_id = CASE WHEN ? <> '' THEN ? ELSE quark_task_id END, state = ?, progress = ?, error_message = ?, updated_at = ? WHERE id = ?`,
		quarkTaskID, quarkTaskID, state, progress, msg, now, taskID)
	return err
}

// FinishCloudTask marks a task terminal.
func (s *Service) FinishCloudTask(ctx context.Context, taskID int64, state, errMsg string, progress int) error {
	now := settings.FormatDBTime(time.Now().UTC())
	var msg any
	if strings.TrimSpace(errMsg) != "" {
		msg = errMsg
	}
	_, err := s.DB.SQL.ExecContext(ctx, `UPDATE library_cloud_task SET state = ?, progress = ?, error_message = ?, finished_at = ?, updated_at = ? WHERE id = ?`,
		state, progress, msg, now, now, taskID)
	return err
}

// LatestCloudTask returns the newest task for a cloud file, if any.
func (s *Service) LatestCloudTask(ctx context.Context, cloudFileID int64) (*CloudTaskRecord, error) {
	var t CloudTaskRecord
	var jobID, quarkTaskID, candidates, errMsg sql.NullString
	err := s.DB.SQL.QueryRowContext(ctx, `SELECT id, cloud_file_id, COALESCE(job_id, ''), COALESCE(quark_task_id, ''), state, progress, COALESCE(candidates_json, ''), COALESCE(error_message, '') FROM library_cloud_task WHERE cloud_file_id = ? ORDER BY id DESC LIMIT 1`, cloudFileID).
		Scan(&t.ID, &t.CloudFileID, &jobID, &quarkTaskID, &t.State, &t.Progress, &candidates, &errMsg)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	t.JobID = jobID.String
	t.QuarkTaskID = quarkTaskID.String
	t.CandidatesJSON = candidates.String
	t.ErrorMessage = errMsg.String
	return &t, nil
}

// ActiveCloudTask returns the newest unfinished download task that can be
// resumed on the next prepare attempt.
func (s *Service) ActiveCloudTask(ctx context.Context, cloudFileID int64) (*CloudTaskRecord, error) {
	t, err := s.LatestCloudTask(ctx, cloudFileID)
	if err != nil || t == nil {
		return nil, err
	}
	if t.QuarkTaskID != "" && (t.State == CloudStateDownloading || t.State == CloudStateParsing) {
		return t, nil
	}
	return nil, nil
}

// normalizeCloudPath returns a cleaned absolute Quark folder path, falling
// back to the default when the configured value is empty.
func normalizeCloudPath(configured, fallback string) string {
	p := strings.TrimSpace(configured)
	if p == "" {
		p = fallback
	}
	p = strings.ReplaceAll(p, "\\", "/")
	if !strings.HasPrefix(p, "/") {
		p = "/" + p
	}
	p = path.Clean(p)
	if p == "." || p == "" {
		p = fallback
	}
	return p
}

// CloudTransferPath returns the Quark offline-download (transfer) root.
func CloudTransferPath(configured string) string {
	return normalizeCloudPath(configured, cloudDefaultTransferPath)
}

// CloudOrganizePath returns the organized library root where classified files
// are moved after a completed save download.
func CloudOrganizePath(configured string) string {
	return normalizeCloudPath(configured, cloudDefaultOrganizePath)
}

// CloudFolderPath returns the per-resource folder under the given root:
// 片名 (年份) [tmdb-id], with a Season NN child for TV.
func CloudFolderPath(root, title string, year int, tmdbID int64, kind string, season *int) string {
	root = strings.TrimRight(normalizeCloudPath(root, cloudDefaultTransferPath), "/")
	name := cloudSafeName(title)
	if year > 0 {
		name = fmt.Sprintf("%s (%d)", name, year)
	}
	if tmdbID > 0 {
		name = fmt.Sprintf("%s [tmdb-%d]", name, tmdbID)
	}
	folder := root + "/" + name
	if kind == "tv" && season != nil {
		folder += fmt.Sprintf("/Season %02d", *season)
	}
	return folder
}

// cleanupCloudForLibraryFiles removes cloud file records linked to the given
// library_file rows (by link or by .strm path) and returns their .strm paths
// so the caller can delete them after committing. Quark source files are never
// deleted here: deleting a library entry only forgets our record.
func (s *Service) cleanupCloudForLibraryFiles(ctx context.Context, tx *sql.Tx, fileIDs []int64) ([]string, error) {
	if len(fileIDs) == 0 {
		return nil, nil
	}
	ph := strings.TrimSuffix(strings.Repeat("?,", len(fileIDs)), ",")
	args := make([]any, 0, len(fileIDs)*2)
	for _, id := range fileIDs {
		args = append(args, id)
	}
	// The same placeholders are needed twice (link id + path subquery); build
	// two argument lists explicitly.
	pathArgs := make([]any, 0, len(fileIDs))
	for _, id := range fileIDs {
		pathArgs = append(pathArgs, id)
	}
	query := `SELECT cf.id, cf.source_id, COALESCE(cf.strm_path, '')
FROM library_cloud_file cf
WHERE cf.library_file_id IN (` + ph + `)
   OR (cf.strm_path IS NOT NULL AND cf.strm_path IN (SELECT file_path FROM library_file WHERE id IN (` + ph + `)))`
	rows, err := tx.QueryContext(ctx, query, append(args, pathArgs...)...)
	if err != nil {
		return nil, err
	}
	var cloudIDs, sourceIDs []int64
	var strmPaths []string
	seenSource := map[int64]bool{}
	for rows.Next() {
		var cid, sid int64
		var sp string
		if err := rows.Scan(&cid, &sid, &sp); err != nil {
			_ = rows.Close()
			return nil, err
		}
		cloudIDs = append(cloudIDs, cid)
		if !seenSource[sid] {
			seenSource[sid] = true
			sourceIDs = append(sourceIDs, sid)
		}
		if sp != "" {
			strmPaths = append(strmPaths, sp)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	for _, cid := range cloudIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM library_cloud_file WHERE id = ?`, cid); err != nil {
			return nil, err
		}
	}
	for _, sid := range sourceIDs {
		_, _ = tx.ExecContext(ctx, `DELETE FROM library_cloud_source WHERE id = ? AND NOT EXISTS (SELECT 1 FROM library_cloud_file WHERE source_id = ?)`, sid, sid)
	}
	return strmPaths, nil
}

// cleanupCloudForLibrary removes all cloud records for a library and returns
// the .strm paths to delete after the library row is gone.
func (s *Service) cleanupCloudForLibrary(ctx context.Context, tx *sql.Tx, libraryID int64) ([]string, error) {
	rows, err := tx.QueryContext(ctx, `
SELECT cf.id, cf.source_id, COALESCE(cf.strm_path, '')
FROM library_cloud_file cf JOIN library_cloud_source cs ON cs.id = cf.source_id
WHERE cs.library_id = ?`, libraryID)
	if err != nil {
		return nil, err
	}
	var cloudIDs, sourceIDs []int64
	var strmPaths []string
	seenSource := map[int64]bool{}
	for rows.Next() {
		var cid, sid int64
		var sp string
		if err := rows.Scan(&cid, &sid, &sp); err != nil {
			_ = rows.Close()
			return nil, err
		}
		cloudIDs = append(cloudIDs, cid)
		if !seenSource[sid] {
			seenSource[sid] = true
			sourceIDs = append(sourceIDs, sid)
		}
		if sp != "" {
			strmPaths = append(strmPaths, sp)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	for _, cid := range cloudIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM library_cloud_file WHERE id = ?`, cid); err != nil {
			return nil, err
		}
	}
	for _, sid := range sourceIDs {
		if _, err := tx.ExecContext(ctx, `DELETE FROM library_cloud_source WHERE id = ?`, sid); err != nil {
			return nil, err
		}
	}
	return strmPaths, nil
}

func removeCloudStrmPaths(paths []string) {
	for _, p := range paths {
		if strings.TrimSpace(p) == "" {
			continue
		}
		_ = os.Remove(p)
	}
}
