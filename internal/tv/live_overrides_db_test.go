package tv

import (
	"context"
	"os"
	"testing"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// TestLiveChannelEditsRecordOverridesDB pins what an administrator's edit of
// a live channel records for the next refresh to read: a changed name or
// number is an override, a number cleared to empty is one too, a value set
// back to the source's own is none, an edit of another field moves neither
// flag, and a scheduled channel never has one.
func TestLiveChannelEditsRecordOverridesDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	repo := NewRepository(pool).WithTx(tx)

	if _, err := tx.Exec(ctx, `INSERT INTO tv_sources (id, kind, name) VALUES ('ovr-src', 'playlist', 'Overrides')`); err != nil {
		t.Fatal(err)
	}
	// As a refresh leaves an imported channel: its own name and number are
	// the source's.
	if _, err := tx.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, number, name, source_number, source_name)
		VALUES ('ovr-live', 'ovr-src', 'num:5', '5', 'News', '5', 'News')`); err != nil {
		t.Fatal(err)
	}
	flags := func(id string) (name, number bool) {
		t.Helper()
		if err := tx.QueryRow(ctx, `SELECT name_overridden, number_overridden FROM tv_channels WHERE id = $1`, id).Scan(&name, &number); err != nil {
			t.Fatal(err)
		}
		return name, number
	}
	edit := func(id string, change func(*Channel)) Channel {
		t.Helper()
		channel, err := repo.GetChannel(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		change(&channel)
		if channel, err = repo.UpdateChannel(ctx, channel); err != nil {
			t.Fatal(err)
		}
		return channel
	}
	for _, step := range []struct {
		what               string
		change             func(*Channel)
		wantName, wantNumb bool
	}{
		{"an edit of another field", func(c *Channel) { c.Callsign, c.Enabled = "NWS", false }, false, false},
		{"the number cleared to empty", func(c *Channel) { c.Number = "" }, false, true},
		{"another field, with the number still cleared", func(c *Channel) { c.Tags = []string{"news"} }, false, true},
		{"the name changed", func(c *Channel) { c.Name = "World News" }, true, true},
		{"the number set back to the source's", func(c *Channel) { c.Number = "5" }, true, false},
		{"the name set back to the source's", func(c *Channel) { c.Name = "News" }, false, false},
		{"both changed at once", func(c *Channel) { c.Name, c.Number = "Local", "12" }, true, true},
	} {
		edit("ovr-live", step.change)
		if name, number := flags("ovr-live"); name != step.wantName || number != step.wantNumb {
			t.Fatalf("after %s: name overridden %t, number overridden %t; want %t, %t", step.what, name, number, step.wantName, step.wantNumb)
		}
	}
	scheduled, err := repo.CreateChannel(ctx, Channel{SourceID: ScheduledSourceID, Name: "Movies", Number: "900", Enabled: true, Present: true})
	if err != nil {
		t.Fatal(err)
	}
	edit(scheduled.ID, func(c *Channel) { c.Name, c.Number = "Films", "" })
	if name, number := flags(scheduled.ID); name || number {
		t.Fatalf("a scheduled channel's edit set a flag: name %t, number %t", name, number)
	}
}

// A source that infers no kinds, and a kind set on a channel, are read with
// the channel and decide what its programs are, and each moves the lineup
// revision, by which a viewer's guide is read again.
func TestProgramKindSettingsReachAChannelsProgramsDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	tx, err := pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tx.Rollback(context.Background()) })
	repo := NewRepository(pool).WithTx(tx)
	exec := func(sql string) {
		t.Helper()
		if _, err := tx.Exec(ctx, sql); err != nil {
			t.Fatal(err)
		}
	}
	exec(`INSERT INTO tv_sources (id, kind, name) VALUES ('kind-src', 'playlist', 'Kinds')`)
	exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name) VALUES ('kind-ch', 'kind-src', 'k', 'Harbor')`)
	episode := 6
	film := Program{Origin: ProgramOriginXMLTV, InferredKind: programkind.Movie}
	numbered := Program{Origin: ProgramOriginXMLTV, EpisodeNumber: &episode}
	seen := map[[revisionDigestBytes]byte]bool{}
	check := func(when string, wantFilm, wantNumbered programkind.Kind) Channel {
		t.Helper()
		channel, err := repo.GetChannel(ctx, "kind-ch")
		if err != nil {
			t.Fatal(err)
		}
		a, _ := film.Kind(channel)
		b, _ := numbered.Kind(channel)
		if a != wantFilm || b != wantNumbered {
			t.Errorf("%s: a film is %q and an episode %q; want %q and %q", when, a, b, wantFilm, wantNumbered)
		}
		if digest := channelDigest(&channel); seen[digest] {
			t.Errorf("%s: the channel's digest did not change", when)
		} else {
			seen[digest] = true
		}
		return channel
	}
	check("at first", programkind.Movie, programkind.Series)
	exec(`UPDATE tv_sources SET infer_program_kinds = false WHERE id = 'kind-src'`)
	channel := check("inferring turned off", "", "")
	channel.ProgramKind = programkind.Kids
	if _, err := repo.UpdateChannel(ctx, channel); err != nil {
		t.Fatal(err)
	}
	check("a kind set on the channel", programkind.Kids, programkind.Kids)
}
