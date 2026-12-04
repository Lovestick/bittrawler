// Package bitmagnet copies the torrents from a bitmagnet database into the
// store.
//
// Every torrent goes through the same decisions as one the crawler has just
// fetched: the banning checks, the blocklist and the classifier with the
// instance's drop rules. bitmagnet's file lists are used for that and then
// dropped, as the crawler drops the metadata it fetches. Rows keep the time
// bitmagnet found them, so they land in the shard for that month and do not
// appear in the RSS feed as new torrents. The TMDB lookup is skipped: a
// migration can carry millions of rows.
package bitmagnet

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/BitTrawler/bittrawler/internal/blocking"
	"github.com/BitTrawler/bittrawler/internal/classify"
	"github.com/BitTrawler/bittrawler/internal/protocol"
	"github.com/BitTrawler/bittrawler/internal/protocol/metainfo"
	"github.com/BitTrawler/bittrawler/internal/protocol/metainfo/banning"
	"github.com/BitTrawler/bittrawler/internal/store"
)

// DefaultBatchSize is how many torrents are read and written per batch.
const DefaultBatchSize = 2000

// FilesStatus is bitmagnet's record of how much of a torrent's file list it
// stored.
type FilesStatus string

const (
	// FilesSingle is a single-file torrent: bitmagnet stores no file rows and
	// the torrent name is the file.
	FilesSingle FilesStatus = "single"
	// FilesMulti is a multi-file torrent with its complete file list.
	FilesMulti FilesStatus = "multi"
	// FilesOverThreshold is a large torrent of which bitmagnet kept only the
	// first files; FilesCount still holds the full count.
	FilesOverThreshold FilesStatus = "over_threshold"
	// FilesNoInfo is a torrent whose file list bitmagnet never fetched.
	FilesNoInfo FilesStatus = "no_info"
)

// File is one entry of a stored file list. Path is relative to the torrent,
// with "/" between the parts.
type File struct {
	Path string
	Size int64
}

// Torrent is one bitmagnet torrent with what the import needs.
type Torrent struct {
	InfoHash    protocol.ID
	Name        string
	Size        int64
	Private     bool
	CreatedAt   time.Time
	FilesStatus FilesStatus
	// FilesCount is the full count bitmagnet recorded; -1 when it is unknown.
	FilesCount int
	Files      []File
	Seeders    int
	Leechers   int
}

// Cursor is the position after the last torrent read. The zero value starts at
// the beginning.
type Cursor struct {
	CreatedAt time.Time
	InfoHash  protocol.ID
}

// Source reads bitmagnet torrents in (created_at, info_hash) order.
type Source interface {
	// Count returns the number of torrents, for progress reporting.
	Count(ctx context.Context) (int, error)
	// Page returns up to limit torrents after the cursor, with their files.
	// An empty page means the end.
	Page(ctx context.Context, after Cursor, limit int) ([]Torrent, error)
}

// Options controls one import.
type Options struct {
	// Apply writes the rows and blocks the rejected infohashes. Without it the
	// import is a dry run that reports what it would do.
	Apply bool
	// Limit caps the number of bitmagnet torrents read; 0 reads them all.
	Limit int
	// BatchSize is the number of torrents per read and write; 0 uses
	// DefaultBatchSize.
	BatchSize int
	// RetentionMonths matches the store's retention: torrents found before the
	// oldest kept month are skipped, because the next retention pass would
	// delete them. 0 keeps everything.
	RetentionMonths int
	// Since skips torrents bitmagnet found before this time. Zero means no
	// limit beyond the retention.
	Since time.Time
	// Now is the clock for the retention window; nil means time.Now.
	Now func() time.Time
}

// Progress is a snapshot of an import.
type Progress struct {
	// Total is the number of bitmagnet torrents, for a progress bar. Zero when
	// the count could not be read.
	Total int
	Read  int
	// Imported counts the rows written, or that would be written in a dry run.
	Imported int
	// Existing counts torrents the store already holds.
	Existing int
	// TooOld counts torrents found before the retention window or Since.
	TooOld int
	// Private counts private torrents, which the DHT never indexes.
	Private int
	// Blocked counts torrents already on the blocklist.
	Blocked int
	// Rejected counts torrents by the reason they were not imported: a banning
	// check or a classifier drop.
	Rejected map[string]int
	// NewlyBlocked counts the infohashes added to the blocklist, or that would
	// be in a dry run.
	NewlyBlocked int
	// PartialFiles counts imported torrents classified from part of their file
	// list. NoFiles counts those classified from the name alone.
	PartialFiles int
	NoFiles      int
	ByCategory   map[int]int
	Done         bool
}

// Run imports the torrents from source, reporting progress after every batch.
// It streams the source, so a large bitmagnet database does not have to fit in
// memory, and it is safe to run again: rows the store already holds are
// skipped.
func Run(
	ctx context.Context,
	source Source,
	torrents *store.Store,
	blocklist *blocking.Blocklist,
	classifier *classify.Classifier,
	opts Options,
	report func(Progress),
) (Progress, error) {
	progress := Progress{Rejected: make(map[string]int), ByCategory: make(map[int]int)}

	if total, err := source.Count(ctx); err == nil {
		progress.Total = total
	}

	batchSize := opts.BatchSize
	if batchSize <= 0 {
		batchSize = DefaultBatchSize
	}

	cutoff := windowStart(opts)
	checker := banning.New()

	var cursor Cursor

	for opts.Limit == 0 || progress.Read < opts.Limit {
		limit := batchSize
		if opts.Limit > 0 && opts.Limit-progress.Read < limit {
			limit = opts.Limit - progress.Read
		}

		page, err := source.Page(ctx, cursor, limit)
		if err != nil {
			return progress, fmt.Errorf("bitmagnet: read torrents: %w", err)
		}

		if len(page) == 0 {
			break
		}

		last := page[len(page)-1]
		cursor = Cursor{CreatedAt: last.CreatedAt, InfoHash: last.InfoHash}

		if err := importPage(ctx, page, cutoff, checker, torrents, blocklist, classifier, opts.Apply, &progress); err != nil {
			return progress, err
		}

		if report != nil {
			report(progress)
		}
	}

	progress.Done = true

	if report != nil {
		report(progress)
	}

	return progress, nil
}

// windowStart is the earliest time a torrent can have and still be imported.
// The retention part mirrors store.DropExpired, which keeps the current month
// and the RetentionMonths-1 before it.
func windowStart(opts Options) time.Time {
	var start time.Time

	if opts.RetentionMonths > 0 {
		now := time.Now
		if opts.Now != nil {
			now = opts.Now
		}

		t := now().UTC()
		start = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC).AddDate(0, -(opts.RetentionMonths - 1), 0)
	}

	if opts.Since.After(start) {
		start = opts.Since
	}

	return start
}

func importPage(
	ctx context.Context,
	page []Torrent,
	cutoff time.Time,
	checker banning.Checker,
	torrents *store.Store,
	blocklist *blocking.Blocklist,
	classifier *classify.Classifier,
	apply bool,
	progress *Progress,
) error {
	progress.Read += len(page)

	hashes := make([]protocol.ID, len(page))
	for i, t := range page {
		hashes[i] = t.InfoHash
	}

	allowed, err := blocklist.Filter(ctx, hashes)
	if err != nil {
		return fmt.Errorf("bitmagnet: check blocklist: %w", err)
	}

	notBlocked := make(map[protocol.ID]bool, len(allowed))
	for _, hash := range allowed {
		notBlocked[hash] = true
	}

	candidates := make([]candidate, 0, len(page))
	toBlock := make([]protocol.ID, 0)

	for i := range page {
		t := &page[i]

		switch {
		case t.Private:
			progress.Private++

			continue
		case t.CreatedAt.Before(cutoff):
			progress.TooOld++

			continue
		case !notBlocked[t.InfoHash]:
			progress.Blocked++

			continue
		}

		info := infoOf(t)

		if err := checker.Check(info); err != nil {
			progress.Rejected[classify.DropBlocked.String()]++
			toBlock = append(toBlock, t.InfoHash)

			continue
		}

		files := classifierFiles(t)
		class := classifier.Classify(t.Name, files)

		switch class.Drop {
		case classify.DropBanned, classify.DropDeceptive:
			progress.Rejected[class.Drop.String()]++
			toBlock = append(toBlock, t.InfoHash)

			continue
		case classify.DropAdult, classify.DropScript:
			progress.Rejected[class.Drop.String()]++

			continue
		}

		candidates = append(candidates, candidate{
			row:     rowOf(t, files, class),
			partial: t.FilesStatus == FilesOverThreshold && t.FilesCount > len(files),
			noFiles: t.FilesStatus == FilesNoInfo,
		})
	}

	seen, err := torrents.SeenBatch(ctx, candidateHashes(candidates))
	if err != nil {
		return fmt.Errorf("bitmagnet: check existing torrents: %w", err)
	}

	fresh := make([]candidate, 0, len(candidates))

	for i, c := range candidates {
		if seen[i] {
			progress.Existing++

			continue
		}

		fresh = append(fresh, c)
	}

	if !apply {
		progress.NewlyBlocked += len(toBlock)

		for _, c := range fresh {
			countImported(progress, c)
		}

		return nil
	}

	if len(toBlock) > 0 {
		blocked, err := blocklist.Block(ctx, toBlock)
		if err != nil {
			return fmt.Errorf("bitmagnet: block rejected torrents: %w", err)
		}

		progress.NewlyBlocked += blocked
	}

	rows := make([]store.Row, len(fresh))
	for i, c := range fresh {
		rows[i] = c.row
	}

	inserted, err := torrents.PutBatch(ctx, rows)
	if err != nil {
		return fmt.Errorf("bitmagnet: write torrents (%d of %d written): %w", inserted, len(rows), err)
	}

	// PutBatch skips a row whose infohash arrives twice in one batch. bitmagnet
	// keys torrents by infohash, so this does not happen in practice, but the
	// totals still add up if it does.
	progress.Existing += len(rows) - inserted

	for _, c := range fresh[:inserted] {
		countImported(progress, c)
	}

	return nil
}

// candidate is a torrent that passed every check, with what the report needs
// to know about how it was classified.
type candidate struct {
	row     store.Row
	partial bool
	noFiles bool
}

func countImported(progress *Progress, c candidate) {
	progress.Imported++
	progress.ByCategory[c.row.Category]++

	if c.partial {
		progress.PartialFiles++
	}

	if c.noFiles {
		progress.NoFiles++
	}
}

// infoOf rebuilds the parts of the metadata the banning checks read. A
// single-file torrent has no file rows in bitmagnet; its name is the file. A
// torrent whose file rows are missing is checked the same way, on its name and
// recorded size, rather than as an empty torrent the size check would block.
func infoOf(t *Torrent) metainfo.Info {
	info := metainfo.Info{Name: t.Name}

	if (t.FilesStatus != FilesMulti && t.FilesStatus != FilesOverThreshold) || len(t.Files) == 0 {
		info.Length = t.Size

		return info
	}

	info.Files = make([]metainfo.FileInfo, 0, len(t.Files))

	for _, f := range t.Files {
		info.Files = append(info.Files, metainfo.FileInfo{
			Path:   strings.Split(f.Path, "/"),
			Length: f.Size,
		})
	}

	// A torrent cut off by bitmagnet's file threshold is checked on the files
	// it kept. That is the part the name and size checks need; the full list is
	// not available anywhere.
	return info
}

// classifierFiles is the classifier's input, built the way the crawler builds
// it from fetched metadata. A torrent bitmagnet has no file list for is
// classified by its name alone.
func classifierFiles(t *Torrent) []classify.File {
	switch t.FilesStatus {
	case FilesNoInfo:
		return nil
	case FilesSingle:
		return []classify.File{{Path: t.Name, Size: t.Size}}
	}

	files := make([]classify.File, 0, len(t.Files))
	for _, f := range t.Files {
		files = append(files, classify.File{Path: f.Path, Size: f.Size})
	}

	return files
}

func rowOf(t *Torrent, files []classify.File, class classify.Result) store.Row {
	filesCount := len(files)

	switch {
	case t.FilesStatus == FilesNoInfo:
		filesCount = -1
	case t.FilesCount > filesCount:
		filesCount = t.FilesCount
	}

	return store.Row{
		InfoHash:    t.InfoHash,
		Name:        t.Name,
		Size:        t.Size,
		CreatedAt:   t.CreatedAt,
		Category:    class.Category,
		Seasons:     class.Seasons,
		Episodes:    class.Episodes,
		AirDate:     class.AirDate,
		FilesCount:  filesCount,
		PrimaryFile: primaryFileOf(files),
		Seeders:     t.Seeders,
		Leechers:    t.Leechers,
	}
}

// primaryFileOf returns the largest file, as the crawler does. Ties keep the
// first file.
func primaryFileOf(files []classify.File) string {
	var (
		primary string
		size    int64 = -1
	)

	for _, f := range files {
		if f.Size > size {
			size, primary = f.Size, f.Path
		}
	}

	return primary
}

func candidateHashes(candidates []candidate) [][20]byte {
	hashes := make([][20]byte, len(candidates))
	for i, c := range candidates {
		hashes[i] = c.row.InfoHash
	}

	return hashes
}
