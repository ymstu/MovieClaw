package httpapi

import (
	"context"
	"database/sql"
	"net/http"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

// duplicatePageLimitMax mirrors PAGE_LIMIT_MAX in library_recycle.py.
const duplicatePageLimitMax = 100

// registerDuplicateRoutes wires the duplicate-file endpoints. The static
// /libraries/duplicate-files paths are registered before the {library_id}
// templates so chi keeps them as their own routes.
func (a *App) registerDuplicateRoutes(r chi.Router) {
	r.Get("/api/v1/libraries/duplicate-files", a.handleDuplicateList)
	r.Post("/api/v1/libraries/duplicate-files/scan", a.handleDuplicateScan)
	r.Post("/api/v1/libraries/duplicate-files/resolve", a.handleDuplicateResolve)
	r.Post("/api/v1/libraries/duplicate-files/resolve-all", a.handleDuplicateResolveAll)
}

// duplicateFileView mirrors DuplicateFileView.
type duplicateFileView struct {
	ID            int64   `json:"id"`
	FileName      string  `json:"file_name"`
	FilePath      string  `json:"file_path"`
	QualityLabel  string  `json:"quality_label"`
	QualityKey    *string `json:"quality_key"`
	OriginKey     *string `json:"origin_key"`
	SizeBytes     int64   `json:"size_bytes"`
	BitRate       *int64  `json:"bit_rate"`
	Resolution    *string `json:"resolution"`
	MediaSource   *string `json:"media_source"`
	HDR           *string `json:"hdr"`
	VideoCodec    *string `json:"video_codec"`
	AudioLabel    *string `json:"audio_label"`
	Origin        any     `json:"origin"`
	VersionKey    string  `json:"version_key"`
	Suggested     bool    `json:"suggested"`
	SuggestReason *string `json:"suggest_reason"`
	KeptAt        *string `json:"kept_at"`
}

// duplicateUnitView mirrors DuplicateUnitView.
type duplicateUnitView struct {
	SeasonNumber  int                 `json:"season_number"`
	EpisodeNumber int                 `json:"episode_number"`
	Bucket        string              `json:"bucket"`
	Files         []duplicateFileView `json:"files"`
}

// duplicateVersionView mirrors DuplicateVersionView.
type duplicateVersionView struct {
	Key          string  `json:"key"`
	QualityLabel string  `json:"quality_label"`
	QualityKey   *string `json:"quality_key"`
	OriginLabel  string  `json:"origin_label"`
	OriginKey    *string `json:"origin_key"`
	Episodes     []int   `json:"episodes"`
	Bytes        int64   `json:"bytes"`
	Suggested    bool    `json:"suggested"`
}

// duplicateSeasonView mirrors DuplicateSeasonView.
type duplicateSeasonView struct {
	SeasonNumber int                    `json:"season_number"`
	Bucket       string                 `json:"bucket"`
	Uniform      bool                   `json:"uniform"`
	Versions     []duplicateVersionView `json:"versions"`
	Units        []duplicateUnitView    `json:"units"`
}

// duplicateItemView mirrors DuplicateItemView.
type duplicateItemView struct {
	Library   library.TrashedLibraryRef `json:"library"`
	MediaItem library.TrashedItemRef    `json:"media_item"`
	Seasons   []duplicateSeasonView     `json:"seasons"`
}

// duplicateGroupView mirrors DuplicateGroupView.
type duplicateGroupView struct {
	Key   string `json:"key"`
	Label string `json:"label"`
	Hint  string `json:"hint"`
	Units int    `json:"units"`
	Files int    `json:"files"`
	Bytes int64  `json:"bytes"`
}

// duplicateScanStateView mirrors DuplicateScanStateView.
type duplicateScanStateView struct {
	Status         *string  `json:"status"`
	JobID          *string  `json:"job_id"`
	Message        *string  `json:"message"`
	Percent        *float64 `json:"percent"`
	ScannedAt      *string  `json:"scanned_at"`
	UpgradingUnits int      `json:"upgrading_units"`
	KeepOldItems   int      `json:"keep_old_items"`
}

// duplicateFilesData mirrors DuplicateFilesData.
type duplicateFilesData struct {
	Scan         duplicateScanStateView `json:"scan"`
	Tiers        []duplicateGroupView   `json:"tiers"`
	ReviewGroups []duplicateGroupView   `json:"review_groups"`
	TotalUnits   int                    `json:"total_units"`
	TotalFiles   int                    `json:"total_files"`
	TotalBytes   int64                  `json:"total_bytes"`
	TotalItems   int                    `json:"total_items"`
	Items        []duplicateItemView    `json:"items"`
}

func (a *App) handleDuplicateList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	q := r.URL.Query()

	// Numeric query parameters validate first: the reference validates them
	// while parsing the request, before the handler runs.
	limit := 20
	if raw := q.Get("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", "limit"}, "Input should be a valid integer, unable to parse string as an integer", raw)})
			return
		}
		if n < 0 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "limit"}, "Input should be greater than or equal to 0", raw)})
			return
		}
		if n > duplicatePageLimitMax {
			validationError(w, r, locale, []map[string]any{detail("less_than_equal", []string{"query", "limit"}, "Input should be less than or equal to 100", raw)})
			return
		}
		limit = n
	}
	offset := 0
	if raw := q.Get("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			validationError(w, r, locale, []map[string]any{detail("greater_than_equal", []string{"query", "offset"}, "Input should be greater than or equal to 0", raw)})
			return
		}
		offset = n
	}
	var libraryID, mediaItemID *int64
	for _, spec := range []struct {
		name   string
		target **int64
	}{
		{"library_id", &libraryID},
		{"media_item_id", &mediaItemID},
	} {
		raw := q.Get(spec.name)
		if raw == "" {
			continue
		}
		n, err := strconv.ParseInt(raw, 10, 64)
		if err != nil {
			validationError(w, r, locale, []map[string]any{detail("int_parsing", []string{"query", spec.name}, "Input should be a valid integer", raw)})
			return
		}
		value := n
		*spec.target = &value
	}

	var tier, reviewKind *string
	if raw := q.Get("tier"); raw != "" {
		switch raw {
		case "safe", "suggested", "review":
			value := raw
			tier = &value
		default:
			writeAppError(w, r, locale, apperr.BadRequest("errors.duplicates.tierInvalid", nil))
			return
		}
	}
	if raw := q.Get("review_kind"); raw != "" {
		switch raw {
		case "resolution", "hdr", "unknown", "same_tier":
			value := raw
			reviewKind = &value
		default:
			writeAppError(w, r, locale, apperr.BadRequest("errors.duplicates.reviewKindInvalid", nil))
			return
		}
	}

	state, err := a.Library.ScanState(ctx, locale)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	summary, err := a.Library.SummarizeDuplicateUnits(ctx, libraryID)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	total, items, err := a.Library.ListDuplicateItems(ctx, library.DuplicateListFilter{
		Tier:        tier,
		ReviewKind:  reviewKind,
		LibraryID:   libraryID,
		MediaItemID: mediaItemID,
		Q:           q.Get("q"),
		Limit:       limit,
		Offset:      offset,
	})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}

	data := duplicateFilesData{
		Scan:         duplicateScanStateDTO(state),
		Tiers:        make([]duplicateGroupView, 0, len(summary.Tiers)),
		ReviewGroups: make([]duplicateGroupView, 0, len(summary.ReviewGroups)),
		TotalUnits:   summary.TotalUnits,
		TotalFiles:   summary.TotalFiles,
		TotalBytes:   summary.TotalBytes,
		TotalItems:   total,
		Items:        make([]duplicateItemView, 0, len(items)),
	}
	for _, group := range summary.Tiers {
		data.Tiers = append(data.Tiers, duplicateGroupDTO(locale, group, true))
	}
	for _, group := range summary.ReviewGroups {
		data.ReviewGroups = append(data.ReviewGroups, duplicateGroupDTO(locale, group, false))
	}
	for _, item := range items {
		data.Items = append(data.Items, a.duplicateItemDTO(locale, item))
	}
	writeOK(w, data, "success")
}

func (a *App) handleDuplicateScan(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	principal := principalFromContext(ctx)
	actorKind, actorName, actorID := "", "", ""
	if principal != nil {
		actorKind = principal.Kind
		actorName = principal.Name
		if principal.MemberID != 0 {
			actorID = strconv.FormatInt(principal.MemberID, 10)
		}
	}
	job, created, err := a.Library.EnqueueDuplicateScan(ctx, actorKind, actorName, actorID, clientOrigin(r, principal))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	a.Dispatcher.Wake()
	key := "library.duplicates.scanStarted"
	if !created {
		key = "library.duplicates.scanRunning"
	}
	writeJSONStatus(w, http.StatusAccepted, map[string]any{
		"started": true, "job_id": job.ID, "created": created,
	}, i18n.T(locale, key, nil))
}

func duplicateScanStateDTO(state *library.DuplicateScanState) duplicateScanStateView {
	return duplicateScanStateView{
		Status:         state.Status,
		JobID:          state.JobID,
		Message:        state.Message,
		Percent:        state.Percent,
		ScannedAt:      state.ScannedAt,
		UpgradingUnits: state.UpgradingUnits,
		KeepOldItems:   state.KeepOldItems,
	}
}

// duplicateGroupDTO renders one tier or review group. The label and hint come
// from the catalog, so the reader's language decides the text.
func duplicateGroupDTO(locale string, group library.DuplicateGroupStats, isTier bool) duplicateGroupView {
	scope := "review"
	if isTier {
		scope = "tier"
	}
	suffix := group.Key
	if suffix == "same_tier" {
		suffix = "sameTier"
	}
	return duplicateGroupView{
		Key:   group.Key,
		Label: i18n.T(locale, "library.duplicates."+scope+"Label."+suffix, nil),
		Hint:  i18n.T(locale, "library.duplicates."+scope+"Hint."+suffix, nil),
		Units: group.Units,
		Files: group.Files,
		Bytes: group.Bytes,
	}
}

func (a *App) duplicateItemDTO(locale string, item library.DupItem) duplicateItemView {
	var posterFile sql.NullString
	if item.Item.PosterFile != "" {
		posterFile = sql.NullString{String: item.Item.PosterFile, Valid: true}
	}
	var year *int
	if item.Item.Year != nil {
		v := int(*item.Item.Year)
		year = &v
	}
	seasons := make([]duplicateSeasonView, 0, len(item.Seasons))
	for _, season := range item.Seasons {
		versions := make([]duplicateVersionView, 0, len(season.Versions))
		for _, version := range season.Versions {
			qualityKey := version.QualityLabel
			originKey := version.OriginLabel
			versions = append(versions, duplicateVersionView{
				Key:          version.Key,
				QualityLabel: duplicateQualityLabel(locale, version.Resolution, version.MediaSource, version.HDR),
				QualityKey:   &qualityKey,
				OriginLabel:  version.OriginLabel,
				OriginKey:    &originKey,
				Episodes:     version.Episodes,
				Bytes:        version.Bytes,
				Suggested:    version.Suggested,
			})
		}
		units := make([]duplicateUnitView, 0, len(season.Units))
		for _, unit := range season.Units {
			files := make([]duplicateFileView, 0, len(unit.Files))
			for _, file := range unit.Files {
				files = append(files, a.duplicateFileDTO(locale, file))
			}
			units = append(units, duplicateUnitView{
				SeasonNumber:  unit.SeasonNumber,
				EpisodeNumber: unit.EpisodeNumber,
				Bucket:        string(unit.Bucket),
				Files:         files,
			})
		}
		seasons = append(seasons, duplicateSeasonView{
			SeasonNumber: season.SeasonNumber,
			Bucket:       string(season.Bucket),
			Uniform:      season.Uniform,
			Versions:     versions,
			Units:        units,
		})
	}
	return duplicateItemView{
		Library: library.TrashedLibraryRef{ID: item.Library.ID, Name: item.Library.Name},
		MediaItem: library.TrashedItemRef{
			ID: item.Item.ID, Title: item.Item.Title, Year: year, Kind: item.Item.Kind,
			PosterURL: a.itemAssetURL(posterFile, item.Item.PosterPath),
		},
		Seasons: seasons,
	}
}

func (a *App) duplicateFileDTO(locale string, file *library.DupFile) duplicateFileView {
	qualityKey := file.QualityLabel
	originLabel, _ := file.Origin["label"].(string)
	originKey := originLabel
	keptAt := (*string)(nil)
	if file.Row.KeptAt != nil {
		keptAt = formatAPIRawPtr(*file.Row.KeptAt)
	}
	return duplicateFileView{
		ID:            file.Row.ID,
		FileName:      file.FileName(),
		FilePath:      file.Row.FilePath,
		QualityLabel:  duplicateQualityLabel(locale, file.Row.Resolution, file.Row.MediaSource, file.Row.HDR),
		QualityKey:    &qualityKey,
		OriginKey:     &originKey,
		SizeBytes:     file.Row.SizeBytes,
		BitRate:       file.Row.BitRate,
		Resolution:    nullIfEmpty(file.Row.Resolution),
		MediaSource:   nullIfEmpty(file.Row.MediaSource),
		HDR:           nullIfEmpty(file.Row.HDR),
		VideoCodec:    nullIfEmpty(file.Row.VideoCodec),
		AudioLabel:    library.AudioLabel(file.Row.AudioStreams),
		Origin:        library.LocalizeStoredFields(locale, file.Origin),
		VersionKey:    file.VersionKey,
		Suggested:     file.Suggested,
		SuggestReason: library.LocalizeOptionalText(locale, file.SuggestReason),
		KeptAt:        keptAt,
	}
}

// duplicateQualityLabel renders "resolution source" (plus an HDR suffix) in the
// reader's language, mirroring duplicate_quality_reference.
func duplicateQualityLabel(locale, resolution, mediaSource, hdr string) string {
	parts := make([]string, 0, 2)
	for _, part := range []string{resolution, mediaSource} {
		if strings.TrimSpace(part) != "" {
			parts = append(parts, part)
		}
	}
	base := strings.Join(parts, " ")
	if base == "" {
		base = i18n.T(locale, "library.recycle.unknownSpec", nil)
	}
	suffix := ""
	if strings.TrimSpace(hdr) != "" {
		suffix = " " + hdr
	}
	return i18n.T(locale, "library.recycle.qualityLabel", map[string]any{"base": base, "hdr": suffix})
}

func nullIfEmpty(value string) *string {
	if strings.TrimSpace(value) == "" {
		return nil
	}
	v := value
	return &v
}

// duplicateResolvePayload mirrors DuplicateResolvePayload: exactly one of
// keep_file_id / keep_version / keep_all.
type duplicateResolvePayload struct {
	MediaItemID   int64
	SeasonNumber  int
	EpisodeNumber *int
	KeepFileID    *int64
	KeepVersion   *string
	KeepAll       bool
}

// duplicateResolveAllPayload mirrors DuplicateResolveAllPayload.
type duplicateResolveAllPayload struct {
	Tier       string
	ReviewKind *string
	LibraryID  *int64
	KeepAll    bool
}

// duplicateResolveResult mirrors TrashedBatchResultView.
type duplicateResolveResult struct {
	Done      int                       `json:"done"`
	Failed    []duplicateResolveFailure `json:"failed"`
	Remaining int                       `json:"remaining"`
}

// duplicateResolveFailure mirrors TrashedBatchFailureView.
type duplicateResolveFailure struct {
	ID       int64  `json:"id"`
	FileName string `json:"file_name"`
	Error    string `json:"error"`
}

func (a *App) handleDuplicateResolve(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	payload, details := parseDuplicateResolvePayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	chosen := 0
	if payload.KeepFileID != nil {
		chosen++
	}
	if payload.KeepVersion != nil {
		chosen++
	}
	if payload.KeepAll {
		chosen++
	}
	if chosen != 1 {
		writeAppError(w, r, locale, apperr.BadRequest("errors.duplicates.keepChoiceRequired", nil))
		return
	}
	if payload.KeepVersion != nil && !strings.Contains(*payload.KeepVersion, "|") {
		writeAppError(w, r, locale, apperr.BadRequest("errors.duplicates.versionKeyRequired", nil))
		return
	}
	var keep any = "all"
	switch {
	case payload.KeepAll:
	case payload.KeepFileID != nil:
		keep = *payload.KeepFileID
	default:
		keep = *payload.KeepVersion
	}

	outcome, err := a.Library.ResolveDuplicateUnit(ctx, payload.MediaItemID, payload.SeasonNumber,
		payload.EpisodeNumber, keep, duplicateTrigger(r))
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	// A unit whose decision ran is no longer pending: drop its conclusion row so
	// the summary shrinks without a rescan. When nothing could be cleaned the
	// row must stay: the files are still there, so it is still undecided.
	if outcome.Done > 0 || len(outcome.Failed) == 0 {
		if err := a.Library.ForgetDuplicateUnits(ctx, payload.MediaItemID, &payload.SeasonNumber, payload.EpisodeNumber); err != nil {
			writeAppError(w, r, locale, err)
			return
		}
	}
	result := duplicateResolveResultDTO(locale, outcome)
	if payload.KeepAll {
		writeOK(w, result, i18n.T(locale, "library.duplicates.keepAllSaved", map[string]any{"count": outcome.Done}))
		return
	}
	a.refreshDuplicateLibraries(ctx, outcome)
	writeOK(w, result, i18n.T(locale, "library.recycle.summary", map[string]any{
		"operation": "trash", "done": outcome.Done, "failed": len(outcome.Failed), "remaining": 0,
	}))
}

func (a *App) handleDuplicateResolveAll(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return
	}
	payload, details := parseDuplicateResolveAllPayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	if payload.ReviewKind != nil && payload.Tier != "review" {
		writeAppError(w, r, locale, apperr.BadRequest("errors.duplicates.reviewKindScope", nil))
		return
	}
	outcome, err := a.Library.ResolveDuplicateGroup(ctx, payload.Tier, payload.ReviewKind, payload.LibraryID,
		payload.KeepAll, duplicateTrigger(r), library.DuplicateResolveBatchLimit)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	result := duplicateResolveResultDTO(locale, outcome)
	if payload.KeepAll {
		writeOK(w, result, i18n.T(locale, "library.duplicates.keepAllSaved", map[string]any{"count": outcome.Done}))
		return
	}
	a.refreshDuplicateLibraries(ctx, outcome)
	if outcome.OversizedUnits > 0 && outcome.Done == 0 {
		writeOK(w, result, i18n.T(locale, "library.duplicates.tooManyFiles", map[string]any{
			"count": outcome.OversizedUnits, "limit": library.DuplicateResolveBatchLimit,
		}))
		return
	}
	if outcome.Done == 0 && len(outcome.Failed) == 0 && outcome.Remaining == 0 {
		writeOK(w, result, i18n.T(locale, "library.duplicates.staleResult", nil))
		return
	}
	writeOK(w, result, i18n.T(locale, "library.recycle.summary", map[string]any{
		"operation": "trash", "done": outcome.Done, "failed": len(outcome.Failed), "remaining": outcome.Remaining,
	}))
}

// duplicateTrigger snapshots who asked for the cleanup.
func duplicateTrigger(r *http.Request) map[string]any {
	principal := principalFromContext(r.Context())
	if principal == nil {
		return map[string]any{"kind": "system", "id": nil, "label": ""}
	}
	return map[string]any{"kind": "member", "id": principal.MemberID, "label": principal.Name}
}

func (a *App) refreshDuplicateLibraries(ctx context.Context, outcome *library.DuplicateResolveOutcome) {
	if outcome == nil || outcome.Done == 0 {
		return
	}
	for id := range outcome.LibraryIDs {
		_ = a.Library.RefreshStats(ctx, id)
	}
}

// duplicateResolveResultDTO renders failures in the reader's language.
func duplicateResolveResultDTO(locale string, outcome *library.DuplicateResolveOutcome) duplicateResolveResult {
	failed := make([]duplicateResolveFailure, 0, len(outcome.Failed))
	for _, f := range outcome.Failed {
		failed = append(failed, duplicateResolveFailure{
			ID:       f.ID,
			FileName: f.FileName,
			Error:    i18n.T(locale, f.MessageKey, map[string]any{"detail": f.Detail}),
		})
	}
	return duplicateResolveResult{Done: outcome.Done, Failed: failed, Remaining: outcome.Remaining}
}

func parseDuplicateResolvePayload(obj map[string]any) (duplicateResolvePayload, []map[string]any) {
	var payload duplicateResolvePayload
	var details []map[string]any
	if _, present := obj["media_item_id"]; !present {
		details = append(details, detail("missing", []string{"body", "media_item_id"}, "Field required", nil))
	} else if n, ok := jsonArgInt64(obj, "media_item_id"); ok {
		payload.MediaItemID = n
	} else {
		details = append(details, detail("int_type", []string{"body", "media_item_id"}, "Input should be a valid integer", obj["media_item_id"]))
	}
	if raw, present := obj["season_number"]; present {
		if n, ok := jsonArgInt64(obj, "season_number"); ok {
			payload.SeasonNumber = int(n)
		} else {
			details = append(details, detail("int_type", []string{"body", "season_number"}, "Input should be a valid integer", raw))
		}
	}
	if raw, present := obj["episode_number"]; present && raw != nil {
		if n, ok := jsonArgInt64(obj, "episode_number"); ok {
			value := int(n)
			payload.EpisodeNumber = &value
		} else {
			details = append(details, detail("int_type", []string{"body", "episode_number"}, "Input should be a valid integer", raw))
		}
	}
	if raw, present := obj["keep_file_id"]; present && raw != nil {
		if n, ok := jsonArgInt64(obj, "keep_file_id"); ok {
			payload.KeepFileID = &n
		} else {
			details = append(details, detail("int_type", []string{"body", "keep_file_id"}, "Input should be a valid integer", raw))
		}
	}
	if raw, present := obj["keep_version"]; present && raw != nil {
		if s, ok := raw.(string); ok {
			payload.KeepVersion = &s
		} else {
			details = append(details, detail("string_type", []string{"body", "keep_version"}, "Input should be a valid string", raw))
		}
	}
	if raw, present := obj["keep_all"]; present {
		if b, ok := raw.(bool); ok {
			payload.KeepAll = b
		} else {
			details = append(details, detail("bool_type", []string{"body", "keep_all"}, "Input should be a valid boolean", raw))
		}
	}
	return payload, details
}

func parseDuplicateResolveAllPayload(obj map[string]any) (duplicateResolveAllPayload, []map[string]any) {
	var payload duplicateResolveAllPayload
	var details []map[string]any
	raw, present := obj["tier"]
	switch {
	case !present:
		details = append(details, detail("missing", []string{"body", "tier"}, "Field required", nil))
	default:
		s, ok := raw.(string)
		switch {
		case !ok:
			details = append(details, detail("string_type", []string{"body", "tier"}, "Input should be a valid string", raw))
		case s != "safe" && s != "suggested" && s != "review":
			details = append(details, detail("enum", []string{"body", "tier"}, "Input should be 'safe', 'suggested' or 'review'", raw))
		default:
			payload.Tier = s
		}
	}
	if raw, present := obj["review_kind"]; present && raw != nil {
		s, ok := raw.(string)
		switch {
		case !ok:
			details = append(details, detail("string_type", []string{"body", "review_kind"}, "Input should be a valid string", raw))
		case s != "resolution" && s != "hdr" && s != "unknown" && s != "same_tier":
			details = append(details, detail("enum", []string{"body", "review_kind"}, "Input should be 'resolution', 'hdr', 'unknown' or 'same_tier'", raw))
		default:
			payload.ReviewKind = &s
		}
	}
	if raw, present := obj["library_id"]; present && raw != nil {
		if n, ok := jsonArgInt64(obj, "library_id"); ok {
			payload.LibraryID = &n
		} else {
			details = append(details, detail("int_type", []string{"body", "library_id"}, "Input should be a valid integer", raw))
		}
	}
	if raw, present := obj["keep_all"]; present {
		if b, ok := raw.(bool); ok {
			payload.KeepAll = b
		} else {
			details = append(details, detail("bool_type", []string{"body", "keep_all"}, "Input should be a valid boolean", raw))
		}
	}
	return payload, details
}
