package livehistory

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/sourcestore"
)

// historyFixture is an account with a profile, a playlist channel and two
// guide programs on it.
type historyFixture struct {
	pool                     *pgxpool.Pool
	userID                   int
	profile, channel, source string
	start                    time.Time
}

func newHistoryFixture(t *testing.T) *historyFixture {
	t.Helper()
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
	tag := fmt.Sprintf("livehistory-%d", time.Now().UnixNano())
	f := &historyFixture{pool: pool, profile: tag + "-p", source: tag + "-s", channel: tag + "-c",
		start: time.Now().Add(-time.Hour).UTC().Truncate(time.Second)}
	if err := pool.QueryRow(ctx, `INSERT INTO users(username, email, password_hash, role) VALUES ($1, $2, 'x', 'user') RETURNING id`,
		tag, tag+"@example.test").Scan(&f.userID); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, f.userID) })
	f.exec(t, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Den')`, f.profile, f.userID)
	f.exec(t, `INSERT INTO tv_sources (id, kind, name) VALUES ($1, 'playlist', $1)`, f.source)
	t.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, f.source) })
	f.exec(t, `INSERT INTO tv_channels (id, source_id, source_channel_id, name, number) VALUES ($1, $2, 'k1', 'News One', '101')`, f.channel, f.source)
	f.exec(t, `INSERT INTO tv_epg_programs (id, channel_id, start_at, end_at, title, origin) VALUES
		($2, $1, $4::timestamptz, $4::timestamptz + interval '30 minutes', 'Morning News', 'xmltv'),
		($3, $1, $4::timestamptz + interval '30 minutes', $4::timestamptz + interval '60 minutes', 'Weather', 'xmltv')`,
		f.channel, f.channel+"-a", f.channel+"-b", f.start)
	return f
}

func (f *historyFixture) exec(t *testing.T, sql string, args ...any) {
	t.Helper()
	if _, err := f.pool.Exec(context.Background(), sql, args...); err != nil {
		t.Fatalf("%s: %v", sql, err)
	}
}

const grant = "grant-secret-value"

// sessions are a watched session that spans both programs, paused five
// minutes, transcoded for an open group of pictures; a start refused at the
// source's limit; and a session copied for ten minutes until its source was
// lost.
func (f *historyFixture) sessions() (watched, refused, lost livetv.Session) {
	viewer := livetv.Viewer{Scope: access.Scope{UserID: f.userID, ProfileID: f.profile}, Client: livetv.ClientInfo{Name: "Silo Web", DevicePlatform: "web"}}
	watched = livetv.Session{ID: f.channel + "-w", Viewer: viewer, ChannelID: f.channel, CreatedAt: f.start, ReadyAt: f.start, Seen: true, EndedAt: f.start.Add(40 * time.Minute),
		State: livetv.SessionEnded, EndReason: livetv.EndStopped, MasterPath: livetv.MasterPath(grant),
		Watch: livetv.WatchLog{Programs: []livetv.ProgramSpan{{ProgramID: f.channel + "-a", From: f.start},
			{ProgramID: f.channel + "-b", From: f.start.Add(30 * time.Minute)}}, Paused: 5 * time.Minute},
		Playback: &livetv.PlaybackReport{
			Decision: livetv.Decision{Source: livetv.StreamInfo{VideoCodec: "h264", Width: 1280, Height: 720, Input: livetv.InputHLS},
				Plan: livetv.RenditionPlan{VideoCodec: "h264", AudioCodec: "aac", AudioChannels: 2},
				Reasons: []livetv.PlanReason{{Code: livetv.ReasonCopyUnsafe, Value: livetv.CopyUnsafeOpenGOP, Since: f.start},
					{Code: livetv.ReasonAudioProfile, Value: livetv.Unknown}}},
			Stats:  livetv.RenditionStats{Epochs: 3, OutputBitrate: 4_000_000},
			Health: livetv.IngestHealth{Redials: 2, OutageSeconds: 4.5},
		}}
	refused = livetv.Session{ID: f.channel + "-r", Viewer: viewer, ChannelID: f.channel, CreatedAt: f.start.Add(time.Minute),
		EndedAt: f.start.Add(time.Minute), State: livetv.SessionEnded, EndReason: livetv.EndRefused, Refusal: livetv.RefusedLimitSource,
		MasterPath: livetv.MasterPath(grant)}
	lost = livetv.Session{ID: f.channel + "-l", Viewer: viewer, ChannelID: f.channel, CreatedAt: f.start.Add(2 * time.Minute), ReadyAt: f.start.Add(2 * time.Minute), Seen: true,
		EndedAt: f.start.Add(12 * time.Minute), State: livetv.SessionEnded, EndReason: livetv.EndUpstreamLost,
		Playback: &livetv.PlaybackReport{Decision: livetv.Decision{Source: livetv.StreamInfo{VideoCodec: "h264"},
			Plan: livetv.RenditionPlan{VideoCopy: true, VideoCodec: "h264"}}}}
	return watched, refused, lost
}

// TestLiveHistoryKeepsWhatWasWatchedDB: an ended session becomes one row that
// names its channel and programs as they were, which outlives the channel's
// removal and the guide rows' replacement; a refused start is a failure with
// its refusal; the summary counts both; and no row holds the session's grant.
func TestLiveHistoryKeepsWhatWasWatchedDB(t *testing.T) {
	f := newHistoryFixture(t)
	ctx := context.Background()
	watched, refused, lost := f.sessions()
	r := New(f.pool, nil)
	r.Start(ctx)
	r.Record(watched)
	r.Record(refused)
	r.Record(refused) // a second end of one session changes nothing
	r.Record(lost)
	// A session of a profile deleted as it ended (its end told after the
	// delete) leaves no row.
	orphan := lost
	orphan.ID, orphan.Viewer.Scope.ProfileID = f.channel+"-o", "deleted-profile"
	r.Record(orphan)
	if err := r.Close(ctx); err != nil {
		t.Fatal(err)
	}
	// The channel goes, and its guide rows with it.
	f.exec(t, `DELETE FROM tv_channels WHERE id = $1`, f.channel)

	period := livetv.LiveHistoryQuery{From: f.start.Add(-time.Minute), To: f.start.Add(time.Hour), UserID: f.userID}
	rows, next, err := r.LiveHistoryPage(ctx, period)
	if err != nil || next != nil || len(rows) != 3 {
		t.Fatalf("page: %d rows, next %v, %v", len(rows), next, err)
	}
	checkRefusedRow(t, rows[1])
	checkWatchedRow(t, rows[2], f.start)
	if l := rows[0]; l.Outcome != OutcomeFailed || l.PlayMethod != "copy" || l.WatchedSeconds != 10*60 {
		t.Errorf("a session lost after ten minutes reads %+v", l)
	}

	sum, err := r.LiveInsights(ctx, livetv.LiveInsightsQuery{From: period.From, To: period.To, UserID: f.userID})
	if err != nil {
		t.Fatal(err)
	}
	// A session that played and then failed counts where it played as well
	// as among the failures: the channels' time adds up to the total.
	if sum.Sessions != 3 || sum.Failed != 2 || sum.WatchedSeconds != 45*60 || sum.Viewers != 1 ||
		len(sum.TopChannels) != 1 || sum.TopChannels[0].ChannelName != "News One" || sum.TopChannels[0].WatchedSeconds != 45*60 ||
		sum.TopChannels[0].Sessions != 2 || sum.Methods["transcode"] != 1 || sum.Methods["copy"] != 1 ||
		!maps.Equal(sum.Reasons, map[string]int{"copy_unsafe": 1, "audio_profile=unknown": 1}) ||
		sum.Failures[string(livetv.RefusedLimitSource)] != 1 || sum.Failures[string(livetv.EndUpstreamLost)] != 1 {
		t.Errorf("summary %+v", sum)
	}

	var text string
	if err := f.pool.QueryRow(ctx, `SELECT string_agg(row_to_json(h)::text, '') FROM tv_live_history h WHERE user_id = $1`, f.userID).Scan(&text); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(text, grant) {
		t.Error("a history row holds the session's grant")
	}

	// Read two at a time, with the page cut between two sessions that
	// started at once, each row comes once.
	f.exec(t, `UPDATE tv_live_history SET started_at = $2 WHERE session_id = $1`, refused.ID, watched.CreatedAt)
	period.Limit = 2
	var got []string
	for {
		rows, next, err := r.LiveHistoryPage(ctx, period)
		if err != nil {
			t.Fatal(err)
		}
		for _, row := range rows {
			got = append(got, row.SessionID)
		}
		if period.After = next; next == nil {
			break
		}
	}
	if want := []string{lost.ID, watched.ID, refused.ID}; !slices.Equal(got, want) {
		t.Errorf("read by pages %v, want %v", got, want)
	}
}

// Both viewers keep the two redials they saw. Ending the second session
// adds its stalls and watch time, but no more redials for the channel.
func TestChannelRedialsCountSharedReconnectsOnceDB(t *testing.T) {
	f := newHistoryFixture(t)
	ctx := t.Context()
	r := New(f.pool, nil)
	p := sourcestore.Performance{DB: f.pool}
	check := func(since time.Time, sessions, redials int) {
		t.Helper()
		channels, err := p.ChannelPerformance(ctx, since, 500)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range channels {
			if c.ChannelID == f.channel {
				if c.Sessions != sessions || c.Redials != redials || c.Stalls.Count != sessions {
					t.Errorf("got %d sessions, %d stalls and %d redials, want %d, %d and %d",
						c.Sessions, c.Stalls.Count, c.Redials, sessions, sessions, redials)
				}
				return
			}
		}
		t.Fatal("watched channel missing from performance")
	}
	first, _, _ := f.sessions()
	first.IngestID = "ingest-a"
	first.Playback = &livetv.PlaybackReport{IngestID: first.IngestID, Health: livetv.IngestHealth{Redials: 2}}
	first.Stalls = &livetv.Stalls{Count: 1, Time: time.Second}
	second := first
	other := newHistoryFixture(t)
	second.Viewer.Scope = access.Scope{UserID: other.userID, ProfileID: other.profile}
	second.ID = f.channel + "-second"
	second.CreatedAt = f.start.Add(time.Minute)
	second.ReadyAt = second.CreatedAt
	second.EndedAt = first.EndedAt.Add(time.Minute)
	if err := r.insert(ctx, RowOf(first)); err != nil {
		t.Fatal(err)
	}
	check(f.start, 1, 2)
	if err := r.insert(ctx, RowOf(second), RowOf(first)); err != nil { // retry the first write
		t.Fatal(err)
	}
	check(f.start, 2, 2)
	check(second.CreatedAt, 1, 2) // the first viewer has left the reporting window

	// The same two-redial total can cover only one of those redials, a
	// disjoint pair on the same ingest, or another ingest altogether.
	play := func(id, ingest string, joined int) livetv.LiveHistoryRow {
		s := first
		s.ID, s.IngestID, s.Watch.JoinRedials = f.channel+id, ingest, joined
		s.Playback = &livetv.PlaybackReport{IngestID: ingest, Health: livetv.IngestHealth{Redials: joined + 2}}
		return RowOf(s)
	}
	unwatched := play("-unwatched", first.IngestID, 3)
	unwatched.WatchedSeconds = 0
	if err := r.insert(ctx, play("-partial", first.IngestID, 1), play("-later", first.IngestID, 5),
		play("-other", "ingest-b", 0), unwatched); err != nil {
		t.Fatal(err)
	}
	check(f.start, 5, 7)
	check(second.CreatedAt, 1, 2)

	// Older writers kept no ingest or baseline. Their counts still add.
	if err := r.insert(ctx, play("-legacy1", "", 0), play("-legacy2", "", 0)); err != nil {
		t.Fatal(err)
	}
	check(f.start, 7, 11)
}

func checkRefusedRow(t *testing.T, row livetv.LiveHistoryRow) {
	t.Helper()
	if row.Outcome != OutcomeFailed || row.Refusal != string(livetv.RefusedLimitSource) || row.WatchedSeconds != 0 {
		t.Errorf("refused start reads %+v", row)
	}
}

func checkWatchedRow(t *testing.T, row livetv.LiveHistoryRow, start time.Time) {
	t.Helper()
	if row.ChannelName != "News One" || row.ChannelNumber != "101" || row.SourceKind != "playlist" || row.ProfileName != "Den" ||
		row.PlayMethod != "transcode" || row.Outcome != OutcomeWatched || row.WatchedSeconds != 35*60 || row.Client.Name != "Silo Web" {
		t.Errorf("watched session reads %+v", row)
	}
	p := row.Programs
	if len(p) != 2 || p[0].Title != "Morning News" || p[0].Seconds != 30*60 || p[1].Title != "Weather" || p[1].Seconds != 10*60 {
		t.Errorf("programs read %+v", p)
	}
	if len(row.Reasons) != 2 || row.Reasons[0].Value != livetv.CopyUnsafeOpenGOP || !row.Reasons[0].Since.Equal(start) {
		t.Errorf("reasons read %+v", row.Reasons)
	}
}

// TestLiveHistoryPagesAnAccountByItsOwnIndexDB: one account's history is read
// from its own index in the order the page wants, not by sorting or by
// walking every account's rows.
func TestLiveHistoryPagesAnAccountByItsOwnIndexDB(t *testing.T) {
	f := newHistoryFixture(t)
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	// Another account with many sessions in the period, so walking the
	// period's rows for this one would read all of theirs.
	if _, err := tx.Exec(ctx, `
		WITH other AS (INSERT INTO users(username, email, password_hash, role) VALUES ($1::text, $1::text || '@example.test', 'x', 'user') RETURNING id),
		profile AS (INSERT INTO user_profiles (id, user_id, name) SELECT 'default', id, 'Other' FROM other RETURNING user_id)
		INSERT INTO tv_live_history (session_id, user_id, profile_id, channel_id, started_at, ended_at, outcome)
		SELECT $1::text || g, other.id, 'default', 'c', $2::timestamptz + g * interval '1 second', $2::timestamptz + g * interval '1 second', 'watched'
		FROM other JOIN profile ON profile.user_id = other.id, generate_series(1, 2000) g`, f.profile+"-other", f.start); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `ANALYZE tv_live_history`); err != nil {
		t.Fatal(err)
	}
	rows, err := tx.Query(ctx, `EXPLAIN `+pageQuery+` AND user_id = $3 AND (started_at, session_id) < ($4, $5)
		ORDER BY started_at DESC, session_id DESC LIMIT 51`, f.start, f.start.Add(time.Hour), f.userID, f.start, "x")
	if err != nil {
		t.Fatal(err)
	}
	var plan []string
	for rows.Next() {
		var line string
		if err := rows.Scan(&line); err != nil {
			t.Fatal(err)
		}
		plan = append(plan, line)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	text := strings.Join(plan, "\n")
	if !strings.Contains(text, "tv_live_history_user_started_idx") || strings.Contains(text, "Sort") {
		t.Errorf("an account's page is planned as\n%s", text)
	}
}

// TestARowRacingItsProfilesDeleteIsNotKeptDB: a session that ends while its
// profile is being deleted (the delete's transaction has cleared the
// profile's rows and not yet committed) writes nothing once the delete
// commits: the row is not left behind for a profile that is gone.
func TestARowRacingItsProfilesDeleteIsNotKeptDB(t *testing.T) {
	f := newHistoryFixture(t)
	ctx := context.Background()
	tx, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, `DELETE FROM tv_live_history WHERE user_id = $1 AND profile_id = $2`, f.userID, f.profile); err != nil {
		t.Fatal(err)
	}
	if _, err := tx.Exec(ctx, `DELETE FROM user_profiles WHERE user_id = $1 AND id = $2`, f.userID, f.profile); err != nil {
		t.Fatal(err)
	}
	_, _, lost := f.sessions()
	r := New(f.pool, nil)
	inserted := make(chan error, 1)
	go func() { inserted <- r.insert(ctx, RowOf(lost)) }()
	// The insert either waits on the delete or has already written: commit
	// the delete once it had time to do either.
	select {
	case err := <-inserted:
		inserted <- err
	case <-time.After(300 * time.Millisecond):
	}
	if err := tx.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-inserted; err != nil {
		t.Errorf("the insert answered %v; a row whose profile is gone is not an error", err)
	}
	var n int
	if err := f.pool.QueryRow(ctx, `SELECT count(*) FROM tv_live_history WHERE user_id = $1 AND profile_id = $2`, f.userID, f.profile).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Errorf("%d history rows kept for the deleted profile", n)
	}
}

// A shared feed can end many sessions while the writer waits for its
// first connection. Even after that connection fails, shutdown drains
// the burst and keeps the channel names for every row.
func TestLiveHistoryRetriesASharedStreamBurstDB(t *testing.T) {
	f := newHistoryFixture(t)
	ctx := t.Context()
	cfg := f.pool.Config()
	first, release := make(chan struct{}), make(chan struct{})
	var delayed atomic.Bool
	cfg.BeforeConnect = func(ctx context.Context, _ *pgx.ConnConfig) error {
		if delayed.Swap(true) {
			return nil
		}
		close(first)
		select {
		case <-release:
			return errors.New("first connection unavailable")
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	r := New(pool, nil)
	r.Start(ctx)
	watched, _, _ := f.sessions()
	r.Record(watched)
	<-first
	const viewers = 1024
	for i := 1; i < viewers; i++ {
		watched.ID = fmt.Sprintf("%s-%d", f.channel, i)
		r.Record(watched)
	}
	close(release)
	if err := r.Close(ctx); err != nil {
		t.Fatal(err)
	}
	var rows, named int
	if err := f.pool.QueryRow(ctx, `SELECT count(*), count(*) FILTER (WHERE channel_name = 'News One')
		FROM tv_live_history WHERE user_id = $1`, f.userID).Scan(&rows, &named); err != nil {
		t.Fatal(err)
	}
	if rows != viewers || named != rows {
		t.Fatalf("recorded %d rows with %d channel names for %d viewers", rows, named, viewers)
	}
}
