package httpapi

import (
	"context"
	"crypto/md5"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/go-chi/chi/v5"
)

// --- persons ---

type jfPerson struct {
	ID           int64
	Name         string
	OriginalName string
	ProfilePath  string
}

var jfPersonKindToDepartment = map[string]string{"actor": "cast", "director": "director"}

func jfDepartments(raw string) map[string]bool {
	out := map[string]bool{}
	for _, kind := range jfParseComma(raw) {
		if dept, ok := jfPersonKindToDepartment[strings.ToLower(kind)]; ok {
			out[dept] = true
		}
	}
	return out
}

func jfEscapeLike(value string) string {
	value = strings.ReplaceAll(value, "\\", "\\\\")
	value = strings.ReplaceAll(value, "%", "\\%")
	return strings.ReplaceAll(value, "_", "\\_")
}

func jfPersonNameMatches(name, term string) bool {
	if name == "" || term == "" {
		return false
	}
	return strings.Contains(strings.ToUpper(name), strings.ToUpper(term))
}

func jfPersonDTO(serverID string, p jfPerson) map[string]any {
	tags := map[string]any{}
	if p.ProfilePath != "" {
		sum := md5.Sum([]byte(p.ProfilePath))
		tags["Primary"] = hex.EncodeToString(sum[:])
	}
	dto := map[string]any{
		"Name": p.Name, "ServerId": serverID, "Id": jfGUID(jfKindPerson, p.ID, 0, 0),
		"Type": "Person", "MediaType": "Unknown", "IsFolder": false,
		"ImageTags": tags, "BackdropImageTags": []any{},
	}
	if p.OriginalName != "" && p.OriginalName != p.Name {
		dto["OriginalTitle"] = p.OriginalName
	}
	return dto
}

type jfPersonQuery struct {
	nameContains       string
	nameStartsWith     string
	nameLessThan       string
	nameStartsOrHigher string
	appearsInItemID    int64
	hasAppearsIn       bool
	personTypes        map[string]bool
	excludeTypes       map[string]bool
	visibleItemIDs     []int64
	hasVisibleScope    bool
	startIndex         int
	limit              int
}

func (c *jfCatalog) queryPersons(pq jfPersonQuery) ([]jfPerson, int, error) {
	where := []string{"1=1"}
	args := []any{}
	if pq.hasVisibleScope || pq.hasAppearsIn || len(pq.personTypes) > 0 || len(pq.excludeTypes) > 0 {
		conds := []string{}
		if pq.hasVisibleScope {
			if len(pq.visibleItemIDs) == 0 {
				return nil, 0, nil
			}
			ph, a := jfInClause(pq.visibleItemIDs)
			conds = append(conds, "mip.media_item_id IN ("+ph+")")
			args = append(args, a...)
		}
		if pq.hasAppearsIn {
			conds = append(conds, "mip.media_item_id = ?")
			args = append(args, pq.appearsInItemID)
		}
		if len(pq.personTypes) > 0 {
			depts := make([]string, 0, len(pq.personTypes))
			for d := range pq.personTypes {
				depts = append(depts, d)
			}
			sort.Strings(depts)
			ph, a := jfInClauseStr(depts)
			conds = append(conds, "mip.department IN ("+ph+")")
			args = append(args, a...)
		}
		if len(pq.excludeTypes) > 0 {
			depts := make([]string, 0, len(pq.excludeTypes))
			for d := range pq.excludeTypes {
				depts = append(depts, d)
			}
			sort.Strings(depts)
			ph, a := jfInClauseStr(depts)
			conds = append(conds, "mip.department NOT IN ("+ph+")")
			args = append(args, a...)
		}
		where = append(where, "EXISTS (SELECT 1 FROM media_item_person mip WHERE mip.person_id = person.id AND "+strings.Join(conds, " AND ")+")")
	}
	if pq.nameStartsWith != "" {
		where = append(where, "name LIKE ? ESCAPE '\\'")
		args = append(args, jfEscapeLike(strings.ToLower(pq.nameStartsWith))+"%")
	}
	if pq.nameLessThan != "" {
		where = append(where, "name < ?")
		args = append(args, strings.ToLower(pq.nameLessThan))
	}
	if pq.nameStartsOrHigher != "" {
		where = append(where, "name >= ?")
		args = append(args, strings.ToLower(pq.nameStartsOrHigher))
	}
	rows, err := c.a.DB.SQL.QueryContext(c.ctx, `SELECT id, name, COALESCE(original_name, ''), COALESCE(profile_path, '') FROM person WHERE `+strings.Join(where, " AND ")+` ORDER BY name ASC`, args...)
	if err != nil {
		return nil, 0, err
	}
	defer func() { _ = rows.Close() }()
	var all []jfPerson
	for rows.Next() {
		var p jfPerson
		if err := rows.Scan(&p.ID, &p.Name, &p.OriginalName, &p.ProfilePath); err != nil {
			return nil, 0, err
		}
		if pq.nameContains != "" && !jfPersonNameMatches(p.Name, pq.nameContains) {
			continue
		}
		all = append(all, p)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	total := len(all)
	start := pq.startIndex
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	page := all[start:]
	if pq.limit > 0 && pq.limit < len(page) {
		page = page[:pq.limit]
	}
	return page, total, nil
}

func jfInClauseStr(vals []string) (string, []any) {
	if len(vals) == 0 {
		return "NULL", nil
	}
	ph := make([]string, len(vals))
	args := make([]any, len(vals))
	for i, v := range vals {
		ph[i] = "?"
		args[i] = v
	}
	return strings.Join(ph, ","), args
}

func (c *jfCatalog) libraryItemIDsForPerson(parentRaw string) ([]int64, bool, error) {
	if parentRaw == "" || jfIsEmptyGUID(parentRaw) {
		return nil, false, nil
	}
	kind, id, _, _, ok := jfParseGUID(parentRaw)
	if !ok || kind != jfKindLibrary {
		return []int64{}, true, nil
	}
	var exists int
	err := c.a.DB.SQL.QueryRowContext(c.ctx, "SELECT 1 FROM library WHERE id = ?", id).Scan(&exists)
	if errors.Is(err, sql.ErrNoRows) {
		return []int64{}, true, nil
	}
	if err != nil {
		return nil, true, err
	}
	ids, err := c.itemIDs(&id)
	if err != nil {
		return nil, true, err
	}
	// intersect visible ids
	allowed := map[int64]bool{}
	for _, v := range c.visibleIDs() {
		allowed[v] = true
	}
	var out []int64
	for _, i := range ids {
		if allowed[i] {
			out = append(out, i)
		}
	}
	return out, true, nil
}

func (a *App) jfPersons(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cat, err := a.newJfCatalog(ctx, a.jfCurrentOwner(r))
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	q := r.URL.Query()
	startIndex := jfParseIntDefault(q.Get("startIndex"), 0)
	limit := jfParseIntDefault(q.Get("limit"), 0)
	filters := jfStringSet(jfParseComma(q.Get("filters")))
	isFav := jfQueryBoolPtr(q, "isFavorite")
	if (isFav != nil && *isFav) || filters["IsFavorite"] {
		writeJSON(w, http.StatusOK, a.jfQueryResult([]any{}, 0, startIndex))
		return
	}
	parentIDs, hasParent, err := cat.libraryItemIDsForPerson(q.Get("parentId"))
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	pq := jfPersonQuery{
		nameContains:       q.Get("searchTerm"),
		nameStartsWith:     q.Get("nameStartsWith"),
		nameLessThan:       q.Get("nameLessThan"),
		nameStartsOrHigher: q.Get("nameStartsWithOrGreater"),
		personTypes:        jfDepartments(q.Get("personTypes")),
		excludeTypes:       jfDepartments(q.Get("excludePersonTypes")),
		startIndex:         startIndex,
		limit:              limit,
	}
	visibleIDs := cat.visibleIDs()
	// Visibility is always scoped to visible libraries.
	pq.visibleItemIDs = visibleIDs
	pq.hasVisibleScope = true
	if hasParent {
		allowed := map[int64]bool{}
		for _, i := range parentIDs {
			allowed[i] = true
		}
		var filtered []int64
		for _, i := range visibleIDs {
			if allowed[i] {
				filtered = append(filtered, i)
			}
		}
		pq.visibleItemIDs = filtered
	}
	if raw := q.Get("appearsInItemId"); raw != "" {
		if k, id, _, _, ok := jfParseGUID(raw); ok && k == jfKindItem {
			pq.appearsInItemID = id
			pq.hasAppearsIn = true
		}
	}
	page, total, err := cat.queryPersons(pq)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	items := make([]any, 0, len(page))
	for _, p := range page {
		items = append(items, jfPersonDTO(cat.serverID, p))
	}
	writeJSON(w, http.StatusOK, a.jfQueryResult(items, total, startIndex))
}

func (a *App) jfPersonByName(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cat, err := a.newJfCatalog(ctx, a.jfCurrentOwner(r))
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	name := chi.URLParam(r, "name")
	pq := jfPersonQuery{nameContains: name, visibleItemIDs: cat.visibleIDs(), hasVisibleScope: true}
	page, _, err := cat.queryPersons(pq)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	for _, p := range page {
		if strings.EqualFold(p.Name, name) {
			writeJSON(w, http.StatusOK, jfPersonDTO(cat.serverID, p))
			return
		}
	}
	jfEmpty(w, 404)
}

func (c *jfCatalog) personEntriesForSearch(term *jfSearchTerm, libraryID *int64) ([]jfEntry, error) {
	ids := c.visibleIDs()
	if libraryID != nil {
		all, err := c.itemIDs(libraryID)
		if err != nil {
			return nil, err
		}
		allowed := map[int64]bool{}
		for _, i := range all {
			allowed[i] = true
		}
		var filtered []int64
		for _, i := range ids {
			if allowed[i] {
				filtered = append(filtered, i)
			}
		}
		ids = filtered
	}
	page, _, err := c.queryPersons(jfPersonQuery{visibleItemIDs: ids, hasVisibleScope: true})
	if err != nil {
		return nil, err
	}
	out := make([]jfEntry, 0, len(page))
	for _, p := range page {
		pp := p
		if term != nil && !term.matches(pp.Name, pp.OriginalName) {
			continue
		}
		out = append(out, jfEntry{kind: "Person", person: &pp})
	}
	return out, nil
}

func (a *App) jfSearchHints(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cat, err := a.newJfCatalog(ctx, a.jfCurrentOwner(r))
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	q := r.URL.Query()
	rawTerm := q.Get("searchTerm")
	if strings.TrimSpace(rawTerm) == "" {
		jfTextError(w, http.StatusBadRequest, "Error processing request.")
		return
	}
	term := jfParseTerm(rawTerm)
	includeTypes := jfStringSet(jfParseComma(q.Get("includeItemTypes")))
	excludeTypes := jfStringSet(jfParseComma(q.Get("excludeItemTypes")))
	includeMedia := true
	if v := jfQueryBoolPtr(q, "includeMedia"); v != nil {
		includeMedia = *v
	}
	includePeople := true
	if v := jfQueryBoolPtr(q, "includePeople"); v != nil {
		includePeople = *v
	}
	startIndex := jfParseIntDefault(q.Get("startIndex"), 0)
	limit := jfParseIntDefault(q.Get("limit"), 0)
	mediaKinds := map[string]bool{"Movie": true, "Video": true, "Series": true, "Season": true, "Episode": true}
	var mediaTypes map[string]bool
	if includeMedia {
		if len(includeTypes) > 0 {
			mediaTypes = map[string]bool{}
			for k := range includeTypes {
				if mediaKinds[k] {
					mediaTypes[k] = true
				}
			}
		} else {
			mediaTypes = map[string]bool{}
			for k := range mediaKinds {
				mediaTypes[k] = true
			}
		}
		for k := range excludeTypes {
			delete(mediaTypes, k)
		}
	} else {
		mediaTypes = map[string]bool{}
	}
	if v := jfQueryBoolPtr(q, "isMovie"); v != nil && *v {
		for k := range mediaTypes {
			if k != "Movie" {
				delete(mediaTypes, k)
			}
		}
	}
	if v := jfQueryBoolPtr(q, "isSeries"); v != nil && *v {
		for k := range mediaTypes {
			if k != "Series" && k != "Season" && k != "Episode" {
				delete(mediaTypes, k)
			}
		}
	}
	wantPerson := includePeople && !excludeTypes["Person"] && (len(includeTypes) == 0 || includeTypes["Person"])

	var libraryID *int64
	if raw := q.Get("parentId"); raw != "" && !jfIsEmptyGUID(raw) {
		k, id, _, _, ok := jfParseGUID(raw)
		if !ok || k != jfKindLibrary {
			writeJSON(w, http.StatusOK, map[string]any{"SearchHints": []any{}, "TotalRecordCount": 0})
			return
		}
		var one int
		if err := a.DB.SQL.QueryRowContext(ctx, "SELECT 1 FROM library WHERE id = ?", id).Scan(&one); err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				writeJSON(w, http.StatusOK, map[string]any{"SearchHints": []any{}, "TotalRecordCount": 0})
				return
			}
			jfEmpty(w, 500)
			return
		}
		libraryID = &id
	}

	var entries []jfEntry
	if len(mediaTypes) > 0 {
		ids, err := cat.itemIDs(libraryID)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		allowed := map[int64]bool{}
		for _, id := range cat.visibleIDs() {
			allowed[id] = true
		}
		var filtered []int64
		for _, id := range ids {
			if allowed[id] {
				filtered = append(filtered, id)
			}
		}
		bundles, err := cat.loadBundles(filtered)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		for _, e := range jfBuildEntries(bundles, mediaTypes, nil, nil) {
			if jfEntrySearchMatch(e, term) {
				entries = append(entries, e)
			}
		}
	}
	if wantPerson {
		people, err := cat.personEntriesForSearch(term, libraryID)
		if err != nil {
			jfEmpty(w, 500)
			return
		}
		entries = append(entries, people...)
	}
	total := len(entries)
	start := startIndex
	if start < 0 {
		start = 0
	}
	if start > total {
		start = total
	}
	page := entries[start:]
	if limit > 0 && limit < len(page) {
		page = page[:limit]
	}
	hints := make([]any, 0, len(page))
	for _, e := range page {
		hints = append(hints, jfSearchHint(cat.serverID, e))
	}
	writeJSON(w, http.StatusOK, map[string]any{"SearchHints": hints, "TotalRecordCount": total})
}

func jfSearchHint(serverID string, e jfEntry) map[string]any {
	if e.kind == "Person" && e.person != nil {
		dto := jfPersonDTO(serverID, *e.person)
		hint := map[string]any{
			"ItemId": dto["Id"], "Id": dto["Id"], "Name": dto["Name"], "MatchedTerm": dto["Name"],
			"Type": "Person", "MediaType": "Unknown", "Artists": []any{},
		}
		if tags, ok := dto["ImageTags"].(map[string]any); ok {
			if primary, ok := tags["Primary"].(string); ok && primary != "" {
				hint["PrimaryImageTag"] = primary
			}
		}
		return hint
	}
	b := e.b
	var guid, name string
	switch e.kind {
	case "Episode":
		guid = jfGUID(jfKindEpisode, b.li.view.MediaItemID, e.season, e.episode)
		row := b.episodes[[2]int{e.season, e.episode}]
		name = row.Name
		if name == "" {
			name = fmt.Sprintf("第 %d 集", e.episode)
		}
	case "Season":
		guid = jfGUID(jfKindSeason, b.li.view.MediaItemID, e.season, 0)
		row := b.seasons[e.season]
		name = row.Name
		if name == "" {
			name = fmt.Sprintf("第 %d 季", e.season)
		}
	default:
		guid = jfGUID(jfKindItem, b.li.view.MediaItemID, 0, 0)
		name = b.li.view.Title
	}
	mediaType := "Video"
	if e.kind == "Series" || e.kind == "Season" {
		mediaType = "Unknown"
	}
	hint := map[string]any{
		"ItemId": guid, "Id": guid, "Name": name, "MatchedTerm": name,
		"Type": e.kind, "MediaType": mediaType, "Artists": []any{},
	}
	if e.kind == "Series" || e.kind == "Season" {
		hint["IsFolder"] = true
	}
	if e.kind == "Episode" {
		hint["IndexNumber"] = e.episode
		hint["ParentIndexNumber"] = e.season
		hint["Series"] = b.li.view.Title
	}
	if b.li.view.Year != nil && *b.li.view.Year != 0 {
		hint["ProductionYear"] = *b.li.view.Year
	}
	if rt := jfUnitRuntimeMS(b, e.season, e.episode); rt > 0 {
		hint["RunTimeTicks"] = rt * jfTicksPerMS
	}
	if e.kind == "Series" && b.li.status != nil {
		status := strings.ToLower(strings.TrimSpace(*b.li.status))
		if status == "ended" || status == "canceled" {
			hint["Status"] = "Ended"
		} else if status != "" {
			hint["Status"] = "Continuing"
		} else {
			hint["Status"] = "Ended"
		}
		// Python returns item.status preserved (seed has "Ended")
		if st := strings.TrimSpace(*b.li.status); st != "" {
			hint["Status"] = strings.ToUpper(st[:1]) + strings.ToLower(st[1:])
		}
	}
	return hint
}

// --- similar ---

func (a *App) jfSimilar(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0})
}

// --- media segments ---

func (a *App) jfMediaSegments(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	empty := map[string]any{"Items": []any{}, "TotalRecordCount": 0, "StartIndex": 0}
	kind, itemID, season, episode, ok := jfParseGUID(chi.URLParam(r, "item_id"))
	if !ok || kind != jfKindEpisode {
		writeJSON(w, http.StatusOK, empty)
		return
	}
	wanted := map[string]bool{}
	for _, raw := range r.URL.Query()["includeSegmentTypes"] {
		for _, part := range strings.Split(raw, ",") {
			part = strings.ToLower(strings.TrimSpace(part))
			if part != "" {
				wanted[part] = true
			}
		}
	}
	cat, err := a.newJfCatalog(ctx, a.jfCurrentOwner(r))
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	files, err := cat.filesForRef(itemID, kind, season, episode)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	var parsed []m4PlaybackSegment
	for i := range files {
		f := &files[i]
		segments, err := a.m4SegmentsForFile(ctx, f.ID)
		if err == nil && len(segments) > 0 {
			parsed = segments
			break
		}
	}
	segTypeMap := map[string]string{
		"intro": "Intro", "outro": "Outro", "other": "Commercial", "ad": "Commercial", "preview": "Preview",
	}
	itemGUID := jfGUID(jfKindEpisode, itemID, season, episode)
	items := make([]any, 0)
	for idx, seg := range parsed {
		t, ok := segTypeMap[seg.Type]
		if !ok {
			continue
		}
		if len(wanted) > 0 && !wanted[strings.ToLower(t)] {
			continue
		}
		items = append(items, map[string]any{
			"Id":         fmt.Sprintf("%s%04x", itemGUID[:28], idx),
			"ItemId":     itemGUID,
			"Type":       t,
			"StartTicks": int64(seg.StartMs) * jfTicksPerMS,
			"EndTicks":   int64(seg.EndMs) * jfTicksPerMS,
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"Items": items, "TotalRecordCount": len(items), "StartIndex": 0})
}

// --- collections / virtual libraries ---

type jfCollection struct {
	ID          int64
	Name        string
	LibraryID   *int64
	RulesRaw    string
	Sort        string
	Visibility  string
	MemberID    int64
	Builtin     *string
	Position    int
	CoverItemID *int64
	Hidden      bool
	CreatedAt   string
}

func jfBuiltinFavoritesID(libraryID int64) int64 { return -libraryID }

func (c *jfCatalog) loadCollection(id int64) (*jfCollection, error) {
	if id < 0 {
		libraryID := -id
		var one int
		err := c.a.DB.SQL.QueryRowContext(c.ctx, "SELECT 1 FROM library WHERE id = ?", libraryID).Scan(&one)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		builtin := fmt.Sprintf("favorites:%d", libraryID)
		return &jfCollection{
			ID: id, Name: "我的收藏", LibraryID: &libraryID, RulesRaw: "[]",
			Sort: "title", Visibility: "household", Builtin: &builtin, Position: -1,
		}, nil
	}
	var col jfCollection
	var libID, cover sql.NullInt64
	var builtin sql.NullString
	var hidden int64
	var rules, created sql.NullString
	err := c.a.DB.SQL.QueryRowContext(c.ctx, `SELECT id, name, library_id, COALESCE(rules, '[]'), sort, COALESCE(visibility, 'household'),
member_id, builtin, position, cover_item_id, hidden, created_at FROM collection WHERE id = ?`, id).Scan(
		&col.ID, &col.Name, &libID, &rules, &col.Sort, &col.Visibility,
		&col.MemberID, &builtin, &col.Position, &cover, &hidden, &created)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	col.LibraryID = nullInt64Ptr(libID)
	col.RulesRaw = rules.String
	col.Builtin = nullStr(builtin)
	col.CoverItemID = nullInt64Ptr(cover)
	col.Hidden = hidden != 0
	col.CreatedAt = created.String
	return &col, nil
}

func (c *jfCatalog) collectionVisible(col *jfCollection) bool {
	if col == nil || col.Hidden {
		return false
	}
	if col.Visibility == "private" && col.MemberID != c.ownerID {
		return false
	}
	if col.LibraryID != nil && !c.visible[*col.LibraryID] {
		return false
	}
	return true
}

func (c *jfCatalog) libraryHasFavorites(libraryID int64) (bool, error) {
	var one int
	err := c.a.DB.SQL.QueryRowContext(c.ctx, `
SELECT 1 FROM playback_state ps
JOIN media_item mi ON mi.id = ps.media_item_id
JOIN library_file lf ON lf.media_item_id = ps.media_item_id
WHERE ps.member_id = ? AND ps.is_favorite = 1 AND lf.library_id = ?
  AND lf.state != 'trashed' AND lf.ignored_at IS NULL AND lf.unidentified_code IS NULL
  AND ((mi.kind = 'tv' AND ps.season_number = -1 AND ps.episode_number = -1)
    OR (mi.kind != 'tv' AND ps.season_number = 0 AND ps.episode_number = 0))
LIMIT 1`, c.ownerID, libraryID).Scan(&one)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

func (c *jfCatalog) visibleCollections(libraryID *int64) ([]*jfCollection, error) {
	var out []*jfCollection
	libIDs := make([]int64, 0, len(c.visible))
	for id := range c.visible {
		if libraryID != nil && id != *libraryID {
			continue
		}
		libIDs = append(libIDs, id)
	}
	sort.Slice(libIDs, func(i, j int) bool { return libIDs[i] < libIDs[j] })
	for _, id := range libIDs {
		if lib := c.lib(id); lib != nil && lib.Kind == "photo" {
			continue
		}
		has, err := c.libraryHasFavorites(id)
		if err != nil {
			return nil, err
		}
		if has {
			col, err := c.loadCollection(jfBuiltinFavoritesID(id))
			if err != nil {
				return nil, err
			}
			if c.collectionVisible(col) {
				out = append(out, col)
			}
		}
	}
	query := "SELECT id FROM collection WHERE hidden = 0"
	args := []any{}
	if libraryID != nil {
		query += " AND library_id = ?"
		args = append(args, *libraryID)
	}
	query += " ORDER BY position, id"
	rows, err := c.a.DB.SQL.QueryContext(c.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		col, err := c.loadCollection(id)
		if err != nil {
			return nil, err
		}
		if c.collectionVisible(col) {
			out = append(out, col)
		}
	}
	return out, rows.Err()
}

func jfPinnedFromPrefs(raw string) []int64 {
	var prefs map[string]any
	if json.Unmarshal([]byte(strings.TrimSpace(raw)), &prefs) != nil {
		return nil
	}
	home, _ := prefs["home"].(map[string]any)
	if home == nil {
		return nil
	}
	rows, _ := home["rows"].([]any)
	var out []int64
	seen := map[int64]bool{}
	for _, rawRow := range rows {
		row, _ := rawRow.(map[string]any)
		if row == nil {
			continue
		}
		if hidden, _ := row["hidden"].(bool); hidden {
			continue
		}
		v, ok := row["collection_id"]
		if !ok || v == nil {
			continue
		}
		var id int64
		switch x := v.(type) {
		case float64:
			id = int64(x)
		case json.Number:
			id, _ = x.Int64()
		default:
			continue
		}
		if id > 0 && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

func (a *App) jfPinnedCollectionIDs(ctx context.Context, ownerID int64) []int64 {
	var raw string
	if ownerID > 0 {
		var v sql.NullString
		if err := a.DB.SQL.QueryRowContext(ctx, "SELECT ui_prefs FROM member WHERE id = ?", ownerID).Scan(&v); err != nil || !v.Valid {
			return nil
		}
		raw = v.String
	} else {
		v, ok, err := a.Store.GetRaw(ctx, "ui.preferences")
		if err != nil || !ok {
			return nil
		}
		raw = v
	}
	return jfPinnedFromPrefs(raw)
}

type jfVirtualLibrary struct {
	col            *jfCollection
	ChildCount     int
	CoverItemID    *int64
	CollectionType string
}

func (c *jfCatalog) virtualLibraries() ([]jfVirtualLibrary, error) {
	pinned := c.a.jfPinnedCollectionIDs(c.ctx, c.ownerID)
	if len(pinned) == 0 {
		return nil, nil
	}
	var out []jfVirtualLibrary
	for _, id := range pinned {
		col, err := c.loadCollection(id)
		if err != nil {
			return nil, err
		}
		if !c.collectionVisible(col) {
			continue
		}
		ids, err := c.resolveMembers(col)
		if err != nil {
			return nil, err
		}
		if len(ids) == 0 {
			continue
		}
		lib := (*jfLibrary)(nil)
		if col.LibraryID != nil {
			lib = c.lib(*col.LibraryID)
		}
		if lib != nil && lib.Kind == "photo" {
			continue
		}
		cover := col.CoverItemID
		if cover == nil && len(ids) > 0 {
			v := ids[0]
			cover = &v
		}
		ctype := ""
		if lib != nil {
			ctype = jfCollectionType(lib.Kind)
		}
		out = append(out, jfVirtualLibrary{col: col, ChildCount: len(ids), CoverItemID: cover, CollectionType: ctype})
	}
	return out, nil
}

func (c *jfCatalog) effectiveRules(col *jfCollection) []map[string]any {
	var rules []map[string]any
	if strings.TrimSpace(col.RulesRaw) != "" && col.RulesRaw != "null" {
		_ = json.Unmarshal([]byte(col.RulesRaw), &rules)
	}
	if len(rules) > 0 {
		return rules
	}
	if col.Builtin != nil {
		key := strings.SplitN(*col.Builtin, ":", 2)[0]
		if key == "favorites" {
			return []map[string]any{{"field": "watch", "op": "any_of", "values": []any{"favorite"}}}
		}
	}
	return nil
}

func (c *jfCatalog) resolveMembers(col *jfCollection) ([]int64, error) {
	rules := c.effectiveRules(col)
	var candidates []int64
	if len(rules) > 0 {
		if col.LibraryID == nil {
			return nil, nil
		}
		if !c.visible[*col.LibraryID] {
			return nil, nil
		}
		var err error
		candidates, err = c.itemIDs(col.LibraryID)
		if err != nil {
			return nil, err
		}
		// Evaluate rules per item.
		constrained := []int64{}
		for _, id := range candidates {
			ok, err := c.itemMatchesRules(id, rules, col.LibraryID)
			if err != nil {
				return nil, err
			}
			if ok {
				constrained = append(constrained, id)
			}
		}
		return constrained, nil
	}
	// list-driven
	rows, err := c.a.DB.SQL.QueryContext(c.ctx, `SELECT media_item_id FROM collection_item WHERE collection_id = ? ORDER BY position, id`, col.ID)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		candidates = append(candidates, id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return nil, err
	}
	_ = rows.Close()
	if len(candidates) == 0 {
		return nil, nil
	}
	ph, args := jfInClause(candidates)
	vis := c.visibleIDs()
	if len(vis) == 0 {
		return nil, nil
	}
	vph, vargs := jfInClause(vis)
	query := `SELECT DISTINCT media_item_id FROM library_file
WHERE media_item_id IN (` + ph + `) AND state = 'in_place' AND ignored_at IS NULL AND library_id IN (` + vph + `)`
	args = append(args, vargs...)
	if col.LibraryID != nil {
		query += " AND library_id = ?"
		args = append(args, *col.LibraryID)
	}
	arows, err := c.a.DB.SQL.QueryContext(c.ctx, query, args...)
	if err != nil {
		return nil, err
	}
	alive := map[int64]bool{}
	for arows.Next() {
		var id int64
		if err := arows.Scan(&id); err == nil {
			alive[id] = true
		}
	}
	_ = arows.Close()
	ordered := make([]int64, 0, len(candidates))
	for _, id := range candidates {
		if alive[id] {
			ordered = append(ordered, id)
		}
	}
	return ordered, nil
}

func jfRuleInts(values []any) []int64 {
	var out []int64
	for _, v := range values {
		switch x := v.(type) {
		case float64:
			out = append(out, int64(x))
		case json.Number:
			if n, err := x.Int64(); err == nil {
				out = append(out, n)
			}
		case string:
			if n, err := strconv.ParseInt(x, 10, 64); err == nil {
				out = append(out, n)
			}
		}
	}
	return out
}

func jfRuleStrings(values []any) []string {
	var out []string
	for _, v := range values {
		switch x := v.(type) {
		case string:
			out = append(out, x)
		case float64:
			out = append(out, strconv.FormatFloat(x, 'f', -1, 64))
		case json.Number:
			out = append(out, x.String())
		}
	}
	return out
}

func (c *jfCatalog) itemMatchesRules(itemID int64, rules []map[string]any, libraryID *int64) (bool, error) {
	// genres: empty values means no constraint (Jellyfin "all items" rule)
	var genresRaw string
	err := c.a.DB.SQL.QueryRowContext(c.ctx, `SELECT COALESCE(CAST(genres AS TEXT), '[]') FROM media_metadata WHERE media_item_id = ?`, itemID).Scan(&genresRaw)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, err
	}
	genreIDs := jfMetaGenreIDs(genresRaw)
	genreNames := jfMetaGenres(genresRaw)
	for _, rule := range rules {
		field, _ := rule["field"].(string)
		values, _ := rule["values"].([]any)
		switch field {
		case "genres":
			want := jfRuleInts(values)
			if len(values) == 0 {
				continue
			}
			if len(want) == 0 {
				// maybe names
				wantNames := jfRuleStrings(values)
				match := false
				for _, g := range genreNames {
					for _, w := range wantNames {
						if g == w {
							match = true
						}
					}
				}
				if !match {
					return false, nil
				}
				continue
			}
			match := false
			for _, g := range genreIDs {
				for _, w := range want {
					if g == w {
						match = true
					}
				}
			}
			if !match {
				return false, nil
			}
		case "watch":
			if len(values) == 0 {
				continue
			}
			val := fmt.Sprint(values[0])
			switch val {
			case "favorite":
				var kind string
				_ = c.a.DB.SQL.QueryRowContext(c.ctx, "SELECT kind FROM media_item WHERE id = ?", itemID).Scan(&kind)
				s, e := 0, 0
				if kind == "tv" {
					s, e = -1, -1
				}
				var one int
				err := c.a.DB.SQL.QueryRowContext(c.ctx, `SELECT 1 FROM playback_state WHERE member_id = ? AND media_item_id = ? AND season_number = ? AND episode_number = ? AND is_favorite = 1`, c.ownerID, itemID, s, e).Scan(&one)
				if errors.Is(err, sql.ErrNoRows) {
					return false, nil
				}
				if err != nil {
					return false, err
				}
			case "played", "unplayed":
				match := false
				rows, err := c.a.DB.SQL.QueryContext(c.ctx, `SELECT played FROM playback_state WHERE member_id = ? AND media_item_id = ?`, c.ownerID, itemID)
				if err == nil {
					any := false
					all := true
					for rows.Next() {
						var p int64
						_ = rows.Scan(&p)
						any = true
						if p == 0 {
							all = false
						}
					}
					_ = rows.Close()
					if val == "played" {
						match = any && all
					} else {
						match = !any || !all
					}
				}
				if !match {
					return false, nil
				}
			}
		}
	}
	return true, nil
}

func jfMetaGenreIDs(genresRaw string) []int64 {
	var arr []any
	if json.Unmarshal([]byte(genresRaw), &arr) != nil {
		return nil
	}
	var out []int64
	for _, v := range arr {
		switch x := v.(type) {
		case float64:
			out = append(out, int64(x))
		case json.Number:
			if n, err := x.Int64(); err == nil {
				out = append(out, n)
			}
		case map[string]any:
			if id, ok := x["id"]; ok {
				switch n := id.(type) {
				case float64:
					out = append(out, int64(n))
				case json.Number:
					if v, err := n.Int64(); err == nil {
						out = append(out, v)
					}
				}
			}
		}
	}
	return out
}

// --- views / grouping / virtual folders ---

func (c *jfCatalog) coverPosterTag(coverID *int64) string {
	if coverID == nil {
		return ""
	}
	li, err := c.loadItem(*coverID)
	if err != nil || li == nil {
		return ""
	}
	return jfPosterTag(li)
}

func jfVirtualLibraryViewDTO(serverID string, v jfVirtualLibrary, coverTag string) map[string]any {
	guid := jfGUID(jfKindCollectionView, v.col.ID, 0, 0)
	tags := map[string]any{}
	if coverTag != "" {
		tags["Primary"] = coverTag
	}
	dto := map[string]any{
		"Name": v.col.Name, "ServerId": serverID, "Id": guid, "Type": "CollectionFolder",
		"MediaType": "Unknown", "IsFolder": true, "ImageTags": tags, "BackdropImageTags": []any{},
		"ParentId": jfRootGUID(), "ChildCount": v.ChildCount, "RecursiveItemCount": v.ChildCount,
		"UserData": map[string]any{
			"PlaybackPositionTicks": 0, "PlayCount": 0, "IsFavorite": false, "Played": false,
			"Key": guid, "ItemId": guid,
		},
	}
	if v.CollectionType != "" {
		dto["CollectionType"] = v.CollectionType
	}
	return dto
}

func jfBoxsetDTO(serverID string, col *jfCollection, childCount int, coverTag string) map[string]any {
	guid := jfGUID(jfKindCollection, col.ID, 0, 0)
	tags := map[string]any{}
	if coverTag != "" {
		tags["Primary"] = coverTag
	}
	ud := map[string]any{
		"PlaybackPositionTicks": 0, "PlayCount": 0, "IsFavorite": false, "Played": false,
		"Key": guid, "ItemId": guid,
	}
	dto := map[string]any{
		"Name": col.Name, "ServerId": serverID, "Id": guid, "Type": "BoxSet", "MediaType": "Unknown",
		"IsFolder": true, "ParentId": jfCollectionsGUID(), "ImageTags": tags, "BackdropImageTags": []any{},
		"UserData": ud,
	}
	dto["ChildCount"] = childCount
	dto["RecursiveItemCount"] = childCount
	return dto
}

func (a *App) jfGroupingOptions(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cat, err := a.newJfCatalog(ctx, a.jfCurrentOwner(r))
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	virtual, err := cat.virtualLibraries()
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	opts := make([]map[string]any, 0, len(cat.libs)+len(virtual))
	for _, l := range cat.libs {
		opts = append(opts, map[string]any{"Name": l.Name, "Id": jfGUID(jfKindLibrary, l.ID, 0, 0)})
	}
	for _, v := range virtual {
		if v.CollectionType == "" {
			continue
		}
		opts = append(opts, map[string]any{"Name": v.col.Name, "Id": jfGUID(jfKindCollectionView, v.col.ID, 0, 0)})
	}
	sort.SliceStable(opts, func(i, j int) bool {
		ni, _ := opts[i]["Name"].(string)
		nj, _ := opts[j]["Name"].(string)
		return ni < nj
	})
	writeJSON(w, http.StatusOK, opts)
}

func jfLibraryOptions(paths []any, realtime, chapter bool) map[string]any {
	return map[string]any{
		"Enabled": true, "EnablePhotos": false, "EnableRealtimeMonitor": realtime,
		"EnableChapterImageExtraction": chapter, "ExtractChapterImagesDuringLibraryScan": false,
		"EnableTrickplayImageExtraction": false, "ExtractTrickplayImagesDuringLibraryScan": false,
		"PathInfos": paths, "SaveLocalMetadata": false, "EnableAutomaticSeriesGrouping": false,
		"EnableEmbeddedTitles": false, "EnableEmbeddedExtrasTitles": false,
		"EnableEmbeddedEpisodeInfos": false, "AutomaticRefreshIntervalDays": 0,
		"SeasonZeroDisplayName": "Specials", "DisabledLocalMetadataReaders": []any{},
		"DisabledSubtitleFetchers": []any{}, "SubtitleFetcherOrder": []any{},
	}
}

func (a *App) jfVirtualFolders(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ownerID := a.jfCurrentOwner(r)
	cat, err := a.newJfCatalog(ctx, ownerID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	virtual, err := cat.virtualLibraries()
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	infos := make([]any, 0, len(cat.libs)+len(virtual))
	for _, lib := range cat.libs {
		roots := []any{}
		if ownerID == 0 {
			for _, p := range lib.RootPaths {
				roots = append(roots, p)
			}
		}
		pathInfos := make([]any, 0, len(roots))
		for _, p := range roots {
			pathInfos = append(pathInfos, map[string]any{"Path": p})
		}
		info := map[string]any{
			"Name": lib.Name, "Locations": roots, "CollectionType": lib.Collection,
			"ItemId": jfGUID(jfKindLibrary, lib.ID, 0, 0), "RefreshStatus": "Idle",
			"LibraryOptions": jfLibraryOptions(pathInfos, true, lib.ExtractChapterImages),
		}
		infos = append(infos, info)
	}
	for _, v := range virtual {
		info := map[string]any{
			"Name": v.col.Name, "Locations": []any{}, "ItemId": jfGUID(jfKindCollectionView, v.col.ID, 0, 0),
			"RefreshStatus": "Idle", "LibraryOptions": jfLibraryOptions([]any{}, false, false),
		}
		if v.CollectionType != "" {
			info["CollectionType"] = v.CollectionType
		}
		infos = append(infos, info)
	}
	writeJSON(w, http.StatusOK, infos)
}

// --- download ---

func (a *App) memberMayDownload(ctx context.Context, memberID int64) bool {
	if memberID == 0 {
		return true
	}
	var allow int64
	err := a.DB.SQL.QueryRowContext(ctx, "SELECT allow_video_download FROM member WHERE id = ?", memberID).Scan(&allow)
	return err == nil && allow != 0
}

func jfLocalStrmContainer(container *string, path string) string {
	cont := strings.ToLower(strings.TrimSpace(derefStr(container)))
	if cont == "" || cont == "strm" {
		return strings.TrimPrefix(strings.ToLower(filepath.Ext(path)), ".")
	}
	return cont
}

func (a *App) jfDownload(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := jfIdentityFromContext(ctx)
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	rawID := chi.URLParam(r, "item_id")
	kind, itemID, season, episode, ok := jfParseGUID(rawID)
	if !ok || (kind != jfKindItem && kind != jfKindEpisode) {
		jfEmpty(w, 404)
		return
	}
	if !a.memberMayDownload(ctx, ident.MemberID) {
		jfEmpty(w, 403)
		return
	}
	cat, err := a.newJfCatalog(ctx, ident.MemberID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	files, err := cat.filesForRef(itemID, kind, season, episode)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	selected := jfSelectSource(files, r.URL.Query().Get("mediaSourceId"), rawID)
	if len(selected) == 0 {
		jfEmpty(w, 404)
		return
	}
	f := &selected[0]
	if f.ShareToken != "" || !f.LocalBytes {
		if cloudInfo, err := a.Library.CloudFileByLibraryFile(ctx, f.ID); err == nil && cloudInfo != nil {
			a.serveCloudPlayback(w, r, localeFrom(r), cloudInfo)
			return
		}
		if info, err := a.Library.SharePlaybackByLibraryFile(ctx, f.ID); err == nil && info != nil {
			a.serveShareRedirect(w, r, localeFrom(r), info)
			return
		}
	}
	if !f.LocalBytes {
		jfEmpty(w, 404)
		return
	}
	path := f.FilePath
	isStrm := jfIsStrm(path)
	fileContainer := derefStr(f.Container)
	if isStrm {
		source, ok := parseStrmFile(path)
		if !ok {
			jfEmpty(w, 404)
			return
		}
		if source.remote != "" {
			if token := parseCloudTokenFromSTRM(source.remote); token != "" {
				cloudInfo, err := a.Library.CloudPlaybackByToken(ctx, token)
				if err != nil || cloudInfo == nil {
					jfEmpty(w, 404)
					return
				}
				a.serveCloudPlayback(w, r, localeFrom(r), cloudInfo)
				return
			}
			w.Header().Set("Location", source.remote)
			w.WriteHeader(http.StatusFound)
			return
		}
		if source.local == "" {
			jfEmpty(w, 404)
			return
		}
		path = source.local
		fileContainer = jfLocalStrmContainer(f.Container, path)
	}
	if jfIsDisc(f) {
		jfEmpty(w, 404)
		return
	}
	info, err := os.Stat(path)
	if err != nil || info.IsDir() || !info.Mode().IsRegular() {
		jfEmpty(w, 404)
		return
	}
	mime := mimeForContainer(fileContainer)
	if fileContainer == "" {
		mime = mimeForContainer(filepath.Ext(path))
	}
	clientInfo := playbackClientInfo{Name: ident.Client, DeviceName: ident.DeviceName, DeviceID: ident.DeviceID, Version: ident.Version}
	unit := playbackUnitKey{ItemID: itemID, Season: int64(season), Episode: int64(episode)}
	if kind == jfKindItem {
		unit.Season, unit.Episode = 0, 0
	}
	meter := a.playActivity.registerStream(ident.DeviceID, streamKindDownload, ident.MemberID, unit, &f.ID, filepath.Base(path), info.Size(), clientInfo, jfRangeStart(r), nil)
	defer a.playActivity.unregisterStream(meter)
	isDownload := strings.HasSuffix(strings.ToLower(r.URL.Path), "/download")
	contentType, disposition := mime, ""
	if isDownload {
		disposition = "attachment; filename*=UTF-8''" + url.PathEscape(filepath.Base(path))
	}
	serveJFBytes(w, r, path, info.Size(), contentType, disposition, meter.add)
}

func jfRangeStart(r *http.Request) int64 {
	raw := strings.TrimSpace(strings.ToLower(r.Header.Get("Range")))
	if !strings.HasPrefix(raw, "bytes=") {
		return 0
	}
	first := strings.TrimSpace(strings.Split(raw[len("bytes="):], ",")[0])
	start := strings.TrimSpace(strings.Split(first, "-")[0])
	n, err := strconv.ParseInt(start, 10, 64)
	if err != nil || n < 0 {
		return 0
	}
	return n
}

func serveJFBytes(w http.ResponseWriter, r *http.Request, path string, size int64, contentType, disposition string, onBytes func(int64)) {
	f, err := os.Open(path)
	if err != nil {
		jfEmpty(w, 404)
		return
	}
	defer func() { _ = f.Close() }()
	h := w.Header()
	h.Set("Accept-Ranges", "bytes")
	if contentType == "" {
		contentType = "application/octet-stream"
	}
	h.Set("Content-Type", contentType)
	if disposition != "" {
		h.Set("Content-Disposition", disposition)
	}
	ranges, rangeErr := parseRangeHeader(r.Header.Get("Range"), size)
	if rangeErr != nil {
		if errors.Is(rangeErr, errUnsatisfiableRange) {
			h.Set("Content-Range", fmt.Sprintf("bytes */%d", size))
			w.WriteHeader(http.StatusRequestedRangeNotSatisfiable)
			return
		}
		h.Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	writeRange := func(start, length int64) {
		if r.Method == http.MethodHead {
			return
		}
		buf := make([]byte, 64*1024)
		remaining := length
		pos := start
		for remaining > 0 {
			n := int64(len(buf))
			if n > remaining {
				n = remaining
			}
			read, rerr := f.ReadAt(buf[:n], pos)
			if read > 0 {
				written, werr := w.Write(buf[:read])
				if onBytes != nil {
					onBytes(int64(written))
				}
				if werr != nil {
					return
				}
				pos += int64(written)
				remaining -= int64(written)
			}
			if rerr != nil {
				return
			}
		}
	}
	if len(ranges) == 0 {
		h.Set("Content-Length", strconv.FormatInt(size, 10))
		w.WriteHeader(http.StatusOK)
		writeRange(0, size)
		return
	}
	if len(ranges) == 1 {
		rng := ranges[0]
		length := rng.end - rng.start + 1
		h.Set("Content-Range", fmt.Sprintf("bytes %d-%d/%d", rng.start, rng.end, size))
		h.Set("Content-Length", strconv.FormatInt(length, 10))
		w.WriteHeader(http.StatusPartialContent)
		writeRange(rng.start, length)
		return
	}
	// Multi-range fallback: delegate to standard implementation (rare).
	serveFileWithRanges(w, r, path, size, contentType)
}

// --- trickplay tile ---

func (a *App) jfTrickplayTile(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	ident := jfIdentityFromContext(ctx)
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	rawID := chi.URLParam(r, "item_id")
	kind, itemID, season, episode, ok := jfParseGUID(rawID)
	if !ok || (kind != jfKindItem && kind != jfKindEpisode) {
		jfEmpty(w, 404)
		return
	}
	width, err1 := strconv.Atoi(chi.URLParam(r, "width"))
	index, err2 := strconv.Atoi(chi.URLParam(r, "index"))
	if err1 != nil || err2 != nil {
		jfEmpty(w, 404)
		return
	}
	cat, err := a.newJfCatalog(ctx, ident.MemberID)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	files, err := cat.filesForRef(itemID, kind, season, episode)
	if err != nil {
		jfEmpty(w, 500)
		return
	}
	selected := jfSelectSource(files, r.URL.Query().Get("mediaSourceId"), rawID)
	if len(selected) == 0 {
		jfEmpty(w, 404)
		return
	}
	fileID := selected[0].ID
	idx := a.loadTrickplayIndex(fileID)
	if idx == nil || idx.TileWidth != width || index < 0 || index >= len(idx.Sheets) {
		jfEmpty(w, 404)
		return
	}
	target := filepath.Join(a.trickplayDir(fileID), idx.Sheets[index])
	info, err := os.Stat(target)
	if err != nil || !info.Mode().IsRegular() {
		jfEmpty(w, 404)
		return
	}
	data, err := os.ReadFile(target)
	if err != nil {
		jfEmpty(w, 404)
		return
	}
	w.Header().Set("Content-Type", "image/jpeg")
	_, _ = w.Write(data)
}

// --- active encodings ---

func (a *App) jfActiveEncodings(w http.ResponseWriter, r *http.Request) {
	ident := jfIdentityFromContext(r.Context())
	if ident == nil {
		jfEmpty(w, 401)
		return
	}
	psid := r.URL.Query().Get("playSessionId")
	if psid != "" {
		if sid := a.takePlaySession(psid); sid != "" {
			a.stopSessionInternalByID(sid, "播放器请求停止转码（ActiveEncodings）")
		}
		jfEmpty(w, 204)
		return
	}
	a.stopForDevice(ident.DeviceID, "播放器请求停止本设备转码（ActiveEncodings）")
	jfEmpty(w, 204)
}

// --- helpers for streaming metadata currently unused placeholders ---

var _ = context.Background
var _ = math.Ceil
var _ = io.EOF
