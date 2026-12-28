package tv

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
)

// liveFixture is a projection fixture with a live source whose channels are
// offered.
type liveFixture struct {
	*projectionFixture
	sourceID string
}

func newLiveFixture(t *testing.T, offered bool) *liveFixture {
	t.Helper()
	return newLiveFixtureOn(t, newProjectionFixture(t), offered)
}

// newLiveFixtureOn is newLiveFixture on a projection fixture of the
// caller's.
func newLiveFixtureOn(t *testing.T, projection *projectionFixture, offered bool) *liveFixture {
	t.Helper()
	f := &liveFixture{projectionFixture: projection}
	source, err := f.repo.CreateSource(context.Background(), Source{Kind: SourceKindPlaylist, Name: f.prefix + "playlist", Enabled: true})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source.ID) })
	f.sourceID = source.ID
	t.Cleanup(SetLiveChannelsOffered(func(context.Context) bool { return offered }))
	forgetLiveAnswers()
	return f
}

func forgetLiveAnswers() {
	liveAnswers.mu.Lock()
	clear(liveAnswers.entries)
	liveAnswers.mu.Unlock()
}

func (f *liveFixture) addLive(t *testing.T, name, rating string) string {
	t.Helper()
	channel, err := f.repo.CreateChannel(context.Background(), Channel{SourceID: f.sourceID, SourceChannelID: f.prefix + name,
		Name: name, Enabled: true, Present: true, ContentRating: rating})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	return channel.ID
}

// onAir puts a program of origin on channelID from an hour ago to an hour
// from now.
func (f *liveFixture) onAir(t *testing.T, channelID string, origin ProgramOrigin, rating string) Program {
	t.Helper()
	now := time.Now().UTC()
	program, err := f.repo.CreateProgram(context.Background(), Program{ChannelID: channelID, StartAt: now.Add(-time.Hour),
		EndAt: now.Add(time.Hour), Title: "on air", Rating: rating, Origin: origin})
	if err != nil {
		t.Fatalf("create program: %v", err)
	}
	return program
}

func (f *liveFixture) access(scope access.Scope, channelID string) (LiveAccess, error) {
	forgetLiveAnswers()
	return f.projector.LiveAccess(context.Background(), scope, channelID, time.Now(), 30*time.Minute)
}

func restricted(scope access.Scope, ceiling string, unrated bool) access.Scope {
	scope.MaxContentRating, scope.AllowUnratedContent = ceiling, unrated
	return scope
}

// TestLiveChannelsFollowTheSwitchDB: while live channels are not offered,
// no lineup lists one and access answers not found; once they are, both
// have them. A lineup of scheduled channels is the same either way.
func TestLiveChannelsFollowTheSwitchDB(t *testing.T) {
	for _, offered := range []bool{false, true} {
		f := newLiveFixture(t, offered)
		live := f.addLive(t, "Antenna", "")
		adult := f.addProfile(t, "adult", false)
		listed, _, err := f.projector.VisibleChannels(context.Background(), adult, ChannelQuery{})
		if err != nil {
			t.Fatal(err)
		}
		ids := f.own(listed, live, f.channelID)
		_, accessErr := f.access(adult, live)
		want := []string{f.channelID}
		if offered {
			want = []string{f.channelID, live}
			slices.Sort(want)
		}
		if !slices.Equal(ids, want) || offered != (accessErr == nil) {
			t.Errorf("offered %v: listed %v, access %v; want %v listed", offered, ids, accessErr, want)
		}
	}
}

// TestLiveAccessRatingRuleDB pins how a profile whose access depends on
// what is on air is admitted to a live channel: the program's rating when
// the guide has a rated one, the channel's otherwise, the unrated rule for a
// channel with neither; never refused for want of a guide row; and a
// channel whose own rating is above the ceiling is not the profile's at all.
func TestLiveAccessRatingRuleDB(t *testing.T) {
	f := newLiveFixture(t, true)
	adult := f.addProfile(t, "adult", false)
	limited := restricted(f.addProfile(t, "limited", false), "PG-13", false)
	lenient := restricted(limited, "PG-13", true)
	rated := f.addLive(t, "Rated, no guide", "PG")
	unrated := f.addLive(t, "Unrated, no guide", "")
	tooOld := f.addLive(t, "Rated above", "R")
	mature := f.addLive(t, "Mature program", "PG")
	f.onAir(t, mature, ProgramOriginXMLTV, "R")
	gentle := f.addLive(t, "Gentle program", "")
	program := f.onAir(t, gentle, ProgramOriginXMLTV, "G")
	placeholder := f.addLive(t, "Placeholder", "PG")
	f.onAir(t, placeholder, ProgramOriginPlaceholder, "")
	unratedProgram := f.addLive(t, "Unrated program", "PG")
	f.onAir(t, unratedProgram, ProgramOriginXMLTV, "")

	for _, c := range []struct {
		name    string
		scope   access.Scope
		channel string
		admit   bool
	}{
		{"a rated channel with no guide rows", limited, rated, true},
		{"an unrated channel with no guide rows", limited, unrated, false},
		{"an unrated channel where unrated titles are allowed", lenient, unrated, false},
		{"a channel rated above the ceiling", lenient, tooOld, false},
		{"a program rated above the ceiling", limited, mature, false},
		{"a program rated under the ceiling on an unrated channel", limited, gentle, true},
		{"a placeholder on a rated channel", limited, placeholder, true},
		{"an unrated program on a rated channel", limited, unratedProgram, true},
		{"a profile without limits", adult, mature, true},
	} {
		answer, err := f.access(c.scope, c.channel)
		if c.admit != (err == nil) || (err != nil && !errors.Is(err, ErrNotFound)) {
			t.Errorf("%s: %+v, %v; want admitted %v", c.name, answer, err, c.admit)
		}
	}
	// The guide and tune agree with a session on what is on air: the slot a
	// limited profile may start is one tune answers with a program.
	for _, channel := range []string{unratedProgram, mature} {
		tune, err := f.projector.CanTune(context.Background(), limited, channel, time.Now())
		_, accessErr := f.access(limited, channel)
		if err != nil || (tune.Program != nil) != (accessErr == nil) {
			t.Errorf("channel %s: tune program %v (%v), access %v; want them to agree", channel, tune.Program != nil, err, accessErr)
		}
	}
	answer, err := f.access(limited, gentle)
	if err != nil || answer.ProgramID != program.ID || answer.Timeshift != 0 || answer.SourceID != f.sourceID {
		t.Errorf("a limited profile's answer: %+v, %v; want the program, no timeshift, and the source", answer, err)
	}
	if answer, err := f.access(adult, rated); err != nil || answer.Timeshift != 30*time.Minute || answer.ProgramID != "" {
		t.Errorf("an adult's answer on a channel with no guide: %+v, %v; want the server's window and no program", answer, err)
	}
	if _, err := f.access(adult, f.channelID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a scheduled channel: %v, want not found", err)
	}
}

// TestLiveAccessFollowsGrantsDB: a child profile reaches a live channel
// through a granted collection only, with no timeshift, and the revision
// changes when the grant goes.
func TestLiveAccessFollowsGrantsDB(t *testing.T) {
	f := newLiveFixture(t, true)
	live := f.addLive(t, "Kids", "")
	child := f.addProfile(t, "child", true)
	if _, err := f.access(child, live); !errors.Is(err, ErrNotFound) {
		t.Fatalf("a child without a grant: %v", err)
	}
	collection := f.addCollection(t, "kids", live)
	f.grant(t, child, collection)
	granted, err := f.access(child, live)
	if err != nil || granted.Timeshift != 0 {
		t.Fatalf("a granted child: %+v, %v", granted, err)
	}
	// An unrated channel under a ceiling is admitted through the grant.
	limitedChild := restricted(child, "PG", false)
	if _, err := f.access(limitedChild, live); err != nil {
		t.Fatalf("a granted child with a ceiling on an unrated channel: %v", err)
	}
	f.grant(t, child)
	if _, err := f.access(child, live); !errors.Is(err, ErrNotFound) {
		t.Fatalf("after the grant went: %v", err)
	}
	adult := f.addProfile(t, "adult", false)
	before, _ := f.access(adult, live)
	f.grant(t, adult, collection)
	if after, _ := f.access(adult, live); after.AccessRevision == before.AccessRevision {
		t.Fatal("a grant did not change the access revision")
	}
}

// TestLiveAccessCacheKeysEveryLimitDB: an answer reused from memory is one
// for the same limits: a profile whose advisory-age limit was just set is
// not answered with the window it had without one.
func TestLiveAccessCacheKeysEveryLimitDB(t *testing.T) {
	f := newLiveFixture(t, true)
	live := f.addLive(t, "Antenna", "PG")
	scope := f.addProfile(t, "adult", false)
	ask := func(scope access.Scope) LiveAccess {
		t.Helper()
		answer, err := f.projector.LiveAccess(context.Background(), scope, live, time.Now(), 30*time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		return answer
	}
	before := ask(scope)
	scope.MaxAdvisoryAge = 10
	after := ask(scope)
	if before.Timeshift != 30*time.Minute || after.Timeshift != 0 || after.AccessRevision == before.AccessRevision {
		t.Fatalf("before %+v, after an advisory-age limit %+v; want no window and another revision", before, after)
	}
}

// BenchmarkLiveAccessDB measures one access check: "cached" is what a fetch
// costs within liveAccessFresh of the last read for the same profile and
// channel, "read" what it costs when it reads the database, for a profile
// with a maturity limit and a program on air.
func BenchmarkLiveAccessDB(b *testing.B) {
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		b.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(pool.Close)
	prefix := fmt.Sprintf("tv-live-bench-%d-", time.Now().UnixNano())
	repo := NewRepository(pool)
	source, err := repo.CreateSource(ctx, Source{Kind: SourceKindPlaylist, Name: prefix + "source", Enabled: true})
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source.ID) })
	channel, err := repo.CreateChannel(ctx, Channel{SourceID: source.ID, SourceChannelID: prefix + "c", Name: "Bench", Enabled: true, Present: true, ContentRating: "PG"})
	if err != nil {
		b.Fatal(err)
	}
	now := time.Now().UTC()
	if _, err := repo.CreateProgram(ctx, Program{ChannelID: channel.ID, StartAt: now.Add(-time.Hour), EndAt: now.Add(time.Hour),
		Title: "on air", Rating: "G", Origin: ProgramOriginXMLTV}); err != nil {
		b.Fatal(err)
	}
	var userID int
	if err := pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'user') RETURNING id`, prefix+"user").Scan(&userID); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _, _ = pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, userID) })
	if _, err := pool.Exec(ctx, `INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'bench')`, prefix+"profile", userID); err != nil {
		b.Fatal(err)
	}
	b.Cleanup(SetLiveChannelsOffered(func(context.Context) bool { return true }))
	scope := restricted(access.Scope{UserID: userID, ProfileID: prefix + "profile"}, "PG-13", false)
	projector := NewProjector(repo)
	ask := func(b *testing.B) {
		if _, err := projector.LiveAccess(ctx, scope, channel.ID, time.Now(), time.Minute); err != nil {
			b.Fatal(err)
		}
	}
	b.Run("cached", func(b *testing.B) {
		forgetLiveAnswers()
		ask(b)
		b.ReportAllocs()
		for b.Loop() {
			ask(b)
		}
	})
	b.Run("read", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			forgetLiveAnswers()
			ask(b)
		}
	})
}

// TestAnAccountWithoutLiveStreamsReachesNoLiveChannelDB: with neither a reserved
// nor a conditional live stream, live channels look like channels that do not
// exist, granted or not. The account's own count goes before its group's, and an
// administrator has no group.
func TestAnAccountWithoutLiveStreamsReachesNoLiveChannelDB(t *testing.T) {
	f := newLiveFixture(t, true)
	live := f.addLive(t, "News", "")
	adult, child := f.addProfile(t, "adult", false), f.addProfile(t, "child", true)
	f.grant(t, child, f.addCollection(t, "kids", live))
	var group int64
	if err := f.pool.QueryRow(t.Context(), `INSERT INTO access_groups (name, conditional_live_streams)
		VALUES ($1, 0) RETURNING id`, f.prefix+"guests").Scan(&group); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM access_groups WHERE id = $1`, group) })
	for _, test := range []struct {
		name        string
		role        string
		group       *int64
		reserved    int
		conditional *int
		reaches     bool
	}{
		{"no group", "user", nil, 0, nil, true},
		{"none of its own", "user", nil, 0, new(0), false},
		{"a reserved one only", "user", nil, 1, new(0), true},
		{"its group's none", "user", &group, 0, nil, false},
		{"one of its own over its group's none", "user", &group, 0, new(1), true},
		{"a reserved one beside its group's none", "user", &group, 1, nil, true},
		{"an administrator beside a group", "admin", &group, 0, nil, true},
	} {
		t.Run(test.name, func(t *testing.T) {
			f.exec(t, `UPDATE users SET role = $2, access_group_id = $3, reserved_live_streams = $4, conditional_live_streams = $5 WHERE id = $1`,
				f.userID, test.role, test.group, test.reserved, test.conditional)
			for _, scope := range []access.Scope{adult, child} {
				_, err := f.access(scope, live)
				if (err == nil) != test.reaches || (err != nil && !errors.Is(err, ErrNotFound)) {
					t.Errorf("%s: live access: %v, want reached %v", scope.ProfileID, err, test.reaches)
				}
				if _, err := f.projector.VisibleChannel(t.Context(), scope, live); (err == nil) != test.reaches {
					t.Errorf("%s: channel: %v, want listed %v", scope.ProfileID, err, test.reaches)
				}
			}
		})
	}
}
