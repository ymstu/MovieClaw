// Package bench runs the M0 SQLite driver benchmark against a seeded fixture.
package bench

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/db"
)

// Query is one benchmark workload item.
type Query struct {
	Name string
	SQL  string
	Args []any
}

// Result is the measured latency distribution for one query.
type Result struct {
	Name       string   `json:"name"`
	Iterations int      `json:"iterations"`
	Errors     int      `json:"errors"`
	P50Ms      float64  `json:"p50_ms"`
	P95Ms      float64  `json:"p95_ms"`
	MinMs      float64  `json:"min_ms"`
	MaxMs      float64  `json:"max_ms"`
	Plan       []string `json:"query_plan"`
}

// Report is the complete benchmark result.
type Report struct {
	Driver      string   `json:"driver"`
	Database    string   `json:"database"`
	Items       int64    `json:"items"`
	Files       int64    `json:"files"`
	Concurrency int      `json:"concurrency"`
	DurationMs  int64    `json:"duration_ms"`
	PeakRSSMB   float64  `json:"peak_rss_mb"`
	GOOS        string   `json:"goos"`
	GOARCH      string   `json:"goarch"`
	Results     []Result `json:"results"`
}

// SearchQueryTokens mirrors search_matching.query_tokens for the ASCII benchmark
// query "amber".
func SearchQueryTokens(query string) string {
	word := strings.ToLower(query)
	var tokens []string
	if len(word) == 1 {
		tokens = append(tokens, "g"+fmt.Sprintf("%x", []byte(word)))
	} else {
		seen := map[string]bool{}
		for i := 0; i+1 < len(word); i++ {
			tok := "g" + fmt.Sprintf("%x", []byte(word[i:i+2]))
			if !seen[tok] {
				seen[tok] = true
				tokens = append(tokens, tok)
			}
		}
	}
	sort.Strings(tokens)
	return strings.Join(tokens, " AND ")
}

// Queries returns the four representative hot-path queries.
func Queries() []Query {
	searchTokens := SearchQueryTokens("amber")
	return []Query{
		{
			Name: "home",
			SQL: `
SELECT lf.library_id, lf.media_item_id, mi.title, max(lf.created_at) AS added
FROM library_file lf
JOIN media_item mi ON mi.id = lf.media_item_id
WHERE lf.library_id IN (?, ?)
  AND lf.state = 'in_place'
  AND lf.unidentified_code IS NULL
  AND lf.media_item_id IS NOT NULL
GROUP BY lf.library_id, lf.media_item_id
ORDER BY added DESC, lf.media_item_id DESC
LIMIT 20`,
			Args: []any{1, 2},
		},
		{
			Name: "poster_wall",
			SQL: `
SELECT lf.media_item_id, mi.title
FROM library_file lf
JOIN media_item mi ON mi.id = lf.media_item_id
WHERE lf.library_id = ?
  AND lf.state = 'in_place'
  AND lf.unidentified_code IS NULL
  AND lf.media_item_id IS NOT NULL
GROUP BY lf.media_item_id
ORDER BY max(lf.created_at) DESC, lf.media_item_id DESC
LIMIT 60`,
			Args: []any{1},
		},
		{
			Name: "search",
			SQL: `
SELECT d.entity_id
FROM library_search_fts f
CROSS JOIN library_search_document d ON d.id = f.rowid
WHERE f.name_tokens MATCH ?
  AND d.entity_kind = 'media'
  AND d.index_version = 2
LIMIT 50`,
			Args: []any{searchTokens},
		},
		{
			Name: "jellyfin_items_count",
			SQL: `
SELECT count(*)
FROM media_item mi
JOIN (
  SELECT DISTINCT lf.media_item_id
  FROM library_file lf
  WHERE lf.library_id = ?
    AND lf.season_number = 0
    AND lf.episode_number = 0
    AND lf.state = 'in_place'
) x ON x.media_item_id = mi.id
WHERE mi.kind = ?`,
			Args: []any{1, "movie"},
		},
		{
			Name: "jellyfin_items_page",
			SQL: `
SELECT mi.id
FROM media_item mi
WHERE mi.kind = ?
  AND EXISTS (
    SELECT 1 FROM library_file lf
    WHERE lf.library_id = ?
      AND lf.media_item_id = mi.id
      AND lf.season_number = 0
      AND lf.episode_number = 0
      AND lf.state = 'in_place'
  )
ORDER BY mi.id ASC
LIMIT ? OFFSET ?`,
			Args: []any{"movie", 1, 100, 0},
		},
	}
}

// Run executes the queries concurrently for duration per query and collects
// latency percentiles and peak RSS.
func Run(ctx context.Context, database *db.DB, concurrency int, duration time.Duration) (Report, error) {
	if concurrency <= 0 {
		concurrency = 8
	}
	if duration <= 0 {
		duration = 3 * time.Second
	}
	var items, files int64
	if err := database.SQL.QueryRowContext(ctx, "SELECT count(*) FROM media_item").Scan(&items); err != nil {
		return Report{}, err
	}
	if err := database.SQL.QueryRowContext(ctx, "SELECT count(*) FROM library_file").Scan(&files); err != nil {
		return Report{}, err
	}
	if items == 0 {
		return Report{}, fmt.Errorf("database has no seeded media_item rows")
	}
	report := Report{
		Driver:      database.Driver,
		Database:    database.Path,
		Items:       items,
		Files:       files,
		Concurrency: concurrency,
		DurationMs:  duration.Milliseconds(),
		GOOS:        runtime.GOOS,
		GOARCH:      runtime.GOARCH,
	}
	for _, q := range Queries() {
		res, err := measureQuery(ctx, database.SQL, q, concurrency, duration)
		if err != nil {
			return Report{}, err
		}
		report.Results = append(report.Results, res)
	}
	report.PeakRSSMB = peakRSSMB()
	return report, nil
}

func measureQuery(ctx context.Context, sqlDB *sql.DB, q Query, concurrency int, duration time.Duration) (Result, error) {
	plan, err := queryPlan(ctx, sqlDB, q)
	if err != nil {
		return Result{}, fmt.Errorf("%s plan: %w", q.Name, err)
	}
	res := Result{Name: q.Name, Plan: plan}
	deadline := time.Now().Add(duration)
	var mu sync.Mutex
	var all []float64
	var errCount int
	var wg sync.WaitGroup
	for w := 0; w < concurrency; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			var local []float64
			localErrs := 0
			for time.Now().Before(deadline) {
				start := time.Now()
				rows, err := sqlDB.QueryContext(ctx, q.SQL, q.Args...)
				if err != nil {
					localErrs++
					continue
				}
				for rows.Next() {
				}
				if err := rows.Err(); err != nil {
					localErrs++
				}
				_ = rows.Close()
				local = append(local, float64(time.Since(start).Microseconds())/1000.0)
			}
			mu.Lock()
			all = append(all, local...)
			errCount += localErrs
			mu.Unlock()
		}()
	}
	wg.Wait()
	if len(all) == 0 {
		return res, fmt.Errorf("%s: no successful iterations", q.Name)
	}
	sort.Float64s(all)
	res.Iterations = len(all)
	res.Errors = errCount
	res.MinMs = all[0]
	res.MaxMs = all[len(all)-1]
	res.P50Ms = percentile(all, 0.50)
	res.P95Ms = percentile(all, 0.95)
	return res, nil
}

func percentile(sorted []float64, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	idx := int(float64(len(sorted)-1)*p + 0.5)
	if idx < 0 {
		idx = 0
	}
	if idx >= len(sorted) {
		idx = len(sorted) - 1
	}
	return sorted[idx]
}

func queryPlan(ctx context.Context, sqlDB *sql.DB, q Query) ([]string, error) {
	rows, err := sqlDB.QueryContext(ctx, "EXPLAIN QUERY PLAN "+q.SQL, q.Args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	cols, err := rows.Columns()
	if err != nil {
		return nil, err
	}
	var plan []string
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		detail := ""
		if len(vals) >= 4 {
			if b, ok := vals[3].([]byte); ok {
				detail = string(b)
			} else if s, ok := vals[3].(string); ok {
				detail = s
			}
		}
		if detail == "" {
			detail = fmt.Sprint(vals...)
		}
		plan = append(plan, detail)
	}
	return plan, rows.Err()
}

func peakRSSMB() float64 {
	var ru syscall.Rusage
	if err := syscall.Getrusage(syscall.RUSAGE_SELF, &ru); err != nil {
		return 0
	}
	raw := float64(ru.Maxrss)
	if runtime.GOOS == "darwin" {
		raw /= 1024 * 1024
	} else {
		raw /= 1024
	}
	return raw
}

// JSON renders a report as indented JSON.
func JSON(r Report) ([]byte, error) {
	return json.MarshalIndent(r, "", "  ")
}
