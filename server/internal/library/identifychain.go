package library

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"github.com/movieclaw/movieclaw/server/internal/scrapeconf"
	"github.com/movieclaw/movieclaw/server/internal/tmdb"
)

// The scan identification chain, mirroring library/scan.py::_identify:
//
//	⓪ kind conflict (NFO root element, or episode markers inside a movie
//	  library) — zero network cost, and the only failure that means "wrong
//	  library" rather than "could not recognize";
//	① explicit identity: [tmdbid=N] path tag (nearest first) → entry NFO,
//	  accepted unless the local evidence strongly contradicts it;
//	② name evidence → TMDB verification (library/resolve.go).
//
// Deviation from Python: title evidence comes from deterministic file/dir
// name parsing instead of NER (no model in the Go server). Year/runtime/
// season evidence still adjudicates, and every result goes through the same
// verification pool, so a wrong guess is rejected exactly as before.

const (
	codeUnparsable      = "unparsable"
	codeTMDBUnreachable = "tmdb_unreachable"
	codeAmbiguous       = "ambiguous"
	codeNoMatch         = "no_match"
	codeKindMismatch    = "kind_mismatch"
	codeUnitUnresolved  = "unit_unresolved"

	identityManual   = "manual"
	identityPathTag  = "path_tag"
	identityNFO      = "nfo"
	identityResolved = "resolved"
	identityLocal    = "local"
)

// pathTMDBTagRe matches the [tmdbid=N] / [tmdb-N] / {tmdbid=N} convention.
var pathTMDBTagRe = regexp.MustCompile(`(?i)[\[{]\s*tmdb(?:id)?\s*[-=]\s*(\d+)\s*[\]}]`)

// packSeasonRe matches a season marker inside a title-carrying season pack
// directory ("House.M.D.S04.1080p", "豪斯医生 第四季").
var packSeasonRe = regexp.MustCompile(`(?i)(?:^|[^0-9a-z])s(\d{1,3})(?:[^0-9a-z]|$)|season[ ._-]*(\d{1,3})|第\s*(\d{1,3})\s*季`)

var conventionalTitleRe = regexp.MustCompile(`^(.+?)\s*\((\d{4})\)`)

var squareTagRe = regexp.MustCompile(`[\[{][^\]}]*[\]}]`)

// pathTMDBIDs returns every [tmdbid=N] tag on the file name and each parent
// directory up to the library root, nearest first and deduplicated.
func pathTMDBIDs(root, filePath string) []int64 {
	root = filepath.Clean(root)
	current := filepath.Clean(filePath)
	var out []int64
	seen := map[int64]bool{}
	for {
		for _, raw := range pathTMDBTagRe.FindAllStringSubmatch(filepath.Base(current), -1) {
			id, err := strconv.ParseInt(raw[1], 10, 64)
			if err == nil && id > 0 && !seen[id] {
				seen[id] = true
				out = append(out, id)
			}
		}
		if current == root || filepath.Dir(current) == current {
			return out
		}
		current = filepath.Dir(current)
	}
}

// pathTMDBID returns the nearest explicit tag, or (0, false).
func pathTMDBID(root, filePath string) (int64, bool) {
	ids := pathTMDBIDs(root, filePath)
	if len(ids) == 0 {
		return 0, false
	}
	return ids[0], true
}

// entryLike reports whether a directory name is an entry declaration: an
// explicit tmdb tag or the "Title (Year)" convention.
func entryLike(name string) bool {
	if pathTMDBTagRe.MatchString(name) {
		return true
	}
	_, _, ok := conventionalTitle(name)
	return ok
}

// conventionalTitle splits "Title (Year)[tags]" into title and year.
func conventionalTitle(text string) (string, int, bool) {
	cleaned := strings.TrimSpace(squareTagRe.ReplaceAllString(text, " "))
	m := conventionalTitleRe.FindStringSubmatch(cleaned)
	if m == nil {
		return "", 0, false
	}
	year, err := strconv.Atoi(m[2])
	if err != nil {
		return "", 0, false
	}
	title := strings.TrimSpace(m[1])
	if title == "" {
		return "", 0, false
	}
	return title, year, true
}

// entryDirs lists the directories between the library root and the file,
// nearest first, skipping season directories. A title-carrying season pack
// directory is skipped too, but only when its parent is clearly an entry —
// otherwise the pack directory is the entry itself.
func entryDirs(root, filePath string) []string {
	root = filepath.Clean(root)
	dir := filepath.Dir(filepath.Clean(filePath))
	var chain []string
	for dir != root && filepath.Dir(dir) != dir {
		if !pathUnderRoot(dir, root) {
			break
		}
		chain = append(chain, dir)
		dir = filepath.Dir(dir)
	}
	out := make([]string, 0, len(chain))
	for index, candidate := range chain {
		name := filepath.Base(candidate)
		if scanSeasonDir.MatchString(name) {
			continue
		}
		if len(out) == 0 && index+1 < len(chain) && packSeasonRe.MatchString(name) && entryLike(filepath.Base(chain[index+1])) {
			continue
		}
		out = append(out, candidate)
	}
	return out
}

// entryDir is the single entry directory of a file ("" when it has none).
func entryDir(root, filePath string) string {
	dirs := entryDirs(root, filePath)
	if len(dirs) == 0 {
		return ""
	}
	return dirs[0]
}

// entryNFO resolves the entry-level NFO that applies to a file. Candidates
// declaring a TMDB id win (the id is the most valuable thing an NFO holds),
// and a candidate whose root element matches the library kind wins over one
// that contradicts it.
func entryNFO(kind, root, filePath string, isDisc bool) *NfoIdentity {
	entry := entryDir(root, filePath)
	if isDisc && entry == "" {
		entry = filepath.Dir(filePath)
	}
	var best *NfoIdentity
	bestScore := -1
	for _, candidate := range EntryNFOCandidates(kind, entry, root, filePath) {
		identity := ReadEntryIdentity(candidate)
		if identity == nil {
			continue
		}
		score := 0
		if identity.TMDBID != nil {
			score += 2
		}
		if identity.Kind == kind {
			score += 1
		}
		if score > bestScore {
			best, bestScore = identity, score
		}
		if score == 3 {
			return best
		}
	}
	return best
}

// kindConflict reports a wrong-library placement, or nil. Only explicit
// signals count: an NFO root element of the other kind, or episode structure
// inside a movie library.
func kindConflict(kind, root, filePath string, nfo *NfoIdentity, isDisc bool) map[string]any {
	if nfo != nil && nfo.Kind != "" && nfo.Kind != kind {
		name := "movie"
		if nfo.Kind == "tv" {
			name = "tvshow"
		}
		return storedFields("library.identification.nfoKindMismatch", map[string]any{
			"filename": name, "actual": nfo.Kind, "library": kind,
		})
	}
	if kind != "movie" {
		return nil
	}
	parsed := parseMediaText(unitName(filePath, isDisc), 0)
	if seasonFromPath(filepath.ToSlash(filepath.Dir(filePath))) > 0 || parsed.HasUnit {
		return storedFields("library.identification.episodesInMovie", nil)
	}
	return nil
}

// unitName is the text an episode/spec parser should look at: the file stem,
// or the directory name for disc entries.
func unitName(filePath string, isDisc bool) string {
	if isDisc {
		return filepath.Base(filePath)
	}
	base := filepath.Base(filePath)
	return strings.TrimSuffix(base, filepath.Ext(base))
}

// guessEvidence collects what the file and directory names say about a work.
// Every directory between the root and the file is a candidate source, so a
// grouping layer ("剧集/大陆/风筝 (2017)/…") does not hide the entry name.
func guessEvidence(kind, root, filePath string, isDisc bool, nowYear int) *LocalEvidence {
	evidences := evidenceCandidates(kind, root, filePath, isDisc, nowYear)
	if len(evidences) == 0 {
		return nil
	}
	return evidences[0]
}

// evidenceCandidates returns every distinct (title, year) reading of the
// path's names in priority order: the file name first for movies, entry
// directories first for shows. The first element is the primary reading used
// by guessEvidence; the rest are fallbacks when TMDB knows nothing about it.
func evidenceCandidates(kind, root, filePath string, isDisc bool, nowYear int) []*LocalEvidence {
	dirs := entryDirs(root, filePath)
	dirNames := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		dirNames = append(dirNames, filepath.Base(dir))
	}
	own := unitName(filePath, isDisc)
	var sources []string
	if kind == "tv" {
		sources = append(append([]string{}, dirNames...), own)
	} else {
		var titled []string
		for _, name := range dirNames {
			if _, _, ok := conventionalTitle(name); ok {
				titled = append(titled, name)
			}
		}
		seen := map[string]bool{}
		for _, name := range append(append(titled, own), dirNames...) {
			if !seen[name] {
				seen[name] = true
				sources = append(sources, name)
			}
		}
	}

	// Season/episode evidence is merged across *every* source: a season pack
	// directory carries the season, the file name carries the episode.
	maxSeason, maxEpisode := 0, 0
	for _, text := range sources {
		parsed := parseMediaText(text, nowYear)
		if parsed.Season > maxSeason {
			maxSeason = parsed.Season
		}
		if parsed.Episode > maxEpisode {
			maxEpisode = parsed.Episode
		}
	}
	var evidences []*LocalEvidence
	seenKey := map[string]bool{}
	for _, text := range sources {
		parsed := parseMediaText(text, nowYear)
		plainTitle, plainYear, conventional := conventionalTitle(text)
		var evidence *LocalEvidence
		switch {
		case conventional && parsed.Title != "" && normalizeTitle(plainTitle) != normalizeTitle(parsed.Title):
			// The convention name is the整理 tool's product and wins as the
			// primary query; the parsed form becomes the alternate form.
			year := plainYear
			evidence = &LocalEvidence{Title: plainTitle, Year: &year, AltTitle: parsed.Title}
		case conventional:
			year := plainYear
			alt := ""
			if parsed.Title != "" && normalizeTitle(parsed.Title) != normalizeTitle(plainTitle) {
				alt = parsed.Title
			}
			evidence = &LocalEvidence{Title: plainTitle, Year: &year, AltTitle: alt}
		case parsed.Title != "":
			evidence = &LocalEvidence{Title: parsed.Title, Year: parsed.Year}
		}
		if evidence == nil {
			continue
		}
		if kind == "tv" {
			evidence.Season = maxSeason
			evidence.Episode = maxEpisode
		}
		key := normalizeTitle(evidence.Title) + "|" + strconv.Itoa(intOrZero(evidence.Year)) + "|" + normalizeTitle(evidence.AltTitle)
		if seenKey[key] {
			continue
		}
		seenKey[key] = true
		evidences = append(evidences, evidence)
	}
	return evidences
}

// pinnedTMDBID returns an explicitly declared identity: a path tag wins over
// an NFO (the tag is the newer declaration).
func pinnedTMDBID(root, filePath string, nfo *NfoIdentity) (int64, string) {
	if id, ok := pathTMDBID(root, filePath); ok {
		return id, identityPathTag
	}
	if nfo != nil && nfo.TMDBID != nil {
		return *nfo.TMDBID, identityNFO
	}
	return 0, ""
}

// pinnedMismatch reports whether a declared identity is strongly contradicted
// by local evidence. A matching title is never overturned; a title mismatch
// needs at least one hard signal (year window or runtime).
func pinnedMismatch(profile *MediaProfile, evidence *LocalEvidence, durationSeconds *int) map[string]any {
	if evidence == nil {
		return nil
	}
	local := normalizeTitle(evidence.Title)
	titleMatched := false
	for _, text := range append([]string{profile.Title, profile.OriginalTitle}, profile.Aliases...) {
		known := normalizeTitle(text)
		if known == "" {
			continue
		}
		if known == local {
			titleMatched = true
			break
		}
		if len([]rune(known)) >= 2 && len([]rune(local)) >= 2 &&
			(strings.Contains(known, local) || strings.Contains(local, known)) {
			titleMatched = true
			break
		}
	}
	if titleMatched {
		return nil
	}
	lastAirYear := 0
	if profile.Kind == "tv" {
		for _, season := range profile.Seasons {
			if season.AirDate == nil || len(*season.AirDate) < 4 {
				continue
			}
			if year, err := strconv.Atoi((*season.AirDate)[:4]); err == nil && year > lastAirYear {
				lastAirYear = year
			}
		}
	}
	yearConflict := false
	if evidence.Year != nil && profile.Year != nil {
		latest := *profile.Year
		if lastAirYear > latest {
			latest = lastAirYear
		}
		yearConflict = *evidence.Year < *profile.Year-pinnedYearTolerance ||
			*evidence.Year > latest+pinnedYearTolerance
	}
	runtimeConflict := false
	runtimeMinutes := 0
	if profile.RuntimeMinutes != nil {
		runtimeMinutes = *profile.RuntimeMinutes
	}
	if durationSeconds != nil && *durationSeconds > 0 && runtimeMinutes > 0 {
		shorter, longer := *durationSeconds, runtimeMinutes*60
		if shorter > longer {
			shorter, longer = longer, shorter
		}
		runtimeConflict = longer >= shorter*pinnedRuntimeRatio && longer-shorter >= pinnedRuntimeGap
	}
	if !yearConflict && !runtimeConflict {
		return nil
	}
	dated := "no"
	year := 0
	if profile.Year != nil {
		dated = "yes"
		year = *profile.Year
	}
	runtimeFlag := "no"
	localMinutes := 0
	if runtimeConflict {
		runtimeFlag = "yes"
	}
	if durationSeconds != nil {
		localMinutes = (*durationSeconds + 30) / 60
	}
	return storedFields("library.identification.pinnedTitle", map[string]any{
		"title": profile.Title, "dated": dated, "year": year,
		"runtime": runtimeFlag, "minutes": runtimeMinutes, "localMinutes": localMinutes,
	})
}

// localEpisodeCount counts distinct episode numbers in a directory. Two
// versions of the same title are told apart by how many episodes actually
// exist locally; a single file has no discriminating power.
func localEpisodeCount(dir string) *int {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	seen := map[int]bool{}
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if !scanVideoExts[strings.ToLower(filepath.Ext(name))] {
			continue
		}
		if strings.Contains(strings.ToLower(name), "sample") {
			continue
		}
		parsed := parseMediaFilename(name, 0)
		if parsed.Episode > 0 {
			seen[parsed.Episode] = true
		}
	}
	if len(seen) < 2 {
		return nil
	}
	count := len(seen)
	return &count
}

// chainResult is one identification verdict: an identity, or the reason the
// chain could not settle one (with the candidates a human should pick from).
type chainResult struct {
	TMDBID        int64
	Source        string
	Code          string
	Reason        string
	ReasonMessage map[string]any
	Candidates    []ResolveCandidate
	Evidence      *LocalEvidence
	Profile       *MediaProfile
}

// identifyFile runs the identification chain for one file. It never returns an
// error: a TMDB outage is a reported outcome (tmdb_unreachable), because a scan
// must keep ingesting files while the network is down.
func identifyFile(ctx context.Context, client *tmdb.Client, kind, root, filePath string, isDisc bool, setting scrapeconf.ScrapeSetting, nowYear int, durationSeconds *int) chainResult {
	language := scrapeconf.EffectiveLanguage(setting)
	nfo := entryNFO(kind, root, filePath, isDisc)
	if conflict := kindConflict(kind, root, filePath, nfo, isDisc); conflict != nil {
		return chainResult{
			Code: codeKindMismatch, Reason: textOf(conflict), ReasonMessage: conflict,
		}
	}
	var rejected map[string]any
	var declaredID int64
	var declaredSource string
	ids := pathTMDBIDs(root, filePath)
	if len(ids) > 1 {
		parts := make([]any, 0, len(ids))
		for _, id := range ids {
			parts = append(parts, strconv.FormatInt(id, 10))
		}
		rejected = storedFields("library.identification.conflictingIds", map[string]any{
			"ids": map[string]any{
				"message_list":  parts,
				"separator_key": "library.identification.idSeparator",
			},
		})
		if nfo != nil && nfo.TMDBID != nil {
			declaredID, declaredSource = *nfo.TMDBID, identityNFO
		}
	} else {
		declaredID, declaredSource = pinnedTMDBID(root, filePath, nfo)
	}

	evidences := evidenceCandidates(kind, root, filePath, isDisc, nowYear)
	var evidence *LocalEvidence
	if len(evidences) > 0 {
		evidence = evidences[0]
		evidence.DurationSeconds = durationSeconds
		if kind == "tv" {
			evidence.LocalEpisodes = localEpisodeCount(filepath.Dir(filePath))
		}
	}

	if declaredID > 0 {
		profile, err := fetchProfileCached(ctx, client, kind, declaredID, profileFetchOptions(setting))
		if err == nil {
			if mismatch := pinnedMismatch(profile, evidence, durationSeconds); mismatch == nil {
				return chainResult{TMDBID: declaredID, Source: declaredSource, Evidence: evidence, Profile: profile}
			} else {
				sourceKey := "NFO"
				if declaredSource == identityPathTag {
					sourceKey = textOf(storedFields("library.identification.sourcePath", nil))
				}
				rejected = storedFields("library.identification.rejectedId", map[string]any{
					"source": sourceKey, "id": declaredID, "detail": textOf(mismatch),
				})
			}
		}
		// A declared id that cannot be fetched degrades to name resolution, the
		// same way a stale id does in Python.
	}

	if evidence == nil {
		reason := storedFields("library.identification.unparsable", nil)
		if rejected != nil {
			reason = storedFields("library.identification.rejectedAndUnconfirmed", map[string]any{
				"pin": textOf(rejected), "reason": textOf(reason),
			})
		}
		return chainResult{Code: codeUnparsable, Reason: textOf(reason), ReasonMessage: reason}
	}

	outcome := ResolveIdentity(ctx, client, kind, evidence, language)
	if outcome.Reason == "library.identification.queryFailed" {
		return chainResult{
			Code: codeTMDBUnreachable, Reason: outcome.Reason,
			ReasonMessage: outcome.ReasonMessage, Evidence: evidence,
		}
	}
	if outcome.TMDBID > 0 {
		return chainResult{TMDBID: outcome.TMDBID, Source: identityResolved, Evidence: evidence}
	}
	// A release name can be unsearchable ("FormuIa.1.The.Movie") while its
	// entry directory still carries the title ("F1 2025 ..."). Only fall back
	// when the primary reading produced no candidates at all, so an ambiguous
	// filename is never silently overridden by a directory name.
	if len(outcome.Candidates) == 0 {
		for _, alt := range evidences[1:] {
			altOutcome := ResolveIdentity(ctx, client, kind, alt, language)
			if altOutcome.TMDBID > 0 {
				return chainResult{TMDBID: altOutcome.TMDBID, Source: identityResolved, Evidence: alt}
			}
		}
	}
	detail := ""
	if outcome.ReasonMessage != nil {
		detail = textOf(outcome.ReasonMessage)
	}
	code := codeNoMatch
	if len(outcome.Candidates) > 0 {
		code = codeAmbiguous
	}
	reason := storedFields("library.identification.unconfirmed", map[string]any{
		"title":    evidence.Title,
		"dated":    yesNo(evidence.Year != nil),
		"year":     intOrZero(evidence.Year),
		"detailed": yesNo(detail != ""),
		"detail":   detail,
	})
	if rejected != nil {
		reason = storedFields("library.identification.rejectedAndUnconfirmed", map[string]any{
			"pin": textOf(rejected), "reason": textOf(reason),
		})
	}
	return chainResult{
		Code: code, Reason: textOf(reason), ReasonMessage: reason,
		Candidates: outcome.Candidates, Evidence: evidence,
	}
}

// resolveUnit decides the (season, episode) a ledger row should carry. A
// recognized show whose season cannot be determined is reported as
// unit_unresolved rather than silently filed under season 0 (specials).
func resolveUnit(kind, filePath string, isDisc bool, evidence *LocalEvidence, knownSeasons []int) (int, int, bool) {
	if kind != "tv" || isDisc {
		return 0, 0, true
	}
	stem := strings.TrimSuffix(filePath, filepath.Ext(filePath))
	if nfo := ReadEpisodeMetadata(stem + ".nfo"); nfo != nil && nfo.Season != nil && nfo.Episode != nil && *nfo.Episode > 0 {
		return *nfo.Season, *nfo.Episode, true
	}
	season, episode := 0, 0
	if evidence != nil {
		season, episode = evidence.Season, evidence.Episode
	}
	if season == 0 {
		if fromDir := seasonFromPath(filepath.ToSlash(filepath.Dir(filePath))); fromDir > 0 {
			season = fromDir
		}
	}
	if season > 0 {
		return season, episode, true
	}
	if episode <= 0 {
		return 0, 0, true
	}
	// No season marker anywhere: a single-season show is unambiguous, a
	// multi-season show is not.
	regular := make([]int, 0, len(knownSeasons))
	for _, number := range knownSeasons {
		if number > 0 {
			regular = append(regular, number)
		}
	}
	if len(regular) == 1 {
		return regular[0], episode, true
	}
	return 0, 0, false
}

func yesNo(v bool) string {
	if v {
		return "yes"
	}
	return "no"
}

func intOrZero(v *int) int {
	if v == nil {
		return 0
	}
	return *v
}

// textOf renders a stored message reference in the source language, for
// messages that are themselves embedded into another message.
func textOf(fields map[string]any) string {
	if fields == nil {
		return ""
	}
	if text, ok := fields["message"].(string); ok {
		return text
	}
	return ""
}
