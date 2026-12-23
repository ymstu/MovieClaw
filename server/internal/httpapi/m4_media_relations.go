package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
)

const m4SegmentHeadSnapMs = 15000

type m4PlaybackSegment struct {
	Type    string `json:"type"`
	StartMs int    `json:"start_ms"`
	EndMs   int    `json:"end_ms"`
	ToEnd   bool   `json:"to_end"`
}

type m4ItemFileSegmentsView struct {
	FileID          int64               `json:"file_id"`
	Season          int                 `json:"season"`
	Episode         int                 `json:"episode"`
	DurationSeconds *int                `json:"duration_seconds"`
	Segments        []m4PlaybackSegment `json:"segments"`
}

func m4IsChineseTitle(ctx context.Context, a *App, mediaItemID int64) bool {
	var language, countries sql.NullString
	err := a.DB.SQL.QueryRowContext(ctx,
		`SELECT original_language, origin_countries FROM media_metadata WHERE media_item_id = ?`,
		mediaItemID).Scan(&language, &countries)
	if err != nil {
		return false
	}
	if language.Valid && (language.String == "zh" || language.String == "cn") {
		return true
	}
	if countries.Valid && strings.TrimSpace(countries.String) != "" {
		var list []string
		if json.Unmarshal([]byte(countries.String), &list) == nil {
			for _, c := range list {
				if c == "CN" {
					return true
				}
			}
		}
	}
	return false
}

func m4SnapChineseHeads(ctx context.Context, a *App, mediaItemID int64, segments []m4PlaybackSegment) []m4PlaybackSegment {
	heads := make([]int, 0)
	isHead := make([]bool, len(segments))
	for i, s := range segments {
		if s.Type != "outro" && s.StartMs <= m4SegmentHeadSnapMs {
			heads = append(heads, i)
			isHead[i] = true
		}
	}
	if len(heads) == 0 {
		return segments
	}
	if len(heads) == 1 && segments[heads[0]].StartMs == 0 {
		return segments
	}
	if !m4IsChineseTitle(ctx, a, mediaItemID) {
		return segments
	}
	best := heads[0]
	for _, idx := range heads[1:] {
		if segments[idx].EndMs > segments[best].EndMs {
			best = idx
		}
	}
	merged := segments[best]
	merged.StartMs = 0
	out := make([]m4PlaybackSegment, 0, len(segments)-len(heads)+1)
	out = append(out, merged)
	for i, s := range segments {
		if !isHead[i] {
			out = append(out, s)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].StartMs < out[j].StartMs })
	return out
}

func (a *App) m4SegmentsForFile(ctx context.Context, fileID int64) ([]m4PlaybackSegment, error) {
	empty := []m4PlaybackSegment{}
	if fileID <= 0 {
		return empty, nil
	}
	var segJSON sql.NullString
	var fingerprint string
	var sourceSize, algoVersion sql.NullInt64
	var kind string
	var detect bool
	var mediaItemID sql.NullInt64
	err := a.DB.SQL.QueryRowContext(ctx, `
SELECT ms.segments, ms.fingerprint_status, ms.source_size, ms.algo_version,
       lib.kind, lib.detect_media_segments, lf.media_item_id
FROM media_segment ms
JOIN library_file lf ON lf.id = ms.library_file_id
JOIN library lib ON lib.id = lf.library_id
WHERE ms.library_file_id = ?`, fileID).Scan(
		&segJSON, &fingerprint, &sourceSize, &algoVersion, &kind, &detect, &mediaItemID)
	if errors.Is(err, sql.ErrNoRows) {
		return empty, nil
	}
	if err != nil {
		return empty, err
	}
	if !segJSON.Valid || strings.TrimSpace(segJSON.String) == "" || segJSON.String == "null" ||
		strings.TrimSpace(segJSON.String) == "[]" {
		return empty, nil
	}
	if fingerprint != "ok" || !sourceSize.Valid || !algoVersion.Valid ||
		algoVersion.Int64 != 10 || kind != "tv" || !detect {
		return empty, nil
	}
	var fileSize int64
	if err := a.DB.SQL.QueryRowContext(ctx, `SELECT size_bytes FROM library_file WHERE id = ?`, fileID).Scan(&fileSize); err != nil {
		return empty, nil
	}
	if sourceSize.Int64 != fileSize {
		return empty, nil
	}
	var segments []m4PlaybackSegment
	if err := json.Unmarshal([]byte(segJSON.String), &segments); err != nil {
		return empty, nil
	}
	if len(segments) == 0 {
		return empty, nil
	}
	for i := range segments {
		if segments[i].Type == "" {
			return empty, nil
		}
	}
	if mediaItemID.Valid {
		segments = m4SnapChineseHeads(ctx, a, mediaItemID.Int64, segments)
	}
	return segments, nil
}

func (a *App) handleItemSegments(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	libraryID, ok1 := int64Param(chi.URLParam(r, "library_id"))
	mediaItemID, ok2 := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok1 || !ok2 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemRemoved", nil))
		return
	}
	var seasonFilter *int
	if raw, present := r.URL.Query()["season"]; present {
		value := ""
		if len(raw) > 0 {
			value = raw[0]
		}
		parsed, err := strconv.Atoi(strings.TrimSpace(value))
		if err != nil || parsed < 0 {
			validationError(w, r, locale, []map[string]any{
				detail("int_parsing", []string{"query", "season"}, "Input should be a valid integer greater than or equal to 0", value),
			})
			return
		}
		seasonFilter = &parsed
	}
	var title string
	err := a.DB.SQL.QueryRowContext(r.Context(), `SELECT title FROM media_item WHERE id = ?`, mediaItemID).Scan(&title)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemRemoved", nil))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	rows, err := a.DB.SQL.QueryContext(r.Context(), `
SELECT id, season_number, episode_number, duration_seconds, state
FROM library_file
WHERE library_id = ? AND media_item_id = ?
ORDER BY season_number, episode_number, id`, libraryID, mediaItemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	type rowData struct {
		id       int64
		season   int
		episode  int
		duration sql.NullInt64
		state    string
	}
	var fileRows []rowData
	for rows.Next() {
		var rd rowData
		if err := rows.Scan(&rd.id, &rd.season, &rd.episode, &rd.duration, &rd.state); err != nil {
			_ = rows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		fileRows = append(fileRows, rd)
	}
	if err := rows.Close(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	if len(fileRows) == 0 {
		writeAppError(w, r, locale, apperr.NotFound("errors.library.itemHasNoFiles", map[string]any{"title": title}))
		return
	}
	views := make([]m4ItemFileSegmentsView, 0, len(fileRows))
	for _, row := range fileRows {
		if row.state != "in_place" {
			continue
		}
		if seasonFilter != nil && row.season != *seasonFilter {
			continue
		}
		segments, err := a.m4SegmentsForFile(r.Context(), row.id)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		if segments == nil {
			segments = []m4PlaybackSegment{}
		}
		views = append(views, m4ItemFileSegmentsView{
			FileID:          row.id,
			Season:          row.season,
			Episode:         row.episode,
			DurationSeconds: nullInt(row.duration),
			Segments:        segments,
		})
	}
	writeOK(w, views, "success")
}

// --- item relations ---

type m4TorrentRelationView struct {
	InfoHash         string  `json:"info_hash"`
	DownloaderID     *int64  `json:"downloader_id"`
	DownloaderName   *string `json:"downloader_name"`
	Title            *string `json:"title"`
	Source           string  `json:"source"`
	SiteID           *string `json:"site_id"`
	TorrentID        *string `json:"torrent_id"`
	OwnedByMovieclaw *bool   `json:"owned_by_movieclaw"`
	HitAndRun        *bool   `json:"hit_and_run"`
	Status           *string `json:"status"`
	Units            [][]int `json:"units"`
	FileIDs          []int64 `json:"file_ids"`
	OtherFileIDs     []int64 `json:"other_file_ids"`
}

type m4ItemRelationsView struct {
	MediaItemID        int64                   `json:"media_item_id"`
	SubscriptionID     *int64                  `json:"subscription_id"`
	SubscriptionStatus *string                 `json:"subscription_status"`
	Torrents           []m4TorrentRelationView `json:"torrents"`
}

type m4RelationFileRow struct {
	FileID       int64
	InfoHash     string
	DownloaderID sql.NullInt64
	SiteID       sql.NullString
	TorrentID    sql.NullString
	Season       sql.NullInt64
	Episode      sql.NullInt64
}

type m4RelationKey struct {
	DownloaderID    int64
	HasDownloaderID bool
	InfoHash        string
}

func m4BoolPtr(v bool) *bool { return &v }

func m4ParseUnits(raw string) [][]int {
	out := [][]int{}
	raw = strings.TrimSpace(raw)
	if raw == "" || raw == "null" {
		return out
	}
	var decoded []any
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&decoded); err != nil {
		return out
	}
	for _, item := range decoded {
		pair, ok := item.([]any)
		if !ok || len(pair) != 2 {
			continue
		}
		a, okA := m4JSONInt(pair[0])
		b, okB := m4JSONInt(pair[1])
		if !okA || !okB {
			continue
		}
		out = append(out, []int{a, b})
	}
	return out
}

func m4JSONInt(v any) (int, bool) {
	switch x := v.(type) {
	case json.Number:
		n, err := x.Int64()
		if err != nil {
			return 0, false
		}
		return int(n), true
	case float64:
		return int(x), true
	case int:
		return x, true
	case string:
		n, err := strconv.Atoi(strings.TrimSpace(x))
		if err != nil {
			return 0, false
		}
		return n, true
	}
	return 0, false
}

func (a *App) handleItemRelations(w http.ResponseWriter, r *http.Request) {
	locale := localeFrom(r)
	p, ok := a.requireLogin(w, r, locale)
	if !ok {
		return
	}
	if !requireAdminPrincipal(w, r, p) {
		return
	}
	libraryID, ok1 := int64Param(chi.URLParam(r, "library_id"))
	mediaItemID, ok2 := int64Param(chi.URLParam(r, "media_item_id"))
	if !ok1 || !ok2 {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloadSources.itemMissing", nil))
		return
	}
	ctx := r.Context()
	var one int
	err := a.DB.SQL.QueryRowContext(ctx, `SELECT 1 FROM media_item WHERE id = ?`, mediaItemID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloadSources.itemMissing", nil))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	err = a.DB.SQL.QueryRowContext(ctx,
		`SELECT 1 FROM library_file WHERE library_id = ? AND media_item_id = ? LIMIT 1`,
		libraryID, mediaItemID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, apperr.NotFound("errors.downloadSources.itemMissing", nil))
		return
	}
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}

	names := map[int64]string{}
	nameRows, err := a.DB.SQL.QueryContext(ctx, `SELECT id, name FROM downloader_client`)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for nameRows.Next() {
		var id int64
		var name string
		if err := nameRows.Scan(&id, &name); err != nil {
			_ = nameRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		names[id] = name
	}
	if err := nameRows.Close(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	downloaderName := func(id sql.NullInt64) *string {
		if !id.Valid {
			return nil
		}
		if name, ok := names[id.Int64]; ok {
			v := name
			return &v
		}
		return nil
	}

	var subscriptionID *int64
	var subscriptionStatus *string
	var subID int64
	var subStatus string
	err = a.DB.SQL.QueryRowContext(ctx,
		`SELECT id, status FROM subscription WHERE media_item_id = ? LIMIT 1`,
		mediaItemID).Scan(&subID, &subStatus)
	hasSubscription := false
	if err == nil {
		hasSubscription = true
		idCopy := subID
		subscriptionID = &idCopy
		statusCopy := subStatus
		subscriptionStatus = &statusCopy
	} else if !errors.Is(err, sql.ErrNoRows) {
		writeAppError(w, r, locale, err)
		return
	}

	fileRows, err := func() ([]m4RelationFileRow, error) {
		rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT lf.id, dfs.info_hash, dfs.downloader_id, dfs.site_id, dfs.torrent_id,
       lf.season_number, lf.episode_number
FROM library_file lf
JOIN download_file_source dfs ON dfs.library_file_id = lf.id
WHERE lf.media_item_id = ? AND dfs.info_hash IS NOT NULL
ORDER BY lf.id, dfs.id`, mediaItemID)
		if err != nil {
			return nil, err
		}
		defer func() { _ = rows.Close() }()
		var out []m4RelationFileRow
		for rows.Next() {
			var row m4RelationFileRow
			if err := rows.Scan(&row.FileID, &row.InfoHash, &row.DownloaderID, &row.SiteID,
				&row.TorrentID, &row.Season, &row.Episode); err != nil {
				return nil, err
			}
			out = append(out, row)
		}
		return out, rows.Err()
	}()
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	filesByHash := map[string][]int64{}
	for _, row := range fileRows {
		hash := strings.ToLower(row.InfoHash)
		filesByHash[hash] = append(filesByHash[hash], row.FileID)
	}

	links := map[m4RelationKey]*m4TorrentRelationView{}
	var ordered []*m4TorrentRelationView
	addLink := func(link *m4TorrentRelationView) {
		key := m4RelationKey{InfoHash: link.InfoHash}
		if link.DownloaderID != nil {
			key.DownloaderID = *link.DownloaderID
			key.HasDownloaderID = true
		}
		if _, exists := links[key]; exists {
			return
		}
		links[key] = link
		ordered = append(ordered, link)
	}

	if hasSubscription {
		rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT downloader_id, info_hash, site_id, torrent_id, torrent_title, units,
       download_name, owned_by_movieclaw, hit_and_run, status
FROM subscription_download_attempt
WHERE subscription_id = ?
ORDER BY id`, subID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		for rows.Next() {
			var downloader sql.NullInt64
			var infoHash string
			var siteID, torrentID, torrentTitle, unitsRaw, downloadName sql.NullString
			var owned bool
			var hitAndRun sql.NullBool
			var status string
			if err := rows.Scan(&downloader, &infoHash, &siteID, &torrentID, &torrentTitle,
				&unitsRaw, &downloadName, &owned, &hitAndRun, &status); err != nil {
				_ = rows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			hash := strings.ToLower(infoHash)
			var title *string
			if torrentTitle.Valid && torrentTitle.String != "" {
				v := torrentTitle.String
				title = &v
			} else if downloadName.Valid && downloadName.String != "" {
				v := downloadName.String
				title = &v
			}
			var downloaderID *int64
			if downloader.Valid {
				v := downloader.Int64
				downloaderID = &v
			}
			var hit *bool
			if hitAndRun.Valid {
				hit = m4BoolPtr(hitAndRun.Bool)
			}
			statusCopy := status
			fileIDs := append([]int64{}, filesByHash[hash]...)
			addLink(&m4TorrentRelationView{
				InfoHash:         hash,
				DownloaderID:     downloaderID,
				DownloaderName:   downloaderName(downloader),
				Title:            title,
				Source:           "subscription",
				SiteID:           nullStr(siteID),
				TorrentID:        nullStr(torrentID),
				OwnedByMovieclaw: m4BoolPtr(owned),
				HitAndRun:        hit,
				Status:           &statusCopy,
				Units:            m4ParseUnits(unitsRaw.String),
				FileIDs:          fileIDs,
				OtherFileIDs:     []int64{},
			})
		}
		if err := rows.Close(); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}

	intentRows, err := a.DB.SQL.QueryContext(ctx, `
SELECT info_hash, downloader_id, site_id, torrent_id, download_name
FROM manual_download_intent
WHERE media_item_id = ?
ORDER BY id`, mediaItemID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	for intentRows.Next() {
		var infoHash string
		var downloader sql.NullInt64
		var siteID, torrentID, downloadName sql.NullString
		if err := intentRows.Scan(&infoHash, &downloader, &siteID, &torrentID, &downloadName); err != nil {
			_ = intentRows.Close()
			writeAppError(w, r, locale, err)
			return
		}
		hash := strings.ToLower(infoHash)
		var downloaderID *int64
		if downloader.Valid {
			v := downloader.Int64
			downloaderID = &v
		}
		fileIDs := append([]int64{}, filesByHash[hash]...)
		addLink(&m4TorrentRelationView{
			InfoHash:         hash,
			DownloaderID:     downloaderID,
			DownloaderName:   downloaderName(downloader),
			Title:            nullStr(downloadName),
			Source:           "manual",
			SiteID:           nullStr(siteID),
			TorrentID:        nullStr(torrentID),
			OwnedByMovieclaw: m4BoolPtr(true),
			Units:            [][]int{},
			FileIDs:          fileIDs,
			OtherFileIDs:     []int64{},
		})
	}
	if err := intentRows.Close(); err != nil {
		writeAppError(w, r, locale, err)
		return
	}

	for _, row := range fileRows {
		hash := strings.ToLower(row.InfoHash)
		duplicate := false
		for _, link := range ordered {
			if link.InfoHash == hash {
				duplicate = true
				break
			}
		}
		if duplicate {
			continue
		}
		unitSet := map[[2]int]bool{}
		for _, other := range fileRows {
			if strings.ToLower(other.InfoHash) != hash || !other.Season.Valid || !other.Episode.Valid {
				continue
			}
			unitSet[[2]int{int(other.Season.Int64), int(other.Episode.Int64)}] = true
		}
		unitsList := make([][2]int, 0, len(unitSet))
		for unit := range unitSet {
			unitsList = append(unitsList, unit)
		}
		sort.Slice(unitsList, func(i, j int) bool {
			if unitsList[i][0] != unitsList[j][0] {
				return unitsList[i][0] < unitsList[j][0]
			}
			return unitsList[i][1] < unitsList[j][1]
		})
		units := make([][]int, 0, len(unitsList))
		for _, unit := range unitsList {
			units = append(units, []int{unit[0], unit[1]})
		}
		var downloaderID *int64
		if row.DownloaderID.Valid {
			v := row.DownloaderID.Int64
			downloaderID = &v
		}
		fileIDs := append([]int64{}, filesByHash[hash]...)
		addLink(&m4TorrentRelationView{
			InfoHash:       hash,
			DownloaderID:   downloaderID,
			DownloaderName: downloaderName(row.DownloaderID),
			Title:          nil,
			Source:         "file",
			SiteID:         nullStr(row.SiteID),
			TorrentID:      nullStr(row.TorrentID),
			Units:          units,
			FileIDs:        fileIDs,
			OtherFileIDs:   []int64{},
		})
	}

	hashes := map[string]bool{}
	for _, link := range ordered {
		hashes[link.InfoHash] = true
	}
	others := map[string][]int64{}
	if len(hashes) > 0 {
		rows, err := a.DB.SQL.QueryContext(ctx, `
SELECT lf.id, dfs.info_hash
FROM download_file_source dfs
JOIN library_file lf ON lf.id = dfs.library_file_id
WHERE dfs.info_hash IS NOT NULL
  AND (lf.media_item_id IS NULL OR lf.media_item_id != ?)
ORDER BY lf.id, dfs.id`, mediaItemID)
		if err != nil {
			writeAppError(w, r, locale, err)
			return
		}
		for rows.Next() {
			var fileID int64
			var infoHash string
			if err := rows.Scan(&fileID, &infoHash); err != nil {
				_ = rows.Close()
				writeAppError(w, r, locale, err)
				return
			}
			hash := strings.ToLower(infoHash)
			if hashes[hash] {
				others[hash] = append(others[hash], fileID)
			}
		}
		if err := rows.Close(); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	torrents := make([]m4TorrentRelationView, 0, len(ordered))
	for _, link := range ordered {
		otherIDs := append([]int64{}, others[link.InfoHash]...)
		sort.Slice(otherIDs, func(i, j int) bool { return otherIDs[i] < otherIDs[j] })
		if otherIDs == nil {
			otherIDs = []int64{}
		}
		copyLink := *link
		copyLink.OtherFileIDs = otherIDs
		if copyLink.Units == nil {
			copyLink.Units = [][]int{}
		}
		if copyLink.FileIDs == nil {
			copyLink.FileIDs = []int64{}
		}
		torrents = append(torrents, copyLink)
	}
	writeOK(w, m4ItemRelationsView{
		MediaItemID:        mediaItemID,
		SubscriptionID:     subscriptionID,
		SubscriptionStatus: subscriptionStatus,
		Torrents:           torrents,
	}, "success")
}
