package httpapi

import (
	"context"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/movieclaw/movieclaw/server/internal/library"
)

// benchLibrary builds a library with n already-identified files backed by the
// fake TMDB, so the benchmarks below measure re-scan/re-scrape work rather than
// fixture setup.
func benchLibrary(b *testing.B, n int) (*App, *fakeTMDB) {
	b.Helper()
	app := newBenchAcceptanceApp(b)
	upstream := newFakeTMDB(b)
	root := libraryFixture(b, app)
	for i := 0; i < n; i++ {
		upstream.addMovie(int64(900+i), fmt.Sprintf("Bench Movie %d", i), 2000+i)
		dir := filepath.Join(root, fmt.Sprintf("Bench Movie %d (%d) [tmdbid=%d]", i, 2000+i, 900+i))
		writeVideo(b, dir, fmt.Sprintf("Bench.Movie.%d.mkv", i))
	}
	if _, err := app.Library.RunScan(context.Background(), nil, 1); err != nil {
		b.Fatalf("initial scan: %v", err)
	}
	return app, upstream
}

// BenchmarkM2ScanOnly measures a re-scan of an already-identified library: walk,
// ledger upsert and identity review, without any scraping.
func BenchmarkM2ScanOnly(b *testing.B) {
	const files = 20
	app, _ := benchLibrary(b, files)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := app.Library.RunScan(ctx, nil, 1); err != nil {
			b.Fatalf("scan: %v", err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Milliseconds())/float64(b.N*files), "ms/file")
}

// BenchmarkM2ScrapeRefreshOnly measures one metadata refresh pass over an
// already-identified library: TMDB profile fetch, NFO absorb/mirror and artwork
// download for every item.
func BenchmarkM2ScrapeRefreshOnly(b *testing.B) {
	const files = 20
	app, _ := benchLibrary(b, files)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		targets, err := app.Library.LibraryRefreshTargets(ctx, 1)
		if err != nil {
			b.Fatalf("targets: %v", err)
		}
		b.StartTimer()
		if _, err := app.Library.RefreshLibraryMetadata(ctx, func() bool { return false }, targets,
			func(library.RefreshReport) {}); err != nil {
			b.Fatalf("refresh: %v", err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Milliseconds())/float64(b.N*files), "ms/file")
}

// BenchmarkM2ScanScrapeRefresh measures the whole chain a user waits on after
// adding an API key or dropping in a batch of new files: scan then refresh.
func BenchmarkM2ScanScrapeRefresh(b *testing.B) {
	const files = 20
	app, _ := benchLibrary(b, files)
	ctx := context.Background()
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		b.StopTimer()
		if _, err := app.Library.RunScan(ctx, nil, 1); err != nil {
			b.Fatalf("scan: %v", err)
		}
		targets, err := app.Library.LibraryRefreshTargets(ctx, 1)
		if err != nil {
			b.Fatalf("targets: %v", err)
		}
		b.StartTimer()
		if _, err := app.Library.RefreshLibraryMetadata(ctx, func() bool { return false }, targets,
			func(library.RefreshReport) {}); err != nil {
			b.Fatalf("refresh: %v", err)
		}
	}
	b.ReportMetric(float64(b.Elapsed().Milliseconds())/float64(b.N*files), "ms/file")
}
