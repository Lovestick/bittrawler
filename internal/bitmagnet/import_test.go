package bitmagnet

import (
	"bytes"
	"context"
	"fmt"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BitTrawler/bittrawler/internal/blocking"
	"github.com/BitTrawler/bittrawler/internal/classify"
	"github.com/BitTrawler/bittrawler/internal/protocol"
	"github.com/BitTrawler/bittrawler/internal/store"
)

// fakeSource serves torrents in the same (created_at, info_hash) order as the
// Postgres query, so paging and ties behave as they do against bitmagnet.
type fakeSource struct {
	torrents []Torrent
	pages    int
}

func newFakeSource(torrents ...Torrent) *fakeSource {
	sorted := append([]Torrent(nil), torrents...)
	sort.Slice(sorted, func(i, j int) bool {
		return less(sorted[i].CreatedAt, sorted[i].InfoHash, sorted[j].CreatedAt, sorted[j].InfoHash)
	})

	return &fakeSource{torrents: sorted}
}

func less(at1 time.Time, hash1 protocol.ID, at2 time.Time, hash2 protocol.ID) bool {
	if !at1.Equal(at2) {
		return at1.Before(at2)
	}

	return bytes.Compare(hash1[:], hash2[:]) < 0
}

func (f *fakeSource) Count(context.Context) (int, error) { return len(f.torrents), nil }

func (f *fakeSource) Page(_ context.Context, after Cursor, limit int) ([]Torrent, error) {
	f.pages++

	page := make([]Torrent, 0, limit)

	for _, t := range f.torrents {
		if len(page) == limit {
			break
		}

		if less(after.CreatedAt, after.InfoHash, t.CreatedAt, t.InfoHash) {
			page = append(page, t)
		}
	}

	return page, nil
}

type harness struct {
	torrents  *store.Store
	blocklist *blocking.Blocklist
}

func newHarness(t *testing.T) harness {
	t.Helper()

	dir := t.TempDir()

	torrents, err := store.Open(store.Config{Dir: dir})
	require.NoError(t, err)
	t.Cleanup(func() { _ = torrents.Close() })

	blocklist, err := blocking.Open(blocking.Config{Dir: dir})
	require.NoError(t, err)
	t.Cleanup(func() { _ = blocklist.Close() })

	return harness{torrents: torrents, blocklist: blocklist}
}

func (h harness) run(t *testing.T, source Source, classifier *classify.Classifier, opts Options) Progress {
	t.Helper()

	if classifier == nil {
		classifier = classify.New(classify.Config{})
	}

	if opts.Now == nil {
		opts.Now = func() time.Time { return now }
	}

	progress, err := Run(context.Background(), source, h.torrents, h.blocklist, classifier, opts, nil)
	require.NoError(t, err)
	require.True(t, progress.Done)

	return progress
}

func (h harness) stored(t *testing.T, hash protocol.ID) (store.Torrent, bool) {
	t.Helper()

	row, ok, err := h.torrents.Get(context.Background(), hash)
	require.NoError(t, err)

	return row, ok
}

func (h harness) blocked(t *testing.T, hash protocol.ID) bool {
	t.Helper()

	allowed, err := h.blocklist.Filter(context.Background(), []protocol.ID{hash})
	require.NoError(t, err)

	return len(allowed) == 0
}

var now = time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)

func id(n int) protocol.ID {
	var hash protocol.ID
	hash[0] = 0xbe
	hash[18] = byte(n >> 8)
	hash[19] = byte(n)

	return hash
}

func episode(n int, name string, at time.Time) Torrent {
	return Torrent{
		InfoHash:    id(n),
		Name:        name,
		Size:        1_500_000_000,
		CreatedAt:   at,
		FilesStatus: FilesMulti,
		FilesCount:  2,
		Files: []File{
			{Path: name + ".mkv", Size: 1_499_998_000},
			{Path: name + ".nfo", Size: 2_000},
		},
	}
}

func singleFile(n int, name string, size int64, at time.Time) Torrent {
	return Torrent{
		InfoHash:    id(n),
		Name:        name,
		Size:        size,
		CreatedAt:   at,
		FilesStatus: FilesSingle,
		FilesCount:  -1,
	}
}

// TestRunImportsWhatTheCrawlerWouldKeep covers each kind of bitmagnet torrent
// and checks the decision the crawler would have made for it.
func TestRunImportsWhatTheCrawlerWouldKeep(t *testing.T) {
	h := newHarness(t)
	found := now.AddDate(0, -1, 0)

	tv := episode(1, "Coastal.Bureau.S03E01.1080p.WEB-DL.x264-GRP", found)
	tv.Seeders, tv.Leechers = 321, 45

	movie := singleFile(2, "Quiet.Meridian.2023.1080p.BluRay.x265-GRP.mkv", 6_000_000_000, found)

	noInfo := singleFile(3, "Ember.Falls.2021.1080p.WEB-DL-GRP", 2_000_000_000, found)
	noInfo.FilesStatus = FilesNoInfo

	partial := Torrent{
		InfoHash: id(4), Name: "Photo.Archive.Collection.0042", Size: 100_000_000_000, CreatedAt: found,
		FilesStatus: FilesOverThreshold, FilesCount: 50_000,
		Files: []File{{Path: "img00001.jpg", Size: 2_000_000}, {Path: "img00002.jpg", Size: 2_000_000}},
	}

	private := singleFile(5, "Iron.Tides.2024.1080p.BluRay-PRIV.mkv", 4_000_000_000, found)
	private.Private = true

	old := singleFile(6, "Northbound.1999.720p.BluRay-OLD.mkv", 3_000_000_000, now.AddDate(-2, 0, 0))
	shortName := singleFile(7, "ab.mkv", 5_000_000_000, found)
	tiny := singleFile(8, "Tiny.Placeholder.File.txt", 200, found)

	deceptive := Torrent{
		InfoHash: id(9), Name: "Quiet.Meridian.2025.1080p.WEB-DL.x264-GRP", Size: 50_000_000, CreatedAt: found,
		FilesStatus: FilesMulti, FilesCount: 2,
		Files: []File{{Path: "setup.exe", Size: 49_999_900}, {Path: "readme.txt", Size: 100}},
	}

	progress := h.run(t, newFakeSource(tv, movie, noInfo, partial, private, old, shortName, tiny, deceptive),
		nil, Options{Apply: true, RetentionMonths: 12})

	assert.Equal(t, 9, progress.Total)
	assert.Equal(t, 9, progress.Read)
	assert.Equal(t, 4, progress.Imported)
	assert.Equal(t, 1, progress.Private)
	assert.Equal(t, 1, progress.TooOld)
	assert.Equal(t, map[string]int{"blocked": 2, "deceptive": 1}, progress.Rejected)
	assert.Equal(t, 3, progress.NewlyBlocked)
	assert.Equal(t, 1, progress.PartialFiles)
	assert.Equal(t, 1, progress.NoFiles)

	row, ok := h.stored(t, tv.InfoHash)
	require.True(t, ok)
	assert.Equal(t, classify.CategoryTVHD, row.Category)
	assert.Equal(t, []int{30001}, row.Episodes)
	assert.Equal(t, 2, row.FilesCount)
	assert.Equal(t, tv.Name+".mkv", row.PrimaryFile)
	assert.Equal(t, 321, row.Seeders)
	assert.Equal(t, 45, row.Leechers)
	assert.True(t, row.CreatedAt.Equal(found), "the row keeps the time bitmagnet found it")

	row, ok = h.stored(t, movie.InfoHash)
	require.True(t, ok)
	assert.Equal(t, 1, row.FilesCount)
	assert.Equal(t, movie.Name, row.PrimaryFile, "a single-file torrent's file is its name")

	row, ok = h.stored(t, noInfo.InfoHash)
	require.True(t, ok)
	assert.Equal(t, -1, row.FilesCount, "an unknown file list is stored as unknown")

	row, ok = h.stored(t, partial.InfoHash)
	require.True(t, ok)
	assert.Equal(t, 50_000, row.FilesCount, "the full count is kept when bitmagnet cut the list short")

	for _, skipped := range []Torrent{private, old, shortName, tiny, deceptive} {
		_, ok := h.stored(t, skipped.InfoHash)
		assert.Falsef(t, ok, "%s was imported", skipped.Name)
	}

	for _, rejected := range []Torrent{shortName, tiny, deceptive} {
		assert.Truef(t, h.blocked(t, rejected.InfoHash), "%s was not blocked", rejected.Name)
	}

	for _, kept := range []Torrent{private, old} {
		assert.Falsef(t, h.blocked(t, kept.InfoHash), "%s was blocked; it was only skipped", kept.Name)
	}
}

// TestRunDryRunWritesNothing checks that the default mode reports the same
// totals as a real import and changes neither the store nor the blocklist.
func TestRunDryRunWritesNothing(t *testing.T) {
	h := newHarness(t)
	found := now.AddDate(0, 0, -3)

	source := newFakeSource(
		episode(1, "Coastal.Bureau.S03E01.1080p.WEB-DL.x264-GRP", found),
		singleFile(2, "ab.mkv", 5_000_000_000, found),
	)

	progress := h.run(t, source, nil, Options{})

	assert.Equal(t, 1, progress.Imported)
	assert.Equal(t, 1, progress.NewlyBlocked)

	stats, err := h.torrents.Stats(context.Background())
	require.NoError(t, err)
	assert.Zero(t, stats.Rows)
	assert.False(t, h.blocked(t, id(2)))
}

// TestRunCanBeRepeated checks that a second import skips everything the first
// one wrote, including a torrent bitmagnet now dates to a different month: the
// store finds it in the shard it was first written to.
func TestRunCanBeRepeated(t *testing.T) {
	h := newHarness(t)

	first := episode(1, "Coastal.Bureau.S03E01.1080p.WEB-DL.x264-GRP", now.AddDate(0, -2, 0))
	h.run(t, newFakeSource(first, singleFile(2, "ab.mkv", 5_000_000_000, now)), nil, Options{Apply: true})

	moved := first
	moved.CreatedAt = now.AddDate(0, -5, 0)

	progress := h.run(t, newFakeSource(moved, singleFile(2, "ab.mkv", 5_000_000_000, now)), nil, Options{Apply: true})

	assert.Zero(t, progress.Imported)
	assert.Equal(t, 1, progress.Existing)
	assert.Equal(t, 1, progress.Blocked)
	assert.Zero(t, progress.NewlyBlocked)
}

// TestRunPagesThroughTies runs a small batch size over torrents that share a
// timestamp, as bitmagnet's bulk imports do, and checks that every torrent is
// read exactly once.
func TestRunPagesThroughTies(t *testing.T) {
	h := newHarness(t)
	at := now.AddDate(0, 0, -10)

	torrents := make([]Torrent, 0, 50)
	for n := 1; n <= 50; n++ {
		torrents = append(torrents, episode(n, fmt.Sprintf("Orbit.Station.S01E%02d.720p.HDTV.x264-TIE", n), at))
	}

	source := newFakeSource(torrents...)
	progress := h.run(t, source, nil, Options{Apply: true, BatchSize: 7})

	assert.Equal(t, 50, progress.Read)
	assert.Equal(t, 50, progress.Imported)
	assert.Equal(t, 9, source.pages, "eight full pages and one short one, then an empty one ends it")

	stats, err := h.torrents.Stats(context.Background())
	require.NoError(t, err)
	assert.Equal(t, 50, stats.Rows)
}

// TestRunStopsAtTheLimit checks that -limit counts torrents read, not imported.
func TestRunStopsAtTheLimit(t *testing.T) {
	h := newHarness(t)
	at := now.AddDate(0, 0, -1)

	torrents := make([]Torrent, 0, 20)
	for n := 1; n <= 20; n++ {
		torrents = append(torrents, episode(n, fmt.Sprintf("Silver.Creek.S02E%02d.1080p.WEB-DL-GRP", n), at))
	}

	progress := h.run(t, newFakeSource(torrents...), nil, Options{Apply: true, Limit: 12, BatchSize: 5})

	assert.Equal(t, 12, progress.Read)
	assert.Equal(t, 12, progress.Imported)
}

// TestRunUsesTheInstanceDropRules checks that the classifier's drop settings
// apply: a dropped torrent is skipped but not blocked, so turning the setting
// off later lets the crawler index it.
func TestRunUsesTheInstanceDropRules(t *testing.T) {
	h := newHarness(t)
	found := now.AddDate(0, 0, -1)

	cyrillic := singleFile(1, "Тихий.Дон.Сезон.1.Серия.1.1080p.mkv", 2_000_000_000, found)
	latin := singleFile(2, "Quiet.Meridian.2023.1080p.BluRay.x265-GRP.mkv", 6_000_000_000, found)

	progress := h.run(t, newFakeSource(cyrillic, latin),
		classify.New(classify.Config{DropScripts: []string{"cyrillic"}}), Options{Apply: true})

	assert.Equal(t, 1, progress.Imported)
	assert.Equal(t, map[string]int{classify.DropScript.String(): 1}, progress.Rejected)
	assert.False(t, h.blocked(t, cyrillic.InfoHash))

	_, ok := h.stored(t, cyrillic.InfoHash)
	assert.False(t, ok)
}

// TestWindowStart checks the retention cutoff against the store's own rule:
// the current month and the RetentionMonths-1 before it are kept.
func TestWindowStart(t *testing.T) {
	clock := func() time.Time { return now }

	assert.True(t, windowStart(Options{}).IsZero(), "no retention keeps everything")
	assert.Equal(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), windowStart(Options{RetentionMonths: 12, Now: clock}))
	assert.Equal(t, time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC), windowStart(Options{RetentionMonths: 1, Now: clock}))

	since := time.Date(2026, 6, 15, 0, 0, 0, 0, time.UTC)
	assert.Equal(t, since, windowStart(Options{RetentionMonths: 12, Since: since, Now: clock}), "the later bound wins")
	assert.Equal(t, time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
		windowStart(Options{RetentionMonths: 12, Since: time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC), Now: clock}))
}

// TestRunKeepsATorrentWithMissingFileRows checks that a multi-file torrent
// whose file rows are missing from bitmagnet is judged on its recorded size,
// not blocked as an empty torrent.
func TestRunKeepsATorrentWithMissingFileRows(t *testing.T) {
	h := newHarness(t)

	orphan := episode(1, "Silver.Creek.S01E01.1080p.WEB-DL-GRP", now.AddDate(0, 0, -1))
	orphan.Files = nil

	progress := h.run(t, newFakeSource(orphan), nil, Options{Apply: true})

	assert.Equal(t, 1, progress.Imported)
	assert.False(t, h.blocked(t, orphan.InfoHash))

	row, ok := h.stored(t, orphan.InfoHash)
	require.True(t, ok)
	assert.Equal(t, 2, row.FilesCount, "bitmagnet's recorded count is kept")
}
