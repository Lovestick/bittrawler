package bitmagnet

import (
	"context"
	"database/sql"
	"errors"
	"fmt"

	"github.com/lib/pq"

	"github.com/BitTrawler/bittrawler/internal/protocol"
)

// pagingIndex is the index the import pages by. bitmagnet indexes created_at on
// its own, which leaves Postgres re-reading every earlier row to find each page:
// on a 6.4 million torrent database the rate fell below 100 torrents a second.
// With the index each page is a seek, and the same database ran at about 1,600
// a second.
const pagingIndex = `CREATE INDEX IF NOT EXISTS bittrawler_import_paging_idx ON torrents (created_at, info_hash)`

// Postgres reads torrents from a bitmagnet database.
type Postgres struct {
	db *sql.DB
}

// OpenPostgres connects to a bitmagnet database, for example
// postgres://postgres:postgres@localhost:5432/bitmagnet?sslmode=disable.
func OpenPostgres(ctx context.Context, dsn string) (*Postgres, error) {
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}

	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("bitmagnet: connect: %w", err)
	}

	var exists bool
	if err := db.QueryRowContext(ctx, `SELECT to_regclass('torrents') IS NOT NULL`).Scan(&exists); err != nil {
		_ = db.Close()

		return nil, fmt.Errorf("bitmagnet: inspect database: %w", err)
	}

	if !exists {
		_ = db.Close()

		return nil, errors.New("bitmagnet: no torrents table; is this a bitmagnet database?")
	}

	return &Postgres{db: db}, nil
}

// Close closes the connection.
func (p *Postgres) Close() error {
	return p.db.Close()
}

// EnsurePagingIndex creates the index Page relies on. It is the only change the
// import makes to the bitmagnet database, and it takes a few minutes on a
// database of several million torrents.
func (p *Postgres) EnsurePagingIndex(ctx context.Context) error {
	if _, err := p.db.ExecContext(ctx, pagingIndex); err != nil {
		return fmt.Errorf("bitmagnet: create paging index: %w", err)
	}

	return nil
}

// Count returns the number of torrents.
func (p *Postgres) Count(ctx context.Context) (int, error) {
	var count int

	err := p.db.QueryRowContext(ctx, `SELECT count(*) FROM torrents`).Scan(&count)

	return count, err
}

// Page returns up to limit torrents after the cursor. Seeders and leechers are
// the highest any of bitmagnet's sources reported.
func (p *Postgres) Page(ctx context.Context, after Cursor, limit int) ([]Torrent, error) {
	rows, err := p.db.QueryContext(ctx, `
		SELECT t.info_hash, t.name, t.size, t.private, t.created_at, t.files_status::text,
		       coalesce(t.files_count, -1), coalesce(s.seeders, 0), coalesce(s.leechers, 0)
		FROM torrents t
		LEFT JOIN LATERAL (
			SELECT max(seeders) AS seeders, max(leechers) AS leechers
			FROM torrents_torrent_sources ts
			WHERE ts.info_hash = t.info_hash
		) s ON true
		WHERE (t.created_at, t.info_hash) > ($1, $2)
		ORDER BY t.created_at, t.info_hash
		LIMIT $3`, after.CreatedAt, after.InfoHash[:], limit)
	if err != nil {
		return nil, err
	}

	defer rows.Close()

	page := make([]Torrent, 0, limit)
	index := make(map[protocol.ID]int, limit)
	withFiles := make([][]byte, 0, limit)

	for rows.Next() {
		var (
			t      Torrent
			hash   []byte
			status string
		)

		if err := rows.Scan(&hash, &t.Name, &t.Size, &t.Private, &t.CreatedAt, &status,
			&t.FilesCount, &t.Seeders, &t.Leechers); err != nil {
			return nil, err
		}

		if len(hash) != len(t.InfoHash) {
			continue
		}

		copy(t.InfoHash[:], hash)
		t.FilesStatus = FilesStatus(status)

		if t.FilesStatus == FilesMulti || t.FilesStatus == FilesOverThreshold {
			index[t.InfoHash] = len(page)
			withFiles = append(withFiles, hash)
		}

		page = append(page, t)
	}

	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(withFiles) == 0 {
		return page, nil
	}

	if err := p.attachFiles(ctx, page, index, withFiles); err != nil {
		return nil, err
	}

	return page, nil
}

// attachFiles loads the file lists for one page in a single query.
func (p *Postgres) attachFiles(ctx context.Context, page []Torrent, index map[protocol.ID]int, hashes [][]byte) error {
	rows, err := p.db.QueryContext(ctx, `
		SELECT info_hash, path, size FROM torrent_files
		WHERE info_hash = ANY($1)
		ORDER BY info_hash, index`, pq.ByteaArray(hashes))
	if err != nil {
		return fmt.Errorf("read files: %w", err)
	}

	defer rows.Close()

	for rows.Next() {
		var (
			hash []byte
			file File
			id   protocol.ID
		)

		if err := rows.Scan(&hash, &file.Path, &file.Size); err != nil {
			return fmt.Errorf("read files: %w", err)
		}

		copy(id[:], hash)

		if i, ok := index[id]; ok {
			page[i].Files = append(page[i].Files, file)
		}
	}

	return rows.Err()
}
