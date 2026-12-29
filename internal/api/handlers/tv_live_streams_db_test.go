package handlers

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/livetvfake"
)

// TestLiveStreamsNamesEachViewersOwnProfileDB: profile ids repeat across
// accounts (every account has a "default"), so the stream list names a
// viewer's profile by its account and id together, never by the id alone,
// and names the channel each watches.
func TestLiveStreamsNamesEachViewersOwnProfileDB(t *testing.T) {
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
	tag := fmt.Sprintf("livestreams-%d", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	account := func(name, profile string) int {
		t.Helper()
		var id int
		if err := pool.QueryRow(ctx, `INSERT INTO users(username, email, password_hash, role) VALUES ($1, $2, 'x', 'user') RETURNING id`,
			tag+name, tag+name+"@example.test").Scan(&id); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
		exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ('default', $1, $2)`, id, profile)
		return id
	}
	alice, bob := account("a", "Alice"), account("b", "Bob")
	source := tag + "-s"
	exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source) })
	exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, number) VALUES ($1, $2, 'k1', 'News One', '101')`, tag+"-c", source)

	viewer := func(id string, user int) livetv.Session {
		return livetv.Session{ID: id, ChannelID: tag + "-c", State: livetv.SessionReady,
			Viewer: livetv.Viewer{Scope: access.Scope{UserID: user, ProfileID: "default"}}}
	}
	list := &LiveStreams{
		Hub: func() livetv.Hub { return nil },
		Sessions: func() livetv.Sessions {
			return streamSessions{sessions: []livetv.Session{viewer("s1", alice), viewer("s2", bob)}}
		},
		Scratch: func() livetv.Scratch { return nil },
		DB:      pool,
	}
	_, viewers, _, err := list.Streams(ctx)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range viewers {
		got[v.ID] = v.ProfileName
		if v.ChannelName != "News One" || v.ChannelNumber != "101" {
			t.Errorf("viewer %s watches %q %q, want 101 News One", v.ID, v.ChannelNumber, v.ChannelName)
		}
	}
	if got["s1"] != "Alice" || got["s2"] != "Bob" {
		t.Errorf("profile names %v, want s1 Alice and s2 Bob", got)
	}
}

// liveLogosOf answers a fixed source logo for the channels it knows.
type liveLogosOf map[string]string

func (l liveLogosOf) Logos(_ context.Context, ids []string) (map[string]string, map[string]string) {
	out := map[string]string{}
	for _, id := range ids {
		if url, ok := l[id]; ok {
			out[id] = url
		}
	}
	return out, nil
}

// TestLiveStreamsGivesEachViewersChannelItsLogoDB: the stream list gives
// each viewer's channel its color and its logo as a viewer's channel list
// signs it: the one an administrator uploaded, else the one its source
// names; a channel with neither has no logo.
func TestLiveStreamsGivesEachViewersChannelItsLogoDB(t *testing.T) {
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
	tag := fmt.Sprintf("livelogos-%d", time.Now().UnixNano())
	exec := func(sql string, args ...any) {
		t.Helper()
		if _, err := pool.Exec(ctx, sql, args...); err != nil {
			t.Fatalf("%s: %v", sql, err)
		}
	}
	source := tag + "-s"
	exec(`INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source) })
	uploaded, sourced, bare := tag+"-u", tag+"-l", tag+"-n"
	exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, number, color, artwork_ref)
		VALUES ($1, $2, 'k1', 'News One', '101', 'teal', $3)`, uploaded, source, "tv-channel-images/"+uploaded+"/logo/original.abc.webp")
	exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, number) VALUES ($1, $2, 'k2', 'Sports', '102')`, sourced, source)
	exec(`INSERT INTO tv_channels (id, source_id, source_channel_id, name, number) VALUES ($1, $2, 'k3', 'Weather', '103')`, bare, source)

	var sessions []livetv.Session
	for _, channel := range []string{uploaded, sourced, bare} {
		sessions = append(sessions, livetv.Session{ID: channel, ChannelID: channel, State: livetv.SessionReady,
			Viewer: livetv.Viewer{Scope: access.Scope{UserID: 1, ProfileID: "default"}}})
	}
	list := &LiveStreams{
		Hub:       func() livetv.Hub { return nil },
		Sessions:  func() livetv.Sessions { return streamSessions{sessions: sessions} },
		Scratch:   func() livetv.Scratch { return nil },
		DB:        pool,
		Artwork:   keyEchoResolver{},
		LiveLogos: func() TVLiveLogos { return liveLogosOf{sourced: "signed-source-logo", uploaded: "not-this-one"} },
	}
	_, viewers, _, err := list.Streams(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := map[string][2]string{
		uploaded: {"teal", "resolved:tv-channel-images/" + uploaded + "/logo/w300.abc.webp"},
		sourced:  {"", "signed-source-logo"},
		bare:     {"", ""},
	}
	for _, v := range viewers {
		if got := [2]string{v.ChannelColor, v.ChannelLogoURL}; got != want[v.ID] {
			t.Errorf("%s: color and logo %q, want %q", v.ID, got, want[v.ID])
		}
	}
}

// TestAStoppedStreamIsAuditedDB: an administrator's stop ends the stream
// through the hub and leaves one row in the audit log naming the channel,
// its source and how many watched; a stream not running answers ErrNotFound
// and leaves none.
func TestAStoppedStreamIsAuditedDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	hub := livetvfake.NewHub(0, 0)
	tag := fmt.Sprintf("livestop-%d", time.Now().UnixNano())
	attached, err := hub.Join(context.Background(), livetv.JoinRequest{SessionID: tag + "-s1", ChannelID: tag + "-c", SourceID: tag + "-src", UserID: 1})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := hub.Join(context.Background(), livetv.JoinRequest{SessionID: tag + "-s2", ChannelID: tag + "-c", SourceID: tag + "-src", UserID: 1}); err != nil {
		t.Fatal(err)
	}
	list := &LiveStreams{Hub: func() livetv.Hub { return hub }, Sessions: func() livetv.Sessions { return nil },
		Scratch: func() livetv.Scratch { return nil }, DB: pool}
	r := httptest.NewRequest(http.MethodPost, "/api/v2/admin/tv/streams/"+attached.IngestID+"/stop", nil)
	lc := &auditmutation.LogContext{Request: r, Started: time.Now()}
	var ctx context.Context
	clientip.Middleware(clientip.NewResolver(nil))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		ctx = r.Context() //nolint:fatcontext // captures the one request context the middleware builds
	})).ServeHTTP(httptest.NewRecorder(), r)
	ctx = auditmutation.SetLogContext(ctx, lc)

	stopped, err := list.StopStream(ctx, attached.IngestID)
	if err != nil || stopped.ChannelID != tag+"-c" || stopped.Viewers != 2 {
		t.Fatalf("stop: %+v, %v", stopped, err)
	}
	if len(hub.Ingests()) != 0 || len(hub.Ended) != 2 {
		t.Fatalf("after the stop: ingests %+v, ended %v", hub.Ingests(), hub.Ended)
	}
	var changes string
	if err := pool.QueryRow(context.Background(), `SELECT changes::text FROM activity_log WHERE action = $1 AND target_id = $2`,
		auditmutation.ActionTVStreamStopped, tag+"-c").Scan(&changes); err != nil {
		t.Fatalf("the audit row: %v", err)
	}
	if !strings.Contains(changes, tag+"-src") || !strings.Contains(changes, `"viewers"`) || len(lc.Committed) != 1 {
		t.Fatalf("the audit row says %s; %d committed", changes, len(lc.Committed))
	}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM activity_log WHERE target_id = $1`, tag+"-c")
	})
	if _, err := list.StopStream(ctx, "no-such-ingest"); !errors.Is(err, livetv.ErrNotFound) {
		t.Fatalf("a stream not running: %v", err)
	}
	if len(lc.Committed) != 1 {
		t.Fatalf("%d rows committed after a stop of nothing", len(lc.Committed))
	}
}

// restingHub lists channels resting.
type restingHub struct {
	livetv.Hub
	resting []livetv.RestingChannel
}

func (h restingHub) Ingests() []livetv.IngestStatus                  { return nil }
func (h restingHub) Resting(context.Context) []livetv.RestingChannel { return h.resting }

// TestARemovedChannelIsNotListedRestingDB: a channel removed while it rests
// is not listed: the list names the channels that are still there.
func TestARemovedChannelIsNotListedRestingDB(t *testing.T) {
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
	tag := fmt.Sprintf("liverest-%d", time.Now().UnixNano())
	source := tag + "-s"
	if _, err := pool.Exec(ctx, `INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, source); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source) })
	if _, err := pool.Exec(ctx, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, number) VALUES ($1, $2, 'k1', 'Kept', '1')`,
		tag+"-kept", source); err != nil {
		t.Fatal(err)
	}
	hub := restingHub{resting: []livetv.RestingChannel{
		{ChannelID: tag + "-kept", SourceID: source, Reason: livetv.RestRepeatingClip},
		{ChannelID: tag + "-gone", SourceID: source, Reason: livetv.RestRepeatingClip},
	}}
	list := &LiveStreams{Hub: func() livetv.Hub { return hub }, Sessions: func() livetv.Sessions { return nil },
		Scratch: func() livetv.Scratch { return nil }, DB: pool}
	got := list.Resting(ctx)
	if len(got) != 1 || got[0].ChannelID != tag+"-kept" {
		t.Fatalf("resting %+v, want the kept channel alone", got)
	}
}

// slowStop is a hub whose stop takes a while, as one that waits for a feed
// to return does.
type slowStop struct {
	*livetvfake.Hub
}

func (h slowStop) StopIngest(ctx context.Context, ingestID string) (livetv.IngestStatus, error) {
	time.Sleep(200 * time.Millisecond) //nolint:forbidigo // stands in for a feed that takes a while to return
	return h.Hub.StopIngest(ctx, ingestID)
}

// TestTwoStopsOfOneStreamAreOneStopDB: two administrators stop a stream at
// once: one stop is made and recorded, the other finds nothing to stop.
func TestTwoStopsOfOneStreamAreOneStopDB(t *testing.T) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	pool, err := pgxpool.New(context.Background(), dsn)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(pool.Close)
	hub := livetvfake.NewHub(0, 0)
	tag := fmt.Sprintf("livestop2-%d", time.Now().UnixNano())
	attached, err := hub.Join(context.Background(), livetv.JoinRequest{SessionID: tag + "-s1", ChannelID: tag + "-c", SourceID: tag + "-src", UserID: 1})
	if err != nil {
		t.Fatal(err)
	}
	list := &LiveStreams{Hub: func() livetv.Hub { return slowStop{hub} }, Sessions: func() livetv.Sessions { return nil },
		Scratch: func() livetv.Scratch { return nil }, DB: pool}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM activity_log WHERE target_id = $1`, tag+"-c")
	})
	results := make(chan error, 2)
	for range 2 {
		go func() {
			r := httptest.NewRequest(http.MethodPost, "/api/v2/admin/tv/streams/"+attached.IngestID+"/stop", nil)
			lc := &auditmutation.LogContext{Request: r, Started: time.Now()}
			var ctx context.Context
			clientip.Middleware(clientip.NewResolver(nil))(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
				ctx = r.Context() //nolint:fatcontext // captures the one request context the middleware builds
			})).ServeHTTP(httptest.NewRecorder(), r)
			_, err := list.StopStream(auditmutation.SetLogContext(ctx, lc), attached.IngestID)
			results <- err
		}()
	}
	var stopped, notFound int
	for range 2 {
		switch err := <-results; {
		case err == nil:
			stopped++
		case errors.Is(err, livetv.ErrNotFound):
			notFound++
		default:
			t.Fatalf("a stop answered %v", err)
		}
	}
	var rows int
	if err := pool.QueryRow(context.Background(), `SELECT count(*) FROM activity_log WHERE action = $1 AND target_id = $2`,
		auditmutation.ActionTVStreamStopped, tag+"-c").Scan(&rows); err != nil {
		t.Fatal(err)
	}
	if stopped != 1 || notFound != 1 || rows != 1 {
		t.Fatalf("%d stopped, %d not found, %d audit rows; want one of each", stopped, notFound, rows)
	}
}
