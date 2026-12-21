// Command bench measures the SQLite driver workloads against a seeded fixture.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/bench"
	"github.com/movieclaw/movieclaw/server/internal/db"
)

func main() {
	var dbPath string
	var concurrency int
	var duration time.Duration
	var asJSON bool
	flag.StringVar(&dbPath, "db", "./data/movieclaw.db", "seeded SQLite database path")
	flag.IntVar(&concurrency, "concurrency", 8, "concurrent workers")
	flag.DurationVar(&duration, "duration", 3*time.Second, "measurement duration per query")
	flag.BoolVar(&asJSON, "json", false, "emit JSON")
	flag.Parse()

	ctx := context.Background()
	database, err := db.Open(ctx, dbPath, 32)
	if err != nil {
		log.Fatalf("bench: %v", err)
	}
	defer func() { _ = database.Close() }()

	report, err := bench.Run(ctx, database, concurrency, duration)
	if err != nil {
		log.Fatalf("bench: %v", err)
	}
	if asJSON {
		out, err := bench.JSON(report)
		if err != nil {
			log.Fatalf("bench: %v", err)
		}
		fmt.Println(string(out))
		return
	}
	fmt.Printf("driver=%s db=%s items=%d files=%d concurrency=%d duration=%s peak_rss=%.1fMiB %s/%s\n",
		report.Driver, report.Database, report.Items, report.Files, report.Concurrency,
		time.Duration(report.DurationMs)*time.Millisecond, report.PeakRSSMB, report.GOOS, report.GOARCH)
	for _, r := range report.Results {
		fmt.Printf("\n[%s] iterations=%d errors=%d p50=%.2fms p95=%.2fms min=%.2fms max=%.2fms\n",
			r.Name, r.Iterations, r.Errors, r.P50Ms, r.P95Ms, r.MinMs, r.MaxMs)
		for _, line := range r.Plan {
			fmt.Printf("  plan: %s\n", line)
		}
	}
	_ = os.Stdout.Sync()
}
