package tv

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// accessFixture is a lineup on a database of the test's own: two live sources, the fixture's scheduled
// channel, one collection, an access group with a regular account in it,
// and an administrator's account. Each account has an adult and a child
// profile.
type accessFixture struct {
	*liveFixture
	other         string // the second live source
	news, sports  string // source A, group "News" (unrated) and "Sports" (R)
	newsPG        string // source A, group "News", PG
	otherNews     string // source B, group "News"
	collection    string // sports, otherNews and the scheduled channel
	groupID       int64
	adminID       int
	adult, kid    access.Scope
	boss, bossKid access.Scope
	allChannels   []string
	dsn           string
}

func newAccessFixture(t *testing.T) *accessFixture {
	t.Helper()
	dsn := dbtest.Own(t)
	projection := newProjectionFixtureOn(t, newScheduleFixtureAt(t, dsn))
	f := &accessFixture{liveFixture: newLiveFixtureOn(t, projection, true), dsn: dsn}
	other, err := f.repo.CreateSource(context.Background(), Source{Kind: SourceKindPlaylist, Name: f.prefix + "second", Enabled: true})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	f.other = other.ID
	f.news = f.addGrouped(t, f.sourceID, "news", "News", "")
	f.sports = f.addGrouped(t, f.sourceID, "sports", "Sports", "R")
	f.newsPG = f.addGrouped(t, f.sourceID, "news-pg", "News", "PG")
	f.otherNews = f.addGrouped(t, f.other, "other-news", "News", "")
	f.collection = f.addCollection(t, "picked", f.sports, f.otherNews, f.channelID)
	f.allChannels = []string{f.channelID, f.news, f.sports, f.newsPG, f.otherNews}
	slices.Sort(f.allChannels)
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO access_groups (name, live_access) VALUES ($1, 'all') RETURNING id`, f.prefix+"group").Scan(&f.groupID); err != nil {
		t.Fatalf("create group: %v", err)
	}
	f.exec(t, `UPDATE users SET access_group_id = $1, live_access = NULL WHERE id = $2`, f.groupID, f.userID)
	f.adult, f.kid = f.addProfile(t, "adult", false), f.addProfile(t, "kid", true)
	f.adminID = f.addAccount(t)
	f.exec(t, `UPDATE users SET role = 'admin' WHERE id = $1`, f.adminID)
	f.boss, f.bossKid = f.addProfileOf(t, f.adminID, "boss", false), f.addProfileOf(t, f.adminID, "boss-kid", true)
	return f
}

func (f *accessFixture) addGrouped(t *testing.T, sourceID, key, group, rating string) string {
	t.Helper()
	channel, err := f.repo.CreateChannel(context.Background(), Channel{SourceID: sourceID, SourceChannelID: f.prefix + key, Name: key,
		Enabled: true, Present: true, ContentRating: rating})
	if err != nil {
		t.Fatalf("create channel: %v", err)
	}
	f.exec(t, `UPDATE tv_channels SET source_group = $1 WHERE id = $2`, group, channel.ID)
	return channel.ID
}

func (f *accessFixture) addProfileOf(t *testing.T, userID int, name string, child bool) access.Scope {
	t.Helper()
	id := f.prefix + name
	f.exec(t, `INSERT INTO user_profiles (id, user_id, name, is_child) VALUES ($1, $2, $3, $4)`, id, userID, name, child)
	return access.Scope{UserID: userID, ProfileID: id}
}

// seen is what a profile sees of the fixture's channels: its list, each
// by id, and live access to each live one; they must agree.
func (f *accessFixture) seen(t *testing.T, scope access.Scope) []string {
	t.Helper()
	listed, _, err := f.projector.VisibleChannels(context.Background(), scope, ChannelQuery{})
	if err != nil {
		t.Fatalf("visible channels: %v", err)
	}
	ids := f.own(listed, f.allChannels...)
	for _, id := range f.allChannels {
		read, byID := f.projector.VisibleChannel(context.Background(), scope, id)
		if byID != nil && !errors.Is(byID, ErrNotFound) {
			t.Fatalf("visible channel: %v", byID)
		}
		if read.Listed != slices.Contains(ids, id) {
			t.Errorf("%s: listed %v, read by id %v", id, slices.Contains(ids, id), byID)
		}
		if id == f.channelID {
			continue
		}
		_, live := f.access(scope, id)
		if live != nil && !errors.Is(live, ErrNotFound) {
			t.Fatalf("live access: %v", live)
		}
		// These channels have no guide rows, so what a profile lists it may
		// also watch now.
		if (live == nil) != slices.Contains(ids, id) {
			t.Errorf("%s: listed %v, live access %v", id, slices.Contains(ids, id), live)
		}
	}
	return ids
}

// TestLiveAccessDecidesDB reads, through the list, each channel by id and live
// access alike, what a group's setting, an account's own and what was added to
// a child give: an account's own setting replaces its group's, and a child has
// its account's virtual channels within its limit and what was added to it,
// less what waits.
func TestLiveAccessDecidesDB(t *testing.T) {
	f := newAccessFixture(t)
	group, user := AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}
	f.exec(t, `UPDATE tv_channels SET content_rating = 'TV-Y7' WHERE id = $1`, f.channelID)
	check := func(name string, adult, kid []string) {
		t.Helper()
		slices.Sort(adult)
		slices.Sort(kid)
		for _, c := range []struct {
			who  access.Scope
			want []string
		}{{f.adult, adult}, {f.kid, kid}, {f.boss, f.allChannels}} {
			got := f.seen(t, c.who)
			slices.Sort(got)
			if !slices.Equal(got, c.want) {
				t.Errorf("%s: %s sees %v, want %v", name, c.who.ProfileID, got, c.want)
			}
		}
	}
	virtual := []string{f.channelID}
	check("all channels", slices.Clone(f.allChannels), virtual)
	f.give(t, group, liveaccess.ModeNone)
	check("no channels", nil, nil)
	f.give(t, group, liveaccess.ModeChosen, liveaccess.Target{Kind: liveaccess.TargetVirtual}, liveaccess.Target{Kind: liveaccess.TargetSourceGroup, SourceID: f.sourceID, Group: "News"})
	check("virtual channels and a playlist group", []string{f.channelID, f.news, f.newsPG}, virtual)
	f.give(t, user, liveaccess.ModeChosen, liveaccess.Target{Kind: liveaccess.TargetCollection, CollectionID: f.collection}, liveaccess.Target{Kind: liveaccess.TargetChannel, ChannelID: f.newsPG})
	check("its own setting", []string{f.sports, f.otherNews, f.channelID, f.newsPG}, virtual)

	// The child: a collection whose R channel its limit hides, whose unrated
	// one plays because it was added, and a channel its account lacks.
	f.grant(t, f.kid, f.collection)
	f.exec(t, `INSERT INTO tv_access_targets (user_id, profile_id, target, channel_id) VALUES ($1, $2, 'channel', $3)`, f.kid.UserID, f.kid.ProfileID, f.news)
	check("added to the child", []string{f.sports, f.otherNews, f.channelID, f.newsPG}, []string{f.channelID, f.otherNews})
	// A channel of a playlist group waits.
	kept := f.addCollection(t, "kept in sync")
	f.exec(t, `INSERT INTO tv_collection_groups (collection_id, source_id, source_group, position) VALUES ($1, $2, 'News', 0)`, kept, f.sourceID)
	f.grant(t, f.kid, kept)
	check("waiting", []string{f.sports, f.otherNews, f.channelID, f.newsPG}, virtual)
	f.exec(t, `INSERT INTO tv_collection_allowed (collection_id, channel_id, source_group) VALUES ($1, $2, 'News')`, kept, f.newsPG)
	forgetLiveAnswers()
	check("allowed", []string{f.sports, f.otherNews, f.channelID, f.newsPG}, []string{f.channelID, f.newsPG})
	f.exec(t, `UPDATE users SET live_access = NULL, access_group_id = NULL WHERE id = $1`, f.userID)
	forgetLiveAnswers()
	check("no group and no setting", nil, nil)
}

// TestADeniedChannelReadsAsMissingDB: for a profile that may not reach a
// channel, every read by its id answers exactly as for an id no channel
// has, and costs the same statements.
func TestADeniedChannelReadsAsMissingDB(t *testing.T) {
	f := newAccessFixture(t)
	// News of source A only: the collection holds none of it.
	f.give(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, liveaccess.ModeChosen, liveaccess.Target{Kind: liveaccess.TargetSourceGroup, SourceID: f.sourceID, Group: "News"})
	program := f.onAir(t, f.sports, ProgramOriginXMLTV, "")
	at := time.Now()
	reads := map[string]func(id string) error{
		"channel": func(id string) error {
			_, err := f.projector.VisibleChannel(context.Background(), f.adult, id)
			return err
		},
		"tune": func(id string) error {
			_, err := f.projector.CanTune(context.Background(), f.adult, id, at)
			return err
		},
		"guide page": func(id string) error {
			_, err := f.projector.GuidePage(context.Background(), f.adult, GuideQuery{ChannelID: id, Limit: 1, From: at.Add(-time.Hour), To: at.Add(time.Hour)})
			return err
		},
		"on now": func(id string) error {
			_, err := f.projector.OnNow(context.Background(), f.adult, OnNowQuery{ChannelID: id, Limit: 1})
			return err
		},
		"favorite":    func(id string) error { return f.projector.SetFavorite(context.Background(), f.adult, id, true) },
		"live access": func(id string) error { _, err := f.access(f.adult, id); return err },
	}
	counted := &statements{}
	traced := NewProjector(NewRepository(f.tracedPool(t, counted)))
	cost := func(id string) int64 {
		forgetLiveAnswers()
		before := counted.n.Load()
		if _, err := traced.LiveAccess(context.Background(), f.adult, id, at, 0); !errors.Is(err, ErrNotFound) {
			t.Errorf("live access to %q: %v, want ErrNotFound", id, err)
		}
		return counted.n.Load() - before
	}
	if denied, missing := cost(f.sports), cost("no-such-channel"); denied != missing {
		t.Errorf("live access ran %d statements for a denied channel, %d for none: the difference tells them apart", denied, missing)
	}
	for name, read := range reads {
		denied, missing := read(f.sports), read("no-such-channel")
		if !errors.Is(denied, ErrNotFound) || !errors.Is(missing, ErrNotFound) {
			t.Errorf("%s: denied %v, missing %v; want ErrNotFound for both", name, denied, missing)
		}
	}
	if _, err := f.projector.VisibleProgram(context.Background(), f.adult, program.ID); !errors.Is(err, ErrNotFound) {
		t.Errorf("a program of a denied channel: %v, want ErrNotFound", err)
	}
	collections, _, err := f.projector.VisibleCollections(context.Background(), f.adult, CollectionQuery{})
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range collections {
		if c.ID == f.collection {
			t.Errorf("a collection with no channel the profile reaches is listed: %+v", c)
		}
	}
}

// TestChosenChannelsCostWhatAllChannelsCostDB: each read of a profile's
// channels (a guide page, the channel list, On Now, live access to one
// channel, the capability) runs the statements in restricted mode that it
// runs in everyone, allowances or not, and one that sees no channel runs no
// more, with one exception: live access asks whether the channel is in an
// allowed collection, one statement, as it does for a child's grant. The
// counts are logged for the record.
func TestChosenChannelsCostWhatAllChannelsCostDB(t *testing.T) {
	f := newAccessFixture(t)
	ctx := context.Background()
	counted := &statements{}
	projector := NewProjector(NewRepository(f.tracedPool(t, counted)))
	reads := []struct {
		name string
		read func(scope access.Scope) error
	}{
		{"a guide page", func(scope access.Scope) error {
			_, err := projector.GuidePage(ctx, scope, GuideQuery{Limit: 50, From: f.start, To: f.start.Add(6 * time.Hour)})
			return err
		}},
		{"the channel list", func(scope access.Scope) error {
			_, _, err := projector.VisibleChannels(ctx, scope, ChannelQuery{})
			return err
		}},
		{"On Now", func(scope access.Scope) error {
			_, err := projector.OnNow(ctx, scope, OnNowQuery{Limit: 20, At: f.start.Add(time.Hour)})
			return err
		}},
		{"live access to a channel", func(scope access.Scope) error {
			forgetLiveAnswers()
			_, err := projector.LiveAccess(ctx, scope, f.otherNews, time.Now(), 0)
			if errors.Is(err, ErrNotFound) {
				return nil // a profile that reaches nothing: refused, still counted
			}
			return err
		}},
		{"the capability", func(scope access.Scope) error {
			_, err := projector.ProfileCapability(ctx, scope, Capability{})
			return err
		}},
	}
	// A child's first read on a server runs twice and reads the guide's
	// ratings (withRatings): none of what is measured here.
	if err := reads[0].read(f.kid); err != nil {
		t.Fatalf("the child's first read: %v", err)
	}
	type costs struct{ all, none, some, admin, kid int64 }
	got := make([]costs, len(reads))
	cost := func(i int, scope access.Scope) int64 {
		t.Helper()
		before := counted.n.Load()
		if err := reads[i].read(scope); err != nil {
			t.Fatalf("%s: %v", reads[i].name, err)
		}
		return counted.n.Load() - before
	}
	for i := range reads {
		got[i].all = cost(i, f.adult)
	}
	group := AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}
	f.give(t, group, liveaccess.ModeNone)
	for i := range reads {
		got[i].none = cost(i, f.adult)
	}
	f.give(t, group, liveaccess.ModeChosen, liveaccess.Target{Kind: liveaccess.TargetSource, SourceID: f.other},
		liveaccess.Target{Kind: liveaccess.TargetCollection, CollectionID: f.collection})
	for i := range reads {
		got[i].some, got[i].admin, got[i].kid = cost(i, f.adult), cost(i, f.boss), cost(i, f.kid)
	}
	// What each read costs, exactly: a change of cost changes it too.
	want := map[string]costs{
		"a guide page":             {all: 7, none: 6, some: 7, admin: 7, kid: 6},
		"the channel list":         {all: 6, none: 6, some: 6, admin: 6, kid: 6},
		"On Now":                   {all: 7, none: 6, some: 7, admin: 7, kid: 6},
		"live access to a channel": {all: 6, none: 5, some: 6, admin: 6, kid: 5},
		"the capability":           {all: 6, none: 6, some: 6, admin: 6, kid: 6},
	}
	for i, c := range got {
		if c != want[reads[i].name] {
			t.Errorf("%s ran %+v statements, want %+v", reads[i].name, c, want[reads[i].name])
		}
	}
}

// TestLostAccessLeavesTheCacheWithinItsBoundDB: a cached lineup that
// shows a channel the account no longer has is dropped by the write's cue
// at once, and without a cue it is served no longer
// than LineupCacheTTL.
func TestLostAccessLeavesTheCacheWithinItsBoundDB(t *testing.T) {
	// The bound the contract states; the steps below follow the constant.
	if LineupCacheTTL > 30*time.Second {
		t.Fatalf("LineupCacheTTL is %v, past the 30 s the contract states", LineupCacheTTL)
	}
	f := newAccessFixture(t)
	now := time.Now()
	f.projector.EnableLineupCache()
	f.projector.cache.now = func() time.Time { return now }
	user := AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}
	f.give(t, user, liveaccess.ModeChosen, liveaccess.Target{Kind: liveaccess.TargetSource, SourceID: f.other})
	lists := func() bool {
		listed, _, err := f.projector.VisibleChannels(context.Background(), f.adult, ChannelQuery{})
		if err != nil {
			t.Fatal(err)
		}
		return slices.Contains(f.own(listed, f.otherNews), f.otherNews)
	}
	if !lists() {
		t.Fatal("the allowed channel is not listed")
	}
	f.give(t, user, liveaccess.ModeNone)
	// No cue: served from the cache until the bound, not after it.
	now = now.Add(LineupCacheTTL - time.Second)
	if !lists() {
		t.Log("the cache let the view go before its bound")
	}
	now = now.Add(time.Second)
	if lists() {
		t.Errorf("a now-denied channel is listed %v after access was removed", LineupCacheTTL)
	}
	// With the cue the write publishes (a profile's: views).
	f.give(t, user, liveaccess.ModeChosen, liveaccess.Target{Kind: liveaccess.TargetSource, SourceID: f.other})
	f.projector.Drop(DropViews)
	if !lists() {
		t.Fatal("the allowed channel is not listed again")
	}
	f.give(t, user, liveaccess.ModeNone)
	f.projector.Drop(CueDropOf(EventGuideChanged, mustJSON(t, Cue{})))
	if lists() {
		t.Error("a now-denied channel is listed after the cue")
	}
	// A group's cue drops the views too.
	if drop := CueDropOf(EventGuideChanged, mustJSON(t, Cue{Access: true})); drop != DropViews {
		t.Errorf("an access cue drops %v, want the views", drop)
	}
}

// TestLostAccessEndsLiveAccessDB: live access, which a running session asks on
// every fetch, refuses a channel once the account no longer has it or leaves
// the group that had it: at once after a cue, within liveAccessFresh without.
func TestLostAccessEndsLiveAccessDB(t *testing.T) {
	if liveAccessFresh > 4*time.Second {
		t.Fatalf("liveAccessFresh is %v, past the 4 s the contract states", liveAccessFresh)
	}
	f := newAccessFixture(t)
	ask := func() error {
		_, err := f.projector.LiveAccess(context.Background(), f.adult, f.otherNews, time.Now(), 0)
		return err
	}
	forgetLiveAnswers()
	if err := ask(); err != nil {
		t.Fatalf("through its group: %v", err)
	}
	f.exec(t, `UPDATE access_groups SET live_access = 'none' WHERE id = $1`, f.groupID)
	f.projector.Drop(DropViews) // the group write's cue
	if err := ask(); !errors.Is(err, ErrNotFound) {
		t.Errorf("its group has no channels: %v, want ErrNotFound", err)
	}
	f.give(t, AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}, liveaccess.ModeChosen, liveaccess.Target{Kind: liveaccess.TargetSource, SourceID: f.other})
	if err := ask(); err != nil {
		t.Fatalf("its group has the source: %v", err)
	}
	f.exec(t, `UPDATE users SET access_group_id = NULL WHERE id = $1`, f.userID)
	f.projector.Drop(DropViews) // the account write's cue
	if err := ask(); !errors.Is(err, ErrNotFound) {
		t.Errorf("out of the group: %v, want ErrNotFound", err)
	}
}

// tracedPool is a pool on the fixture's database whose statements counted
// counts.
func (f *accessFixture) tracedPool(t *testing.T, counted *statements) *pgxpool.Pool {
	t.Helper()
	config, err := pgxpool.ParseConfig(f.dsn)
	if err != nil {
		t.Fatalf("parse database url: %v", err)
	}
	config.ConnConfig.Tracer = counted
	pool, err := pgxpool.NewWithConfig(context.Background(), config)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// TestLosingTheLastChannelOfAnUnlistedCollectionIsToldDB: an account can be
// given a collection its profiles are not shown. An edit that empties it
// takes an adult's last channel, and that profile is told at once. A child of
// the account sees nothing of it and is told nothing.
func TestLosingTheLastChannelOfAnUnlistedCollectionIsToldDB(t *testing.T) {
	f := newAccessFixture(t)
	f.exec(t, `UPDATE tv_collections SET default_visible = false WHERE id = $1`, f.collection)
	f.give(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, liveaccess.ModeChosen, liveaccess.Target{Kind: liveaccess.TargetCollection, CollectionID: f.collection})
	mark := func(scope access.Scope) LineupMark {
		t.Helper()
		m, err := f.projector.LineupMark(context.Background(), scope)
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	adult, kid := mark(f.adult), mark(f.kid)
	f.setCollectionChannels(t, f.collection)
	var fold CueFold
	fold.Add(EventCollectionsChanged, Cue{Collections: []string{f.collection}}, false)
	if event, send, _ := fold.Decide(adult, mark(f.adult)); !send || event != EventGuideChanged {
		t.Errorf("the adult: decided %q, send %v; want %q", event, send, EventGuideChanged)
	}
	kid.Revision = "missed" // as after a cue about something else was lost
	if event, send, unexplained := fold.Decide(kid, mark(f.kid)); send || !unexplained {
		t.Errorf("the child: decided %q, send %v, unexplained %v; want nothing sent", event, send, unexplained)
	}
}
