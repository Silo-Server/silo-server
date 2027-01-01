package sourcestore

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/secret"
)

// hooks records what a store told viewers and handed the guide work.
type hooks struct{ told, handed []string }

func (f *storeFixture) hook(sourceID string) *hooks {
	h := &hooks{}
	f.store.ChannelsChanged = func(_ context.Context, ids []string) { h.told = append(h.told, ids...) }
	f.store.SourceChanged = func(_ context.Context, id string) {
		if id == sourceID {
			h.told = append(h.told, "source:"+id)
		}
	}
	f.store.TurnedOn = func(_ context.Context, id string, ids []string) {
		if id == sourceID {
			h.handed = append(h.handed, ids...)
		}
	}
	return h
}

func (f *storeFixture) idOf(sourceID, key string) string {
	f.t.Helper()
	var id string
	if err := f.pool.QueryRow(context.Background(), `SELECT id FROM tv_channels WHERE source_id = $1 AND source_channel_id = $2`,
		sourceID, "id:"+key).Scan(&id); err != nil {
		f.t.Fatal(err)
	}
	return id
}

// TestARefreshHandsItsNewChannelsToOnePathDB pins that the channels a
// refresh adds turned on get their guide work once: from the refresh's
// caller, not from TurnedOn as well. Following a group, which no
// refresh's path covers, is still handed to TurnedOn.
func TestARefreshHandsItsNewChannelsToOnePathDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("one-path")
	on, mode := true, livetv.NewChannelsOn
	src = f.edit(src, livetv.SourceEdit{Enabled: &on, NewChannels: &mode})
	f.apply(src, inGroups("News-1"))
	h := f.hook(src.ID)
	if _, _, err := f.store.ApplyLineupReturning(context.Background(), src.ID, src.ConfigGeneration, inGroups("News-1", "News-2"), false); err != nil {
		t.Fatal(err)
	}
	added := f.idOf(src.ID, "News-2")
	if !slices.Contains(h.told, added) {
		t.Fatalf("a channel added turned on: told %v; want it named", h.told)
	}
	if len(h.handed) != 0 {
		t.Fatalf("handed %v to TurnedOn as well: its guide work would run twice", h.handed)
	}
	off := livetv.NewChannelsOff
	src = f.edit(src, livetv.SourceEdit{NewChannels: &off})
	f.apply(src, inGroups("News-1", "News-2", "Sports-1"))
	mode = livetv.NewChannelsGroups
	followed := []string{"Sports"}
	src = f.edit(src, livetv.SourceEdit{NewChannels: &mode, FollowedGroups: &followed})
	if want := []string{f.idOf(src.ID, "Sports-1")}; !slices.Equal(h.handed, want) || src.TurnedOn != 1 {
		t.Fatalf("following a group handed %v and answered %d turned on, want %v and 1", h.handed, src.TurnedOn, want)
	}
}

// TestARefreshOfASourceThatIsOffTellsNoOneDB pins that a source that is off,
// in no lineup, costs viewers and the guide nothing when it is refreshed or
// a group of it is followed: no cue, no lineup read again and
// no guide refresh, though its new channels arrive turned on as the
// setting says, for the day it is turned on.
func TestARefreshOfASourceThatIsOffTellsNoOneDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("off-source")
	mode := livetv.NewChannelsOn
	src = f.edit(src, livetv.SourceEdit{NewChannels: &mode})
	h := f.hook(src.ID)
	_, applied, err := f.store.ApplyLineupReturning(context.Background(), src.ID, src.ConfigGeneration, inGroups("News-1", "Sports-1"), false)
	if err != nil {
		t.Fatal(err)
	}
	if got := switches(t, f, src.ID); !got["News-1"] || !got["Sports-1"] {
		t.Fatalf("switches %v: want the new channels on, as the setting says", got)
	}
	if !applied.SourceOff || len(h.told) != 0 || len(h.handed) != 0 {
		t.Fatalf("a refresh of a source that is off: source off %v, told %v, handed %v; want nothing told or handed",
			applied.SourceOff, h.told, h.handed)
	}
	off := livetv.NewChannelsOff
	src = f.edit(src, livetv.SourceEdit{NewChannels: &off})
	f.apply(src, inGroups("News-1", "Sports-1", "Kids-1"))
	h.told, h.handed = nil, nil
	groups, followed := livetv.NewChannelsGroups, []string{"Kids"}
	src = f.edit(src, livetv.SourceEdit{NewChannels: &groups, FollowedGroups: &followed})
	if !switches(t, f, src.ID)["Kids-1"] || len(h.told) != 0 || len(h.handed) != 0 {
		t.Fatalf("following a group of a source that is off: told %v, handed %v; want its channels on and nothing told or handed",
			h.told, h.handed)
	}
}

// statementCounter counts the statements of a pool whose text holds what.
type statementCounter struct {
	what string
	n    atomic.Int64
}

func (c *statementCounter) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	if strings.Contains(data.SQL, c.what) {
		c.n.Add(1)
	}
	return ctx
}

func (c *statementCounter) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}

// TestFollowingABigGroupTurnsAllOfItOnDB pins that following a group of
// more channels than one write turns on (lineupChunk) turns all of them on,
// lineupChunk a statement, and hands each to the guide work once.
func TestFollowingABigGroupTurnsAllOfItOnDB(t *testing.T) {
	f := newStoreFixture(t)
	writes := &statementCounter{what: "UPDATE tv_channels SET enabled = true"}
	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatal(err)
	}
	config.ConnConfig.Tracer = writes
	traced, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(traced.Close)
	cipher, err := secret.New([]byte(strings.Repeat("k", 32)))
	if err != nil {
		t.Fatal(err)
	}
	f.pool, f.store = traced, New(traced, cipher)
	src := f.playlist("big-group")
	on := true
	src = f.edit(src, livetv.SourceEdit{Enabled: &on})
	n := lineupChunk + lineupChunk/4
	keys := make([]string, n)
	for i := range keys {
		keys[i] = fmt.Sprintf("Big-%d", i)
	}
	f.apply(src, inGroups(keys...))
	h := f.hook(src.ID)
	mode, followed := livetv.NewChannelsGroups, []string{"Big"}
	src = f.edit(src, livetv.SourceEdit{NewChannels: &mode, FollowedGroups: &followed})
	slices.Sort(h.handed)
	if len(slices.Compact(h.handed)) != n {
		t.Fatalf("handed %d channels, want %d", len(h.handed), n)
	}
	if got := writes.n.Load(); got != 2 {
		t.Fatalf("%d statements turned %d channels on, want 2 of at most %d", got, n, lineupChunk)
	}
	for k, on := range switches(t, f, src.ID) {
		if !on {
			t.Fatalf("%s is off", k)
		}
	}
}

// TestFollowingAGroupOfAbsentChannelsTellsNoOneDB pins that following a
// group whose channels the source no longer lists turns them on, to come
// back on, and tells no viewer and hands no guide work: no lineup changes.
func TestFollowingAGroupOfAbsentChannelsTellsNoOneDB(t *testing.T) {
	f := newStoreFixture(t)
	src := f.playlist("absent-group")
	on := true
	src = f.edit(src, livetv.SourceEdit{Enabled: &on})
	f.apply(src, inGroups("Gone-1", "Gone-2", "Keep-1"))
	f.apply(src, inGroups("Keep-1"))
	h := f.hook(src.ID)
	mode, followed := livetv.NewChannelsGroups, []string{"Gone"}
	src = f.edit(src, livetv.SourceEdit{NewChannels: &mode, FollowedGroups: &followed})
	if len(h.told) != 0 || len(h.handed) != 0 {
		t.Fatalf("following a group of absent channels: told %v, handed %v; want no one told", h.told, h.handed)
	}
	got := switches(t, f, src.ID)
	if !got["Gone-1"] || !got["Gone-2"] || src.TurnedOn != 2 {
		t.Fatalf("switches %v, turned on %d; want both absent channels on", got, src.TurnedOn)
	}
}
