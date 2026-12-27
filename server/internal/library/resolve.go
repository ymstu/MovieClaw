package library

import (
	"context"
	"regexp"
	"strconv"
	"strings"
	"unicode"

	"github.com/movieclaw/movieclaw/server/internal/i18n"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

// storedFields mirrors movieclaw_api.i18n.stored.stored_fields: the source
// (Chinese) text beside the catalog reference, for a JSON history column.
func storedFields(key string, params map[string]any) map[string]any {
	if params == nil {
		params = map[string]any{}
	}
	return map[string]any{
		"message":        i18n.T("zh-Hans", key, params),
		"message_key":    key,
		"message_params": params,
	}
}

// storedText is the source-language rendering of key, used for values stored
// or compared as plain text.
func storedText(key string, params map[string]any) string {
	return i18n.T("zh-Hans", key, params)
}

// The scan identifier is "a verification problem, not a search problem": every
// candidate must pass a title gate and must not be contradicted by local
// evidence (year/runtime/season counts). See library/resolve.py.

const (
	runtimeStrongSeconds = 180
	runtimeWeakSeconds   = 600
	detailCandidatesMax  = 5
	pinnedYearTolerance  = 2
	pinnedRuntimeRatio   = 3
	pinnedRuntimeGap     = 30 * 60
)

var nonWordRe = regexp.MustCompile(`[^\p{L}\p{N}_]+`)
var trailingYearRe = regexp.MustCompile(`^(?P<stem>.*\S)\s+(?P<year>(?:18|19|20)\d{2})$`)
var trailingTheMovieRe = regexp.MustCompile(`(?i)\s+the\s+movie$`)

// LocalEvidence is what the local file/dir names tell us about a work.
type LocalEvidence struct {
	Title           string
	Year            *int
	Season          int // 0 = unknown (S00 specials never count)
	Episode         int
	DurationSeconds *int
	AltTitle        string
	TotalEpisodes   *int
	LocalEpisodes   *int
}

// ResolveCandidate is a candidate handed back to the user for manual claiming.
type ResolveCandidate struct {
	TMDBID       int64    `json:"tmdb_id"`
	Title        string   `json:"title"`
	Year         *int     `json:"year,omitempty"`
	EpisodeCount *int     `json:"episode_count,omitempty"`
	Reasons      []string `json:"reasons"`
}

// ResolveOutcome is the verdict of one identification attempt.
type ResolveOutcome struct {
	TMDBID        int64
	Candidates    []ResolveCandidate
	Reason        string
	ReasonMessage map[string]any
}

// normalizeTitle folds a title to its comparison form: NFKC-ish width folding,
// case folding, then only letters/digits are kept.
//
// Deviation from Python: OpenCC traditional→simplified conversion is not
// applied (pure Go, no dictionary dependency), so a traditional-Chinese title
// only matches a candidate whose title is written the same way. Year/runtime
// evidence still adjudicates those cases.
func normalizeTitle(text string) string {
	var b strings.Builder
	for _, r := range text {
		// Full-width forms → ASCII (the NFKC part that matters for file names).
		if r >= 0xFF01 && r <= 0xFF5E {
			r -= 0xFEE0
		}
		b.WriteRune(unicode.ToLower(r))
	}
	folded := b.String()
	return strings.ReplaceAll(nonWordRe.ReplaceAllString(folded, ""), "_", "")
}

// normalizeSeriesName is the conservative series key form: strip whitespace,
// fold case, change nothing else.
func normalizeSeriesName(name string) string {
	return strings.ToLower(strings.Join(strings.Fields(name), ""))
}

type resolveCandidate struct {
	tmdbID        int64
	title         string
	originalTitle string
	year          *int
	names         map[string]bool
	detailLoaded  bool
	runtimeSecs   *int
	seasonCount   *int
	isAnimation   bool
	episodeCounts map[int]int
}

func candidateFromSearch(raw map[string]any) *resolveCandidate {
	id := int64(imageInt(raw, "id"))
	title := jsonString(raw, "title")
	if title == "" {
		title = jsonString(raw, "name")
	}
	if id <= 0 || title == "" {
		return nil
	}
	original := jsonString(raw, "original_title")
	if original == "" {
		original = jsonString(raw, "original_name")
	}
	if original == "" {
		original = title
	}
	date := jsonString(raw, "release_date")
	if date == "" {
		date = jsonString(raw, "first_air_date")
	}
	return &resolveCandidate{
		tmdbID: id, title: title, originalTitle: original, year: parseYear(date),
		names:         map[string]bool{normalizeTitle(title): true, normalizeTitle(original): true},
		episodeCounts: map[int]int{},
	}
}

func loadCandidateDetail(ctx context.Context, client *tmdb.Client, kind string, candidate *resolveCandidate, language string) {
	if candidate.detailLoaded {
		return
	}
	cache := importCacheFrom(ctx)
	cacheKey := importDetailKey{kind: kind, tmdbID: candidate.tmdbID, language: language}
	var detail map[string]any
	if cache != nil {
		detail = cache.details[cacheKey]
	}
	if detail == nil {
		var err error
		detail, err = client.GetJSON(ctx, kind+"/"+strconv.FormatInt(candidate.tmdbID, 10), map[string]string{
			"append_to_response": "alternative_titles,translations",
			"language":           language,
		})
		if err != nil {
			return
		}
		if cache != nil {
			cache.details[cacheKey] = detail
		}
	}
	candidate.detailLoaded = true
	alt := jsonMap(detail, "alternative_titles")
	entries := jsonList(alt, "titles")
	if len(entries) == 0 {
		entries = jsonList(alt, "results")
	}
	for _, item := range entries {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if name := jsonString(entry, "title"); name != "" {
			candidate.names[normalizeTitle(name)] = true
		}
	}
	for _, item := range jsonList(jsonMap(detail, "translations"), "translations") {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		payload, _ := entry["data"].(map[string]any)
		name := jsonString(payload, "title")
		if name == "" {
			name = jsonString(payload, "name")
		}
		if name != "" {
			candidate.names[normalizeTitle(name)] = true
		}
	}
	if kind == "movie" {
		if runtime := jsonInt(detail, "runtime"); runtime != nil && *runtime > 0 {
			seconds := *runtime * 60
			candidate.runtimeSecs = &seconds
		}
		return
	}
	if seasons := jsonInt(detail, "number_of_seasons"); seasons != nil && *seasons > 0 {
		candidate.seasonCount = seasons
	}
	for _, item := range jsonList(detail, "genres") {
		entry, ok := item.(map[string]any)
		if ok && imageInt(entry, "id") == 16 {
			candidate.isAnimation = true
		}
	}
	for _, item := range jsonList(detail, "seasons") {
		entry, ok := item.(map[string]any)
		if !ok {
			continue
		}
		number := jsonInt(entry, "season_number")
		count := jsonInt(entry, "episode_count")
		if number != nil && count != nil && *number > 0 && *count > 0 {
			candidate.episodeCounts[*number] = *count
		}
	}
}

func searchCandidates(ctx context.Context, client *tmdb.Client, kind, query, language string, year *int) ([]*resolveCandidate, error) {
	cache := importCacheFrom(ctx)
	cacheKey := importSearchKey{kind: kind, query: query, language: language}
	if year != nil {
		cacheKey.year = *year
	}
	if cache != nil {
		if out, ok := cache.search[cacheKey]; ok {
			return out, nil
		}
	}
	params := map[string]string{"query": query, "language": language}
	if year != nil {
		if kind == "movie" {
			params["primary_release_year"] = strconv.Itoa(*year)
		} else {
			params["first_air_date_year"] = strconv.Itoa(*year)
		}
	}
	data, err := client.GetJSON(ctx, "search/"+kind, params)
	if err != nil {
		return nil, err
	}
	var out []*resolveCandidate
	for _, item := range jsonList(data, "results") {
		raw, ok := item.(map[string]any)
		if !ok {
			continue
		}
		if candidate := candidateFromSearch(raw); candidate != nil {
			out = append(out, candidate)
		}
		if len(out) >= detailCandidatesMax {
			break
		}
	}
	if cache != nil {
		cache.search[cacheKey] = out
	}
	return out, nil
}

func candidateToUser(kind string, evidence *LocalEvidence, candidate *resolveCandidate) ResolveCandidate {
	reasons := corroborationReasons(kind, evidence, candidate)
	out := ResolveCandidate{
		TMDBID: candidate.tmdbID, Title: candidate.title, Year: candidate.year, Reasons: reasons,
	}
	if kind == "tv" {
		season := evidence.Season
		if season == 0 {
			season = 1
		}
		if count, ok := candidate.episodeCounts[season]; ok {
			out.EpisodeCount = &count
		}
	}
	return out
}

func corroborationReasons(kind string, evidence *LocalEvidence, candidate *resolveCandidate) []string {
	reasons := []string{}
	if evidence.Year != nil && candidate.year != nil {
		gap := *candidate.year - *evidence.Year
		if gap < 0 {
			gap = -gap
		}
		switch gap {
		case 0:
			reasons = append(reasons, storedText("library.identification.yearExact", nil))
		case 1:
			reasons = append(reasons, storedText("library.identification.yearNear", nil))
		}
	}
	if kind == "movie" && evidence.DurationSeconds != nil && candidate.runtimeSecs != nil {
		gap := *candidate.runtimeSecs - *evidence.DurationSeconds
		if gap < 0 {
			gap = -gap
		}
		if gap <= runtimeStrongSeconds {
			reasons = append(reasons, storedText("library.identification.runtimeExact", nil))
		} else if gap <= runtimeWeakSeconds {
			reasons = append(reasons, storedText("library.identification.runtimeNear", nil))
		}
	}
	if kind == "tv" {
		if evidence.Season > 0 && candidate.seasonCount != nil && *candidate.seasonCount >= evidence.Season {
			reasons = append(reasons, storedText("library.identification.seasonCoverage", map[string]any{"count": evidence.Season}))
		}
		if evidence.Season > 0 && evidence.Episode > 0 {
			if count, ok := candidate.episodeCounts[evidence.Season]; ok && count >= evidence.Episode {
				reasons = append(reasons, storedText("library.identification.episodeCoverage", nil))
			}
		}
		if totalEpisodesMatch(evidence, candidate) {
			reasons = append(reasons, storedText("library.identification.totalEpisodes", map[string]any{"count": *evidence.TotalEpisodes}))
		}
		if localEpisodesMatch(evidence, candidate) {
			reasons = append(reasons, storedText("library.identification.localEpisodes", map[string]any{"count": *evidence.LocalEpisodes}))
		}
	}
	return reasons
}

func totalEpisodesMatch(evidence *LocalEvidence, candidate *resolveCandidate) bool {
	if evidence.TotalEpisodes == nil {
		return false
	}
	season := evidence.Season
	if season == 0 {
		season = 1
	}
	count, ok := candidate.episodeCounts[season]
	return ok && count == *evidence.TotalEpisodes
}

func localEpisodesMatch(evidence *LocalEvidence, candidate *resolveCandidate) bool {
	if evidence.LocalEpisodes == nil {
		return false
	}
	season := evidence.Season
	if season == 0 {
		season = 1
	}
	count, ok := candidate.episodeCounts[season]
	return ok && count == *evidence.LocalEpisodes
}

// strongCorroborations are the non-trivial evidence items that allow a
// year-filtered re-search hit to be trusted (year alone is circular there).
func strongCorroborations(kind string, evidence *LocalEvidence, candidate *resolveCandidate) bool {
	if kind == "movie" && evidence.DurationSeconds != nil && candidate.runtimeSecs != nil {
		gap := *candidate.runtimeSecs - *evidence.DurationSeconds
		if gap < 0 {
			gap = -gap
		}
		if gap <= runtimeWeakSeconds {
			return true
		}
	}
	if kind == "tv" {
		if evidence.Season >= 2 && candidate.seasonCount != nil && *candidate.seasonCount >= evidence.Season {
			return true
		}
		if evidence.Season > 0 && evidence.Episode >= 2 {
			if count, ok := candidate.episodeCounts[evidence.Season]; ok && count >= evidence.Episode {
				return true
			}
		}
		if totalEpisodesMatch(evidence, candidate) || localEpisodesMatch(evidence, candidate) {
			return true
		}
	}
	return false
}

func animeSeasonExempt(evidence *LocalEvidence, candidate *resolveCandidate) bool {
	if !candidate.isAnimation {
		return false
	}
	if evidence.Year == nil || candidate.year == nil {
		return true
	}
	gap := *evidence.Year - *candidate.year
	return gap >= 0 && gap <= evidence.Season*2
}

func counterEvidence(kind string, evidence *LocalEvidence, candidate *resolveCandidate) string {
	if kind == "movie" && evidence.Year != nil && candidate.year != nil {
		gap := *candidate.year - *evidence.Year
		if gap < 0 {
			gap = -gap
		}
		if gap >= 2 {
			return "year"
		}
	}
	if kind == "tv" && evidence.Season > 0 && candidate.seasonCount != nil &&
		*candidate.seasonCount < evidence.Season && !animeSeasonExempt(evidence, candidate) {
		return "season"
	}
	return ""
}

func dedupeCandidates(items []ResolveCandidate) []ResolveCandidate {
	seen := map[int64]bool{}
	out := make([]ResolveCandidate, 0, len(items))
	for _, item := range items {
		if seen[item.TMDBID] {
			continue
		}
		seen[item.TMDBID] = true
		out = append(out, item)
	}
	return out
}

func adjudicate(kind string, evidence *LocalEvidence, survivors []*resolveCandidate) *resolveCandidate {
	if len(survivors) == 1 {
		return survivors[0]
	}
	var corroborated []*resolveCandidate
	for _, candidate := range survivors {
		if len(corroborationReasons(kind, evidence, candidate)) > 0 {
			corroborated = append(corroborated, candidate)
		}
	}
	if len(corroborated) == 1 {
		return corroborated[0]
	}
	pool := corroborated
	if len(pool) == 0 {
		pool = survivors
	}
	var exactEpisodes []*resolveCandidate
	for _, candidate := range pool {
		if localEpisodesMatch(evidence, candidate) {
			exactEpisodes = append(exactEpisodes, candidate)
		}
	}
	if len(exactEpisodes) == 1 {
		return exactEpisodes[0]
	}
	if evidence.Year != nil {
		var exactYear []*resolveCandidate
		for _, candidate := range pool {
			if candidate.year != nil && *candidate.year == *evidence.Year {
				exactYear = append(exactYear, candidate)
			}
		}
		if len(exactYear) == 1 {
			return exactYear[0]
		}
	}
	if kind == "movie" && evidence.DurationSeconds != nil {
		var strong []*resolveCandidate
		for _, candidate := range pool {
			if candidate.runtimeSecs == nil {
				continue
			}
			gap := *candidate.runtimeSecs - *evidence.DurationSeconds
			if gap < 0 {
				gap = -gap
			}
			if gap <= runtimeStrongSeconds {
				strong = append(strong, candidate)
			}
		}
		if len(strong) == 1 {
			return strong[0]
		}
	}
	return nil
}

func runtimeRescue(kind string, evidence *LocalEvidence, candidates []*resolveCandidate) *resolveCandidate {
	if kind != "movie" || evidence.DurationSeconds == nil {
		return nil
	}
	var hits []*resolveCandidate
	for _, candidate := range candidates {
		if candidate.runtimeSecs == nil {
			continue
		}
		gap := *candidate.runtimeSecs - *evidence.DurationSeconds
		if gap < 0 {
			gap = -gap
		}
		if gap <= runtimeStrongSeconds && counterEvidence(kind, evidence, candidate) == "" {
			hits = append(hits, candidate)
		}
	}
	if len(hits) == 1 {
		return hits[0]
	}
	return nil
}

func verifyPool(ctx context.Context, client *tmdb.Client, kind string, evidence *LocalEvidence, candidates []*resolveCandidate, language string) ResolveOutcome {
	if len(candidates) == 0 {
		return ResolveOutcome{Reason: "library.identification.noSearchResults",
			ReasonMessage: storedFields("library.identification.noSearchResults", nil)}
	}
	wanted := normalizeTitle(evidence.Title)
	for _, candidate := range candidates {
		loadCandidateDetail(ctx, client, kind, candidate, language)
	}
	users := func(pool []*resolveCandidate) []ResolveCandidate {
		out := make([]ResolveCandidate, 0, len(pool))
		for _, candidate := range pool {
			out = append(out, candidateToUser(kind, evidence, candidate))
		}
		return out
	}
	var passers []*resolveCandidate
	for _, candidate := range candidates {
		if candidate.names[wanted] {
			passers = append(passers, candidate)
		}
	}
	if len(passers) == 0 {
		if picked := runtimeRescue(kind, evidence, candidates); picked != nil {
			return ResolveOutcome{TMDBID: picked.tmdbID}
		}
		return ResolveOutcome{
			Candidates:    users(candidates),
			Reason:        "library.identification.titleMismatch",
			ReasonMessage: storedFields("library.identification.titleMismatch", nil),
		}
	}
	var survivors, rejected []*resolveCandidate
	for _, candidate := range passers {
		if counterEvidence(kind, evidence, candidate) != "" {
			rejected = append(rejected, candidate)
			continue
		}
		survivors = append(survivors, candidate)
	}
	if len(survivors) == 0 {
		return ResolveOutcome{
			Candidates:    users(rejected),
			Reason:        "library.identification.localMismatch",
			ReasonMessage: storedFields("library.identification.localMismatch", nil),
		}
	}
	picked := adjudicate(kind, evidence, survivors)
	if picked == nil {
		return ResolveOutcome{
			Candidates: users(survivors),
			Reason:     "library.identification.ambiguous",
			ReasonMessage: storedFields("library.identification.ambiguous",
				map[string]any{"count": len(survivors)}),
		}
	}
	return ResolveOutcome{TMDBID: picked.tmdbID}
}

func exactYearRecheck(ctx context.Context, client *tmdb.Client, kind string, evidence *LocalEvidence, candidates []*resolveCandidate, outcome ResolveOutcome, language string) ResolveOutcome {
	if kind != "movie" || evidence.Year == nil {
		return outcome
	}
	var picked *resolveCandidate
	for _, candidate := range candidates {
		if candidate.tmdbID == outcome.TMDBID {
			picked = candidate
			break
		}
	}
	if picked == nil || (picked.year != nil && *picked.year == *evidence.Year) {
		return outcome
	}
	query := strings.TrimSpace(strings.NewReplacer(".", " ", "_", " ").Replace(evidence.Title))
	extra, err := searchCandidates(ctx, client, kind, query, language, evidence.Year)
	if err != nil {
		return outcome
	}
	known := map[int64]bool{}
	for _, candidate := range candidates {
		known[candidate.tmdbID] = true
	}
	var fresh []*resolveCandidate
	for _, candidate := range extra {
		if !known[candidate.tmdbID] {
			fresh = append(fresh, candidate)
		}
	}
	if len(fresh) == 0 {
		return outcome
	}
	return verifyPool(ctx, client, kind, evidence, append(append([]*resolveCandidate{}, candidates...), fresh...), language)
}

func verifyQuery(ctx context.Context, client *tmdb.Client, kind string, evidence *LocalEvidence, language string) ResolveOutcome {
	query := strings.TrimSpace(strings.NewReplacer(".", " ", "_", " ").Replace(evidence.Title))
	candidates, err := searchCandidates(ctx, client, kind, query, language, nil)
	if err != nil {
		return ResolveOutcome{
			Reason:        "library.identification.queryFailed",
			ReasonMessage: storedFields("library.identification.queryFailed", map[string]any{"detail": err.Error()}),
		}
	}
	outcome := verifyPool(ctx, client, kind, evidence, candidates, language)
	if outcome.TMDBID > 0 {
		return exactYearRecheck(ctx, client, kind, evidence, candidates, outcome, language)
	}
	if evidence.Year == nil {
		return outcome
	}
	extra, err := searchCandidates(ctx, client, kind, query, language, evidence.Year)
	if err != nil {
		return outcome
	}
	known := map[int64]bool{}
	for _, candidate := range candidates {
		known[candidate.tmdbID] = true
	}
	var fresh []*resolveCandidate
	for _, candidate := range extra {
		if !known[candidate.tmdbID] {
			fresh = append(fresh, candidate)
		}
	}
	if len(fresh) == 0 {
		return outcome
	}
	extraOutcome := verifyPool(ctx, client, kind, evidence, fresh, language)
	if extraOutcome.TMDBID == 0 {
		return ResolveOutcome{
			Candidates:    dedupeCandidates(append(append([]ResolveCandidate{}, outcome.Candidates...), extraOutcome.Candidates...)),
			Reason:        firstNonEmpty(outcome.Reason, extraOutcome.Reason),
			ReasonMessage: outcome.ReasonMessage,
		}
	}
	var picked *resolveCandidate
	for _, candidate := range fresh {
		if candidate.tmdbID == extraOutcome.TMDBID {
			picked = candidate
			break
		}
	}
	if picked == nil || !strongCorroborations(kind, evidence, picked) {
		return ResolveOutcome{
			Candidates: dedupeCandidates(append(append([]ResolveCandidate{}, outcome.Candidates...),
				candidateToUser(kind, evidence, picked))),
			Reason:        firstNonEmpty(outcome.Reason, "library.identification.yearOnly"),
			ReasonMessage: firstNonNil(outcome.ReasonMessage, storedFields("library.identification.yearOnly", nil)),
		}
	}
	return extraOutcome
}

func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func firstNonNil(values ...map[string]any) map[string]any {
	for _, v := range values {
		if v != nil {
			return v
		}
	}
	return nil
}

// fixLookalikeTitle undoes the common release-name obfuscation that swaps a
// lowercase "l" for a capital "I" inside a word (e.g. "FormuIa" → "Formula").
func fixLookalikeTitle(text string) string {
	runes := []rune(text)
	for i := 1; i+1 < len(runes); i++ {
		if runes[i] == 'I' && unicode.IsLower(runes[i-1]) && unicode.IsLower(runes[i+1]) {
			runes[i] = 'l'
		}
	}
	return string(runes)
}

// degradedEvidences are the fallback query forms tried when the primary title
// yields nothing (trailing year split, doubled-name fold, lookalike fixes).
func degradedEvidences(evidence *LocalEvidence) []*LocalEvidence {
	spaced := strings.TrimSpace(strings.NewReplacer(".", " ", "_", " ").Replace(evidence.Title))
	var forms []*LocalEvidence
	if fixed := fixLookalikeTitle(spaced); fixed != spaced {
		form := *evidence
		form.Title = fixed
		form.AltTitle = ""
		forms = append(forms, &form)
		if trimmed := strings.TrimSpace(trailingTheMovieRe.ReplaceAllString(fixed, "")); trimmed != "" && trimmed != fixed {
			short := form
			short.Title = trimmed
			forms = append(forms, &short)
		}
	}
	if match := trailingYearRe.FindStringSubmatch(spaced); match != nil {
		year, err := strconv.Atoi(match[2])
		if err == nil && (evidence.Year == nil || *evidence.Year == year) {
			form := *evidence
			form.Title = match[1]
			form.Year = &year
			form.AltTitle = ""
			forms = append(forms, &form)
		}
	}
	tokens := strings.Fields(spaced)
	half := len(tokens) / 2
	if len(tokens) >= 2 && len(tokens)%2 == 0 {
		same := true
		for i := 0; i < half; i++ {
			if !strings.EqualFold(tokens[i], tokens[half+i]) {
				same = false
				break
			}
		}
		if same {
			form := *evidence
			form.Title = strings.Join(tokens[:half], " ")
			form.AltTitle = ""
			forms = append(forms, &form)
		}
	}
	return forms
}

// ResolveIdentity runs the verification chain for one file's evidence and
// returns the TMDB id it settles on (0 = no confident match).
func ResolveIdentity(ctx context.Context, client *tmdb.Client, kind string, evidence *LocalEvidence, language string) ResolveOutcome {
	outcome := verifyQuery(ctx, client, kind, evidence, language)
	if outcome.TMDBID > 0 {
		return outcome
	}
	if evidence.AltTitle != "" && normalizeTitle(evidence.AltTitle) != normalizeTitle(evidence.Title) {
		form := *evidence
		form.Title = evidence.AltTitle
		form.AltTitle = ""
		retried := verifyQuery(ctx, client, kind, &form, language)
		if retried.TMDBID > 0 {
			return retried
		}
		if len(outcome.Candidates) == 0 {
			return retried
		}
		return outcome
	}
	for _, form := range degradedEvidences(evidence) {
		retried := verifyQuery(ctx, client, kind, form, language)
		if retried.TMDBID > 0 {
			return retried
		}
	}
	return outcome
}
