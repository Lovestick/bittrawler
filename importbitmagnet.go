package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"time"

	"github.com/gofrs/flock"

	"github.com/BitTrawler/bittrawler/internal/bitmagnet"
	"github.com/BitTrawler/bittrawler/internal/blocking"
	"github.com/BitTrawler/bittrawler/internal/classify"
	"github.com/BitTrawler/bittrawler/internal/config"
	"github.com/BitTrawler/bittrawler/internal/store"
)

// runImportBitmagnet copies the torrents from a bitmagnet database into the
// store. It applies the instance's own drop and retention settings, so the
// result is what the crawler would have kept. A dry run is the default, and the
// import needs the running instance stopped.
func runImportBitmagnet(args []string) int {
	fs := flag.NewFlagSet("import-bitmagnet", flag.ContinueOnError)
	flags := addCommonFlags(fs)
	dsn := fs.String("dsn", os.Getenv("BITMAGNET_DSN"),
		"bitmagnet Postgres URL, e.g. postgres://postgres:postgres@bitmagnet-postgres:5432/bitmagnet?sslmode=disable (or set BITMAGNET_DSN)")
	apply := fs.Bool("apply", false, "write the torrents; without it this is a dry run")
	limit := fs.Int("limit", 0, "read at most this many bitmagnet torrents; 0 reads them all")
	since := fs.String("since", "", "only torrents bitmagnet found on or after this date (YYYY-MM-DD)")

	if ok, code := parseFlags(fs, args); !ok {
		return code
	}

	if *dsn == "" {
		fmt.Fprintln(os.Stderr, "bittrawler: -dsn is required: the bitmagnet Postgres URL")

		return 2
	}

	opts := bitmagnet.Options{Apply: *apply, Limit: *limit}

	if *since != "" {
		t, err := time.Parse(time.DateOnly, *since)
		if err != nil {
			fmt.Fprintf(os.Stderr, "bittrawler: -since: %v\n", err)

			return 2
		}

		opts.Since = t
	}

	ctx := context.Background()
	overrides := flags.overrides()
	dataDir := config.DataDirectory(overrides)

	if _, err := os.Stat(dataDir); err != nil {
		fmt.Fprintf(os.Stderr, "bittrawler: %s is not a data directory: %v\n", dataDir, err)

		return 1
	}

	lock := flock.New(filepath.Join(dataDir, ".lock"))

	locked, err := lock.TryLock()
	if err != nil {
		fmt.Fprintln(os.Stderr, "bittrawler:", err)

		return 1
	}

	if !locked {
		fmt.Fprintln(os.Stderr, "bittrawler: the data directory is in use; stop the running instance first")

		return 1
	}

	defer func() { _ = lock.Unlock() }()

	loaded, _, err := inspectConfig(ctx, overrides)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bittrawler:", err)

		return 1
	}

	opts.RetentionMonths = loaded.Config.Store.RetentionMonths

	source, err := bitmagnet.OpenPostgres(ctx, *dsn)
	if err != nil {
		fmt.Fprintln(os.Stderr, "bittrawler:", err)

		return 1
	}

	defer source.Close()

	torrents, err := store.Open(store.Config{Dir: dataDir})
	if err != nil {
		fmt.Fprintln(os.Stderr, "bittrawler:", err)

		return 1
	}

	defer torrents.Close()

	blocklist, err := blocking.Open(blocking.Config{Dir: dataDir})
	if err != nil {
		fmt.Fprintln(os.Stderr, "bittrawler:", err)

		return 1
	}

	defer blocklist.Close()

	if *apply {
		fmt.Println("Importing from bitmagnet.")
	} else {
		fmt.Println("Dry run: nothing will be written.")
	}

	printImportSettings(loaded.Config, opts)

	fmt.Fprintln(os.Stderr, "Preparing the bitmagnet database (the first run can take a few minutes)...")

	if err := source.EnsurePagingIndex(ctx); err != nil {
		fmt.Fprintln(os.Stderr, "bittrawler:", err)

		return 1
	}

	started := time.Now()
	lastReport := time.Time{}

	progress, err := bitmagnet.Run(ctx, source, torrents, blocklist, classify.New(classify.Config{
		DropAdult:   loaded.Config.Classify.DropAdult,
		DropScripts: loaded.Config.Classify.DropScripts,
	}), opts,
		func(p bitmagnet.Progress) {
			if p.Done || time.Since(lastReport) < 5*time.Second {
				return
			}

			lastReport = time.Now()
			rate := float64(p.Read) / time.Since(started).Seconds()
			fmt.Fprintf(os.Stderr, "read %d of %d, %d imported, %.0f a second\n", p.Read, p.Total, p.Imported, rate)
		})
	if err != nil {
		fmt.Fprintf(os.Stderr, "bittrawler: after %d torrents: %v\n", progress.Read, err)

		if *apply {
			fmt.Fprintln(os.Stderr, "bittrawler: the rows written so far are kept; running the import again continues where it stopped")
		}

		return 1
	}

	printImportReport(progress, *apply, time.Since(started))

	return 0
}

func printImportSettings(cfg config.Config, opts bitmagnet.Options) {
	if opts.RetentionMonths > 0 {
		fmt.Printf("Retention: %d months; older torrents are skipped.\n", opts.RetentionMonths)
	} else {
		fmt.Println("Retention: keep everything.")
	}

	fmt.Printf("Drop adult: %v. Drop scripts: %v.\n", cfg.Classify.DropAdult, cfg.Classify.DropScripts)
}

func printImportReport(p bitmagnet.Progress, applied bool, took time.Duration) {
	verb := "Would import"
	if applied {
		verb = "Imported"
	}

	fmt.Printf("\nRead %d bitmagnet torrents in %s.\n", p.Read, took.Round(time.Second))
	fmt.Printf("%s %d.\n", verb, p.Imported)
	fmt.Printf("Already indexed: %d. Older than retention: %d. Private: %d. Already blocked: %d.\n",
		p.Existing, p.TooOld, p.Private, p.Blocked)

	for _, reason := range sortedReasons(p.Rejected) {
		fmt.Printf("Rejected (%s): %d\n", reason, p.Rejected[reason])
	}

	if applied {
		fmt.Printf("Added to the blocklist: %d\n", p.NewlyBlocked)
	} else {
		fmt.Printf("Would add to the blocklist: %d\n", p.NewlyBlocked)
	}

	if p.PartialFiles > 0 || p.NoFiles > 0 {
		fmt.Printf("Classified from part of the file list: %d. From the name only: %d.\n", p.PartialFiles, p.NoFiles)
	}

	printCategories(p.ByCategory)

	if !applied {
		fmt.Println("\nDry run: nothing was written. Run again with -apply to import.")
	}
}

// printCategories lists the imported rows by category, biggest first.
func printCategories(byCategory map[int]int) {
	if len(byCategory) == 0 {
		return
	}

	categories := make([]int, 0, len(byCategory))
	for category := range byCategory {
		categories = append(categories, category)
	}

	sort.Slice(categories, func(i, j int) bool {
		if byCategory[categories[i]] != byCategory[categories[j]] {
			return byCategory[categories[i]] > byCategory[categories[j]]
		}

		return categories[i] < categories[j]
	})

	fmt.Println("By category:")

	for _, category := range categories {
		fmt.Printf("  %8d  %s\n", byCategory[category], classify.CategoryName(category))
	}
}

func sortedReasons(m map[string]int) []string {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	return keys
}
