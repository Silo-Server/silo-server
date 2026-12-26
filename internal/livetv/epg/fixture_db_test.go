package epg

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// guideFixture is a live source with channels in a migrated database, the
// guide part over it, and a clock.
type guideFixture struct {
	t         *testing.T
	pool      *pgxpool.Pool
	store     *Store
	publisher *Publisher
	prefix    string
	sourceID  string
	importDir string
	now       time.Time
	changed   [][]string
}

func newGuideFixture(t *testing.T) *guideFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	return newGuideFixtureAt(t, dsn)
}

// newGuideFixtureAt is newGuideFixture in the database dsn names: one of
// the test's own (dbtest.Own) for a test whose assertions read every live
// channel of the database.
func newGuideFixtureAt(t *testing.T, dsn string) *guideFixture {
	t.Helper()
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	cipher, err := secret.New(bytes.Repeat([]byte{7}, secret.MinMasterKeyLen))
	if err != nil {
		t.Fatal(err)
	}
	f := &guideFixture{t: t, pool: pool, prefix: fmt.Sprintf("epg-%d-", time.Now().UnixNano()), importDir: t.TempDir(),
		now: time.Now().UTC().Truncate(time.Hour).Add(20 * time.Minute)}
	f.store = NewStore(pool, cipher)
	f.store.Now = func() time.Time { return f.now }
	f.publisher = NewPublisher(pool)
	f.publisher.Cipher = cipher
	f.publisher.Now = func() time.Time { return f.now }
	f.publisher.Changed = func(_ context.Context, ids []string) { f.changed = append(f.changed, ids) }
	f.sourceID = f.prefix + "source"
	f.exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, f.sourceID)
	t.Cleanup(func() {
		ctx := context.Background()
		_, _ = pool.Exec(ctx, `DELETE FROM tv_sources WHERE id = $1`, f.sourceID)
		_, _ = pool.Exec(ctx, `DELETE FROM tv_epg_sources WHERE starts_with(name, $1)`, f.prefix)
	})
	return f
}

func (f *guideFixture) exec(query string, args ...any) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(), query, args...); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
}

func (f *guideFixture) count(query string, args ...any) int {
	f.t.Helper()
	var n int
	if err := f.pool.QueryRow(context.Background(), query, args...).Scan(&n); err != nil {
		f.t.Fatalf("%s: %v", query, err)
	}
	return n
}

// channel adds a live channel to the fixture's source.
func (f *guideFixture) channel(name, guideID string) string {
	f.t.Helper()
	id := f.prefix + strings.ReplaceAll(strings.ToLower(name), " ", "-")
	f.exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, guide_id, source_name) VALUES ($1, $2, $1, $3, $4, $3)`,
		id, f.sourceID, name, guideID)
	return id
}

// guideSource adds a guide source reading file from the import directory.
func (f *guideFixture) guideSource(name, file string) livetv.GuideSource {
	f.t.Helper()
	full := f.prefix + name
	source, err := f.store.CreateGuideSource(context.Background(), livetv.GuideSourceEdit{Name: &full,
		Config: &livetv.GuideSourceConfig{Location: livetv.Location{File: file}}})
	if err != nil {
		f.t.Fatalf("create guide source: %v", err)
	}
	return source
}

func (f *guideFixture) writeDoc(file, doc string) {
	f.t.Helper()
	if err := os.WriteFile(filepath.Join(f.importDir, file), []byte(doc), 0o600); err != nil {
		f.t.Fatal(err)
	}
}

func (f *guideFixture) refresher() *Refresher {
	return &Refresher{Store: f.store, Publisher: f.publisher, Parser: &Parser{}, Reader: &Opener{ImportDir: f.importDir},
		Now: func() time.Time { return f.now }}
}

// stored is one row of a channel's timeline as a test reads it.
type stored struct {
	ID, Title, Origin string
	Start, End        time.Time
}

func (s stored) String() string {
	return fmt.Sprintf("%s %s %s-%s", s.Origin, s.Title, s.Start.Format("02 15:04"), s.End.Format("15:04"))
}

// rows reads a channel's rows that end after from, by start.
func (f *guideFixture) rows(channelID string, from time.Time) []stored {
	f.t.Helper()
	rows, err := f.pool.Query(context.Background(), `
		SELECT id, title, origin, start_at, end_at FROM tv_epg_programs WHERE channel_id = $1 AND end_at > $2 ORDER BY start_at`, channelID, from)
	if err != nil {
		f.t.Fatal(err)
	}
	defer rows.Close()
	var out []stored
	for rows.Next() {
		var s stored
		if err := rows.Scan(&s.ID, &s.Title, &s.Origin, &s.Start, &s.End); err != nil {
			f.t.Fatal(err)
		}
		s.Start, s.End = s.Start.UTC(), s.End.UTC()
		out = append(out, s)
	}
	if err := rows.Err(); err != nil {
		f.t.Fatal(err)
	}
	return out
}

// programs of one guide channel, as a publication is given them.
func programsOf(programs ...livetv.GuideProgram) func(yield func(livetv.GuideProgram) bool) {
	return func(yield func(livetv.GuideProgram) bool) {
		for _, p := range programs {
			if !yield(p) {
				return
			}
		}
	}
}

func keyed(key, title string, start time.Time, minutes int) livetv.GuideProgram {
	p := program(title, start, minutes)
	p.ChannelKey = key
	return p
}

// xmltvTime writes a time as a guide document does, at an offset.
func xmltvTime(t time.Time, offset string) string {
	zone := time.UTC
	if offset != "+0000" {
		parsed, _ := time.Parse("-0700", offset)
		zone = parsed.Location()
	}
	return t.In(zone).Format("20060102150405") + " " + offset
}

func mapped(f *guideFixture, channelID string) livetv.GuideMapping {
	f.t.Helper()
	channel, err := f.store.sourceChannel(context.Background(), f.pool, channelID, "")
	if err != nil {
		f.t.Fatal(err)
	}
	return channel.Guide
}
