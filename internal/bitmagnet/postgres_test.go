package bitmagnet

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/BitTrawler/bittrawler/internal/protocol"
)

// postgresDSNEnv names a Postgres the tests may create a scratch schema in. The
// test is skipped without it, so `go test ./...` needs nothing installed.
const postgresDSNEnv = "BITTRAWLER_TEST_POSTGRES_DSN"

// bitmagnetSchema is the part of bitmagnet's schema the import reads, as its
// migrations leave it.
const bitmagnetSchema = `
CREATE TYPE files_status AS ENUM ('no_info', 'single', 'multi', 'over_threshold');
CREATE TABLE torrents (
	info_hash bytea PRIMARY KEY,
	name text NOT NULL,
	size bigint NOT NULL,
	private boolean NOT NULL,
	created_at timestamptz NOT NULL,
	updated_at timestamptz NOT NULL,
	files_status files_status NOT NULL,
	files_count integer
);
CREATE INDEX ON torrents (created_at);
CREATE TABLE torrent_files (
	info_hash bytea NOT NULL REFERENCES torrents ON DELETE CASCADE,
	index integer NOT NULL,
	path text NOT NULL,
	size bigint NOT NULL,
	PRIMARY KEY (info_hash, path)
);
CREATE TABLE torrents_torrent_sources (
	source text NOT NULL,
	info_hash bytea NOT NULL REFERENCES torrents ON DELETE CASCADE,
	seeders integer,
	leechers integer,
	PRIMARY KEY (source, info_hash)
);
`

func openTestPostgres(t *testing.T) (*Postgres, *sql.DB) {
	t.Helper()

	dsn := os.Getenv(postgresDSNEnv)
	if dsn == "" {
		t.Skipf("set %s to run the Postgres tests", postgresDSNEnv)
	}

	admin, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })

	schema := fmt.Sprintf("bittrawler_import_test_%d", time.Now().UnixNano())
	_, err = admin.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE") })

	// lib/pq passes unknown parameters to the server, so this scopes every
	// connection to the scratch schema.
	scoped := dsn + " search_path=" + schema

	db, err := sql.Open("postgres", scoped)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })

	_, err = db.Exec(bitmagnetSchema)
	require.NoError(t, err)

	source, err := OpenPostgres(context.Background(), scoped)
	require.NoError(t, err)
	t.Cleanup(func() { _ = source.Close() })

	return source, db
}

// TestPostgresPage reads a small bitmagnet database: page order with tied
// timestamps, file lists per status, and seeders from several sources.
func TestPostgresPage(t *testing.T) {
	source, db := openTestPostgres(t)
	ctx := context.Background()
	at := time.Date(2026, 11, 20, 10, 0, 0, 0, time.UTC)

	insert := func(n int, name string, created time.Time, status string, filesCount any) {
		hash := id(n)
		_, err := db.Exec(`INSERT INTO torrents VALUES ($1, $2, 3000000000, false, $3, $3, $4, $5)`,
			hash[:], name, created, status, filesCount)
		require.NoError(t, err)
	}

	insert(3, "Third.Show.S01E01.1080p.WEB-DL-GRP", at, "multi", 2)
	insert(1, "First.Movie.2024.1080p.BluRay-GRP.mkv", at, "single", nil)
	insert(2, "Second.Release.2025.WEB-DL-GRP", at.Add(-time.Hour), "no_info", nil)
	insert(4, "Huge.Collection.2026", at.Add(time.Hour), "over_threshold", 9000)

	for _, f := range []struct {
		n     int
		index int
		path  string
		size  int64
	}{
		{3, 1, "Third.Show.S01E01.nfo", 2000},
		{3, 0, "Third.Show.S01E01.1080p.mkv", 2999998000},
		{4, 0, "part/001.bin", 1000000},
	} {
		hash := id(f.n)
		_, err := db.Exec(`INSERT INTO torrent_files VALUES ($1, $2, $3, $4)`, hash[:], f.index, f.path, f.size)
		require.NoError(t, err)
	}

	for _, s := range []struct {
		source            string
		seeders, leechers int
	}{{"dht", 7, 1}, {"rarbg", 321, 45}} {
		hash := id(3)
		_, err := db.Exec(`INSERT INTO torrents_torrent_sources VALUES ($1, $2, $3, $4)`, s.source, hash[:], s.seeders, s.leechers)
		require.NoError(t, err)
	}

	require.NoError(t, source.EnsurePagingIndex(ctx))
	require.NoError(t, source.EnsurePagingIndex(ctx), "creating the index twice is harmless")

	count, err := source.Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 4, count)

	first, err := source.Page(ctx, Cursor{}, 3)
	require.NoError(t, err)
	require.Len(t, first, 3)

	assert.Equal(t, []protocol.ID{id(2), id(1), id(3)}, hashesOf(first), "ordered by time, then infohash")

	assert.Equal(t, FilesNoInfo, first[0].FilesStatus)
	assert.Equal(t, -1, first[0].FilesCount)
	assert.Empty(t, first[0].Files)

	assert.Equal(t, FilesSingle, first[1].FilesStatus)
	assert.Empty(t, first[1].Files, "bitmagnet stores no file rows for a single-file torrent")

	assert.Equal(t, []File{
		{Path: "Third.Show.S01E01.1080p.mkv", Size: 2999998000},
		{Path: "Third.Show.S01E01.nfo", Size: 2000},
	}, first[2].Files, "files in bitmagnet's index order")
	assert.Equal(t, 321, first[2].Seeders)
	assert.Equal(t, 45, first[2].Leechers)
	assert.True(t, first[2].CreatedAt.Equal(at))

	last := first[len(first)-1]
	second, err := source.Page(ctx, Cursor{CreatedAt: last.CreatedAt, InfoHash: last.InfoHash}, 3)
	require.NoError(t, err)
	require.Len(t, second, 1)
	assert.Equal(t, id(4), second[0].InfoHash)
	assert.Equal(t, FilesOverThreshold, second[0].FilesStatus)
	assert.Equal(t, 9000, second[0].FilesCount)
	assert.Len(t, second[0].Files, 1)

	end, err := source.Page(ctx, Cursor{CreatedAt: second[0].CreatedAt, InfoHash: second[0].InfoHash}, 3)
	require.NoError(t, err)
	assert.Empty(t, end)
}

// TestOpenPostgresRejectsOtherDatabases checks that pointing the import at a
// database without bitmagnet's tables fails before anything is read.
func TestOpenPostgresRejectsOtherDatabases(t *testing.T) {
	dsn := os.Getenv(postgresDSNEnv)
	if dsn == "" {
		t.Skipf("set %s to run the Postgres tests", postgresDSNEnv)
	}

	admin, err := sql.Open("postgres", dsn)
	require.NoError(t, err)
	t.Cleanup(func() { _ = admin.Close() })

	schema := fmt.Sprintf("bittrawler_import_empty_%d", time.Now().UnixNano())
	_, err = admin.Exec("CREATE SCHEMA " + schema)
	require.NoError(t, err)
	t.Cleanup(func() { _, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE") })

	_, err = OpenPostgres(context.Background(), dsn+" search_path="+schema)
	assert.ErrorContains(t, err, "is this a bitmagnet database")
}

func hashesOf(torrents []Torrent) []protocol.ID {
	hashes := make([]protocol.ID, len(torrents))
	for i, t := range torrents {
		hashes[i] = t.InfoHash
	}

	return hashes
}
