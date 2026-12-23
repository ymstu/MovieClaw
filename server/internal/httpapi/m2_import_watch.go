package httpapi

import (
	"context"
	"net/http"
	"path"
	"strings"

	"github.com/go-chi/chi/v5"

	"github.com/movieclaw/movieclaw/server/internal/apperr"
	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/library"
)

// registerImportWatchRoutes wires the import-watch rule CRUD and the ledger
// actions. The entries/* routes are registered before {rule_id} so the static
// segment keeps precedence, mirroring the Python router order.
func (a *App) registerImportWatchRoutes(r chi.Router) {
	r.Get("/api/v1/import-watch", a.handleImportWatchList)
	r.Post("/api/v1/import-watch", a.handleImportWatchCreate)
	r.Post("/api/v1/import-watch/entries/{entry_id}/claim", a.handleImportWatchEntryClaim)
	r.Post("/api/v1/import-watch/entries/{entry_id}/ignore", a.handleImportWatchEntryIgnore)
	r.Post("/api/v1/import-watch/entries/{entry_id}/restore", a.handleImportWatchEntryRestore)
	r.Get("/api/v1/import-watch/{rule_id}/entries", a.handleImportWatchEntries)
	r.Put("/api/v1/import-watch/{rule_id}", a.handleImportWatchUpdate)
	r.Delete("/api/v1/import-watch/{rule_id}", a.handleImportWatchDelete)
}

// importWatchView mirrors ImportWatchView.
type importWatchView struct {
	ID              int64          `json:"id"`
	SourcePath      string         `json:"source_path"`
	Strategy        string         `json:"strategy"`
	LibraryID       *int64         `json:"library_id"`
	LibraryName     *string        `json:"library_name"`
	TargetPath      *string        `json:"target_path"`
	Kind            *string        `json:"kind"`
	TargetLabel     string         `json:"target_label"`
	ProcessExisting bool           `json:"process_existing"`
	Stats           map[string]int `json:"stats"`
	ImportedFiles   int            `json:"imported_files"`
	ImportedWorks   int            `json:"imported_works"`
	CreatedAt       string         `json:"created_at"`
}

// ingestEntryView mirrors IngestEntryView.
type ingestEntryView struct {
	ID              int64    `json:"id"`
	Name            string   `json:"name"`
	EntryPath       string   `json:"entry_path"`
	Status          string   `json:"status"`
	Message         *string  `json:"message"`
	ImportedCount   int      `json:"imported_count"`
	AttemptedAt     string   `json:"attempted_at"`
	UnresolvedFiles []string `json:"unresolved_files"`
}

// ingestEntriesView mirrors IngestEntriesView.
type ingestEntriesView struct {
	Counts  map[string]int    `json:"counts"`
	Entries []ingestEntryView `json:"entries"`
}

// importWatchPayload mirrors ImportWatchPayload after validation.
type importWatchPayload struct {
	SourcePath      string
	Strategy        string
	LibraryID       *int64
	TargetPath      *string
	Kind            *string
	ProcessExisting bool
}

// claimPayload mirrors ClaimPayload (entry_file, not file).
type claimPayload struct {
	TMDBID    int64
	EntryFile *string
}

func (a *App) libraryNames(ctx context.Context) (map[int64]string, error) {
	rows, err := a.DB.SQL.QueryContext(ctx, "SELECT id, name FROM library")
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = name
	}
	return out, rows.Err()
}

// importWatchViews builds the DTOs for a batch of rules with their ledger stats.
func (a *App) importWatchViews(ctx context.Context, locale string, rules []*library.ImportWatchRule) ([]importWatchView, error) {
	names, err := a.libraryNames(ctx)
	if err != nil {
		return nil, err
	}
	stats, err := a.Library.EntryStats(ctx, rules)
	if err != nil {
		return nil, err
	}
	out := make([]importWatchView, 0, len(rules))
	for _, rule := range rules {
		var libraryName *string
		if rule.LibraryID != nil {
			if name, ok := names[*rule.LibraryID]; ok {
				libraryName = &name
			}
		}
		view := importWatchView{
			ID:              rule.ID,
			SourcePath:      rule.SourcePath,
			Strategy:        rule.Strategy,
			LibraryID:       rule.LibraryID,
			LibraryName:     libraryName,
			TargetPath:      rule.TargetPath,
			Kind:            rule.Kind,
			TargetLabel:     library.TargetLabel(locale, rule, derefString(libraryName)),
			ProcessExisting: rule.ProcessExisting,
			Stats:           map[string]int{},
			CreatedAt:       formatAPIRaw(rule.CreatedAt),
		}
		if s, ok := stats[rule.ID]; ok && s != nil {
			view.Stats = s.Counts
			view.ImportedFiles = s.ImportedFiles
			view.ImportedWorks = s.ImportedWorks
		}
		out = append(out, view)
	}
	return out, nil
}

func derefString(v *string) string {
	if v == nil {
		return ""
	}
	return *v
}

func (a *App) handleImportWatchList(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	rules, err := a.Library.ListRules(ctx)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views, err := a.importWatchViews(ctx, locale, rules)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, views, "success")
}

// parseImportWatchPayload mirrors the pydantic model: required source_path and
// strategy, optional library_id/target_path/kind, default process_existing.
func parseImportWatchPayload(obj map[string]any) (importWatchPayload, []map[string]any) {
	var in importWatchPayload
	var details []map[string]any
	in.ProcessExisting = true
	if raw, present := obj["source_path"]; !present {
		details = append(details, detail("missing", []string{"body", "source_path"}, "Field required", nil))
	} else if s, ok := raw.(string); ok {
		in.SourcePath = s
	} else {
		details = append(details, detail("string_type", []string{"body", "source_path"}, "Input should be a valid string", raw))
	}
	if raw, present := obj["strategy"]; !present {
		details = append(details, detail("missing", []string{"body", "strategy"}, "Field required", nil))
	} else if s, ok := raw.(string); ok {
		if s == "hardlink" || s == "copy" {
			in.Strategy = s
		} else {
			details = append(details, detail("enum", []string{"body", "strategy"}, "Input should be 'hardlink' or 'copy'", s))
		}
	} else {
		details = append(details, detail("string_type", []string{"body", "strategy"}, "Input should be a valid string", raw))
	}
	if raw, present := obj["library_id"]; present && raw != nil {
		if n, ok := jsonArgInt64(obj, "library_id"); ok {
			in.LibraryID = &n
		} else {
			details = append(details, detail("int_type", []string{"body", "library_id"}, "Input should be a valid integer", raw))
		}
	}
	if raw, present := obj["target_path"]; present && raw != nil {
		if s, ok := raw.(string); ok {
			in.TargetPath = &s
		} else {
			details = append(details, detail("string_type", []string{"body", "target_path"}, "Input should be a valid string", raw))
		}
	}
	if raw, present := obj["kind"]; present && raw != nil {
		if s, ok := raw.(string); ok {
			switch s {
			case "movie", "tv", "video":
				in.Kind = &s
			default:
				details = append(details, detail("enum", []string{"body", "kind"}, "Input should be 'movie', 'tv' or 'video'", s))
			}
		} else {
			details = append(details, detail("string_type", []string{"body", "kind"}, "Input should be a valid string", raw))
		}
	}
	if raw, present := obj["process_existing"]; present {
		if b, ok := raw.(bool); ok {
			in.ProcessExisting = b
		} else {
			details = append(details, detail("bool_type", []string{"body", "process_existing"}, "Input should be a valid boolean", raw))
		}
	}
	return in, details
}

func (in importWatchPayload) input() library.ImportWatchInput {
	return library.ImportWatchInput{
		SourcePath:      in.SourcePath,
		Strategy:        in.Strategy,
		LibraryID:       in.LibraryID,
		Kind:            in.Kind,
		TargetPath:      in.TargetPath,
		ProcessExisting: in.ProcessExisting,
	}
}

func (a *App) readImportWatchPayload(w http.ResponseWriter, r *http.Request, locale string) (importWatchPayload, bool) {
	body, err := readBody(r)
	if err != nil {
		writeAppError(w, r, locale, err)
		return importWatchPayload{}, false
	}
	obj, ok := parseJSONObject(body)
	if !ok {
		validationError(w, r, locale, []map[string]any{detail("json_invalid", []string{"body", "0"}, "JSON decode error", map[string]any{})})
		return importWatchPayload{}, false
	}
	in, details := parseImportWatchPayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return importWatchPayload{}, false
	}
	return in, true
}

func (a *App) handleImportWatchCreate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	in, ok := a.readImportWatchPayload(w, r, locale)
	if !ok {
		return
	}
	rule, err := a.Library.CreateRule(ctx, locale, in.input())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views, err := a.importWatchViews(ctx, locale, []*library.ImportWatchRule{rule})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, views[0], i18n.T(locale, "settings.importWatch.created", map[string]any{"path": rule.SourcePath}))
}

func (a *App) handleImportWatchUpdate(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "rule_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.importWatch.missing", map[string]any{"id": 0}))
		return
	}
	in, ok := a.readImportWatchPayload(w, r, locale)
	if !ok {
		return
	}
	rule, err := a.Library.UpdateRule(ctx, locale, id, in.input())
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	views, err := a.importWatchViews(ctx, locale, []*library.ImportWatchRule{rule})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, views[0], i18n.T(locale, "settings.importWatch.updated", nil))
}

func (a *App) handleImportWatchDelete(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "rule_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.importWatch.missing", map[string]any{"id": 0}))
		return
	}
	if err := a.Library.DeleteRule(ctx, id); err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	writeOK(w, map[string]any{}, i18n.T(locale, "settings.importWatch.deleted", nil))
}

// ingestEntryDTOs maps ledger rows to views with the reader's locale message.
func ingestEntryDTOs(locale string, rows []*library.IngestEntry) []ingestEntryView {
	out := make([]ingestEntryView, 0, len(rows))
	for _, row := range rows {
		out = append(out, ingestEntryView{
			ID:              row.ID,
			Name:            path.Base(row.EntryPath),
			EntryPath:       row.EntryPath,
			Status:          row.Status,
			Message:         library.RenderEntryMessage(locale, row.Message, row.MessageRef),
			ImportedCount:   row.ImportedCount,
			AttemptedAt:     formatAPIRaw(row.AttemptedAt),
			UnresolvedFiles: row.UnresolvedFiles,
		})
	}
	return out
}

func (a *App) handleImportWatchEntries(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "rule_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.importWatch.missing", map[string]any{"id": 0}))
		return
	}
	status := strings.TrimSpace(r.URL.Query().Get("status"))
	if status != "" {
		switch status {
		case "imported", "pending", "failed", "skipped", "ignored":
		default:
			validationError(w, r, locale, []map[string]any{detail("literal_error", []string{"query", "status"},
				"Input should be 'imported', 'pending', 'failed', 'skipped' or 'ignored'", status)})
			return
		}
	}
	rule, err := a.Library.GetRule(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	stats, err := a.Library.EntryStats(ctx, []*library.ImportWatchRule{rule})
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	rows, err := a.Library.ListEntries(ctx, rule, status)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	counts := map[string]int{}
	if ledger, ok := stats[rule.ID]; ok && ledger != nil {
		counts = ledger.Counts
	}
	writeOK(w, ingestEntriesView{Counts: counts, Entries: ingestEntryDTOs(locale, rows)}, "success")
}

// entryViewAfterAction re-reads the row and wraps it with the action message.
func (a *App) entryViewAfterAction(w http.ResponseWriter, r *http.Request, locale string, row *library.IngestEntry, message string) {
	writeOK(w, ingestEntryDTOs(locale, []*library.IngestEntry{row})[0], message)
}

func (a *App) handleImportWatchEntryIgnore(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "entry_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.ingest.entryMissing", map[string]any{"id": 0}))
		return
	}
	row, err := a.Library.IgnoreEntry(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	a.entryViewAfterAction(w, r, locale, row, i18n.T(locale, "settings.importWatch.ignored", nil))
}

func (a *App) handleImportWatchEntryRestore(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "entry_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.ingest.entryMissing", map[string]any{"id": 0}))
		return
	}
	row, err := a.Library.RestoreEntry(ctx, id)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	a.entryViewAfterAction(w, r, locale, row, i18n.T(locale, "settings.importWatch.restored", nil))
}

func (a *App) handleImportWatchEntryClaim(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	locale := localeFrom(r)
	id, ok := int64Param(chi.URLParam(r, "entry_id"))
	if !ok {
		writeAppError(w, r, locale, apperr.NotFound("errors.ingest.entryMissing", map[string]any{"id": 0}))
		return
	}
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
	payload, details := parseClaimPayload(obj)
	if len(details) > 0 {
		validationError(w, r, locale, details)
		return
	}
	row, err := a.Library.ClaimEntry(ctx, id, payload.TMDBID, payload.EntryFile)
	if err != nil {
		writeAppError(w, r, locale, err)
		return
	}
	view := ingestEntryDTOs(locale, []*library.IngestEntry{row})[0]
	// A claim only persists the identity and wakes the original job; progress
	// and failures stay in the job center (Python returns view.message too).
	message := ""
	if view.Message != nil && *view.Message != "" {
		message = *view.Message
	} else {
		message = i18n.T(locale, "settings.importWatch.itemClaimed", nil)
	}
	writeOK(w, view, message)
}

// parseClaimPayload mirrors ClaimPayload: tmdb_id required, entry_file optional.
func parseClaimPayload(obj map[string]any) (claimPayload, []map[string]any) {
	var out claimPayload
	var details []map[string]any
	raw, present := obj["tmdb_id"]
	if !present {
		details = append(details, detail("missing", []string{"body", "tmdb_id"}, "Field required", nil))
	} else if n, ok := jsonArgInt64(obj, "tmdb_id"); ok {
		out.TMDBID = n
	} else {
		details = append(details, detail("int_type", []string{"body", "tmdb_id"}, "Input should be a valid integer", raw))
	}
	if raw, present := obj["entry_file"]; present && raw != nil {
		if s, ok := raw.(string); ok {
			out.EntryFile = &s
		} else {
			details = append(details, detail("string_type", []string{"body", "entry_file"}, "Input should be a valid string", raw))
		}
	}
	return out, details
}
