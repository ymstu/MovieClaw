// Command seeddb generates the deterministic M0 SQLite fixture and data layout.
package main

import (
	"context"
	"flag"
	"fmt"
	"log"
	"os"
	"time"

	"github.com/movieclaw/movieclaw/server/internal/seed"
)

func main() {
	var opts seed.Options
	flag.StringVar(&opts.DataDir, "data-dir", "./data", "data directory for layout, .secret_key and default database")
	flag.StringVar(&opts.DBPath, "out", "", "optional explicit SQLite database output path (default <data-dir>/movieclaw.db)")
	flag.IntVar(&opts.Items, "items", seed.DefaultItems, "number of media items")
	flag.IntVar(&opts.Files, "files", seed.DefaultFiles, "number of library files")
	flag.StringVar(&opts.Profile, "profile", "default", "seed profile: default or acceptance")
	flag.Parse()

	start := time.Now()
	summary, err := seed.Generate(context.Background(), opts)
	if err != nil {
		log.Fatalf("seeddb: %v", err)
	}
	_, _ = fmt.Fprintf(os.Stdout,
		"seeded %s: items=%d (movie=%d tv=%d) files=%d (movie=%d tv=%d) search_docs=%d bytes=%d key=%s elapsed=%s\n",
		summary.DBPath, summary.Items, summary.MovieItems, summary.TVItems,
		summary.Files, summary.MovieFiles, summary.TVFiles, summary.SearchDocs,
		summary.TotalBytes, summary.SecretKey, time.Since(start).Round(time.Millisecond))
}
