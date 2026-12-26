package tv_test

import (
	"os"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// The unique indexes on a channel's key within its source, and on a guide
// channel's key within its guide source, take a key of the contract's
// longest length, and take the digest the contract puts in place of a
// longer one. The raw long key is refused, which is why the bound exists.
func TestLiveKeysFitTheirIndexesDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := t.Context()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	// Text the index cannot compress: a repeated letter would hide the limit.
	var noise string
	if err := pool.QueryRow(ctx, `SELECT string_agg(md5(i::text), '') FROM generate_series(1, 200) i`).Scan(&noise); err != nil {
		t.Fatal(err)
	}
	longest := "id:" + noise[:livetv.MaxKeyBytes-len("id:")]
	tooLong := "id:" + noise[:6000]
	insert := func(t *testing.T, channelKey, guideKey string) error {
		t.Helper()
		tx, err := pool.Begin(ctx)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = tx.Rollback(ctx) }()
		if _, err := tx.Exec(ctx, `INSERT INTO tv_sources (id, kind, name) VALUES ('keys-src', 'playlist', 'Keys')`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tv_epg_sources (id, name) VALUES ('keys-guide', 'Keys')`); err != nil {
			t.Fatal(err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name) VALUES ('keys-ch', 'keys-src', $1, 'Channel')`, channelKey); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO tv_epg_source_channels (epg_source_id, channel_key) VALUES ('keys-guide', $1)`, guideKey)
		return err
	}
	if len(longest) != livetv.MaxKeyBytes || livetv.BoundKey(longest) != longest {
		t.Fatalf("the longest key is %d bytes and BoundKey changed it: %t", len(longest), livetv.BoundKey(longest) != longest)
	}
	if err := insert(t, longest, strings.TrimPrefix(longest, "id:")+"xyz"); err != nil {
		t.Errorf("a key of the longest length: %v", err)
	}
	if err := insert(t, livetv.BoundKey(tooLong), livetv.BoundKey(noise)); err != nil {
		t.Errorf("the digest of a longer key: %v", err)
	}
	if err := insert(t, tooLong, "k"); err == nil {
		t.Error("the index took a 6,000-byte key: the bound is no longer what keeps a refresh from failing")
	}
}
