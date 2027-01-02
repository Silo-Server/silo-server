package tv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// projectionFixture is a scheduleFixture with an account, profiles, and slots
// written straight into the timeline: an hour each, the first on air now.
type projectionFixture struct {
	*scheduleFixture
	projector *Projector
	userID    int
	start     time.Time
}

func newProjectionFixture(t *testing.T) *projectionFixture {
	t.Helper()
	return newProjectionFixtureOn(t, newScheduleFixture(t))
}

// newProjectionFixtureOn is newProjectionFixture on a schedule fixture of
// the caller's.
func newProjectionFixtureOn(t *testing.T, schedule *scheduleFixture) *projectionFixture {
	t.Helper()
	f := &projectionFixture{scheduleFixture: schedule, start: time.Now().UTC().Truncate(time.Hour)}
	f.projector = NewProjector(f.repo)
	f.userID = f.addAccount(t)
	return f
}

func (f *projectionFixture) addAccount(t *testing.T) int {
	t.Helper()
	var id int
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO users (username, role, live_access) VALUES ($1, 'user', 'all') RETURNING id`,
		fmt.Sprintf("%saccount-%d", f.prefix, time.Now().UnixNano())).Scan(&id); err != nil {
		t.Fatalf("seed account: %v", err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	return id
}

// addProfile adds a profile to the fixture's account and returns its scope
// with no limits.
func (f *projectionFixture) addProfile(t *testing.T, name string, child bool) access.Scope {
	t.Helper()
	id := f.prefix + name
	f.exec(t, `INSERT INTO user_profiles (id, user_id, name, is_child) VALUES ($1, $2, $3, $4)`, id, f.userID, name, child)
	return access.Scope{UserID: f.userID, ProfileID: id}
}

func (f *projectionFixture) addCollection(t *testing.T, name string, channelIDs ...string) string {
	t.Helper()
	ctx := context.Background()
	collection, err := f.repo.CreateCollection(ctx, Collection{Name: f.prefix + name, DefaultVisible: true})
	if err != nil {
		t.Fatalf("create collection: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_collections WHERE id = $1`, collection.ID)
	})
	if _, err := f.repo.ReplaceCollectionChannels(ctx, collection.ID, collection.Revision, channelIDs); err != nil {
		t.Fatalf("fill collection: %v", err)
	}
	return collection.ID
}

// setCollectionChannels replaces a collection's channels as an administrator
// would, which bumps the collection's row revision.
func (f *projectionFixture) setCollectionChannels(t *testing.T, collectionID string, channelIDs ...string) {
	t.Helper()
	ctx := context.Background()
	collection, err := f.repo.GetCollection(ctx, collectionID)
	if err != nil {
		t.Fatalf("read collection: %v", err)
	}
	if _, err := f.repo.ReplaceCollectionChannels(ctx, collectionID, collection.Revision, channelIDs); err != nil {
		t.Fatalf("replace collection channels: %v", err)
	}
}

// grant adds collections to a profile, in place of what was added before.
func (f *projectionFixture) grant(t *testing.T, scope access.Scope, collectionIDs ...string) {
	t.Helper()
	// Stored as they are, so they count as soon as the profile is limited.
	f.exec(t, `DELETE FROM tv_access_targets WHERE user_id = $1 AND profile_id = $2`, scope.UserID, scope.ProfileID)
	f.exec(t, `INSERT INTO tv_access_targets (user_id, profile_id, target, collection_id) SELECT $1, $2, 'collection', unnest($3::text[])`,
		scope.UserID, scope.ProfileID, textArray(collectionIDs))
	forgetLiveAnswers()
}

// give sets what a subject has, with no review. Channels a limited profile's
// collections get from a playlist group wait.
func (f *projectionFixture) give(t *testing.T, subject AccessSubject, mode liveaccess.Mode, targets ...liveaccess.Target) {
	t.Helper()
	err := f.repo.inTx(context.Background(), func(tx *Repository) error {
		_, _, err := tx.ReplaceLiveAccessSetting(context.Background(), subject, AccessSettingWrite{Mode: mode, Targets: targets}, f.userID, nil)
		return err
	})
	if err != nil {
		t.Fatalf("give %+v %s %+v: %v", subject, mode, targets, err)
	}
	forgetLiveAnswers()
}

// movie is a movie with one file, as the catalog stores what the access
// rules read. Age and Advisory of 0 are stored as none.
type movie struct {
	Name string
	// Folder holds the file; the movie is also in AlsoIn when that is set.
	Folder, AlsoIn int
	Age, Advisory  int
	Resolution     string
	Missing        bool
}

func (f *projectionFixture) addMovie(t *testing.T, m movie) int {
	t.Helper()
	folders := []int{m.Folder}
	if m.AlsoIn != 0 {
		folders = append(folders, m.AlsoIn)
	}
	item := f.addItem(t, m.Name, "movie", "Title of "+m.Name, "Drama", folders...)
	f.exec(t, `UPDATE media_items SET content_rating_age = NULLIF($2, 0), advisory_age = NULLIF($3, 0) WHERE content_id = $1`,
		item, m.Age, m.Advisory)
	file := f.addFile(t, fileSeed{Item: item, Folder: m.Folder, Minutes: 60, Missing: m.Missing})
	f.exec(t, `UPDATE media_files SET resolution = NULLIF($2, '') WHERE id = $1`, file, m.Resolution)
	return file
}

// addSlots puts files on channelID's timeline, an hour each from f.start,
// labeled the way the schedule labels a slot.
func (f *projectionFixture) addSlots(t *testing.T, channelID string, fileIDs ...int) []Program {
	t.Helper()
	slots := make([]Program, len(fileIDs))
	for i, fileID := range fileIDs {
		season, episode := 1, i+1
		slot, err := f.repo.CreateProgram(context.Background(), Program{
			ChannelID: channelID, StartAt: f.start.Add(time.Duration(i) * time.Hour), EndAt: f.start.Add(time.Duration(i+1) * time.Hour),
			Title: fmt.Sprintf("slot-title-%d", fileID), Subtitle: fmt.Sprintf("slot-subtitle-%d", fileID),
			SeasonNumber: &season, EpisodeNumber: &episode, Categories: []string{"slot-genre"}, Rating: "slot-rating",
			Origin: ProgramOriginScheduled, FileID: &fileID,
		})
		if err != nil {
			t.Fatalf("create slot: %v", err)
		}
		slots[i] = slot
	}
	return slots
}

// own keeps the fixture's channels: an unrestricted profile also sees
// whatever other channels the database holds.
func (f *projectionFixture) own(channels []VisibleChannel, owned ...string) []string {
	var ids []string
	for _, c := range channels {
		if slices.Contains(owned, c.ID) {
			ids = append(ids, c.ID)
		}
	}
	slices.Sort(ids)
	return ids
}

// sees reads everything a profile can learn about channelIDs: its channel
// list, each channel by id, its guide and a tune of each.
type sees struct {
	Listed    []string
	Reachable []string
	GuideRows []string
	Tunable   []string
}

func (f *projectionFixture) sees(t *testing.T, scope access.Scope, channelIDs ...string) sees {
	t.Helper()
	ctx := context.Background()
	var out sees
	listed, _, err := f.projector.VisibleChannels(ctx, scope, ChannelQuery{})
	if err != nil {
		t.Fatalf("visible channels: %v", err)
	}
	out.Listed = f.own(listed, channelIDs...)
	guide, err := f.projector.GuideWindow(ctx, scope, channelIDs, f.start, f.start.Add(6*time.Hour))
	if err != nil {
		t.Fatalf("guide: %v", err)
	}
	for _, row := range guide.Rows {
		out.GuideRows = append(out.GuideRows, row.Channel.ID)
	}
	for _, id := range channelIDs {
		if _, err := f.projector.VisibleChannel(ctx, scope, id); err == nil {
			out.Reachable = append(out.Reachable, id)
		} else if !errors.Is(err, ErrNotFound) {
			t.Fatalf("visible channel: %v", err)
		}
		if _, err := f.projector.CanTune(ctx, scope, id, f.start.Add(time.Minute)); err == nil {
			out.Tunable = append(out.Tunable, id)
		} else if !errors.Is(err, ErrNotFound) {
			t.Fatalf("tune: %v", err)
		}
	}
	for _, ids := range []*[]string{&out.GuideRows, &out.Reachable, &out.Tunable} {
		slices.Sort(*ids)
	}
	return out
}

func seesAll(ids ...string) sees {
	slices.Sort(ids)
	if len(ids) == 0 {
		ids = nil
	}
	return sees{Listed: ids, Reachable: ids, GuideRows: ids, Tunable: ids}
}

// TestChildGuideFollowsGrantsDB pins the rule that keeps a child profile out
// of channels nobody chose for it, against the real store: without a grant
// the child has no channel, collection, guide row or tune and is told TV is
// not for it; with a grant it has exactly the granted collection's channels;
// a second child of the same account inherits nothing; and taking the grant
// back empties the first again. The child's own favorites change none of it.
func TestChildGuideFollowsGrantsDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	granted, other := f.channelID, f.addChannel(t, "Late", true, "")
	file := f.addMovie(t, movie{Name: "open", Folder: f.folderID})
	f.addSlots(t, granted, file)
	f.addSlots(t, other, file)
	kids := f.addCollection(t, "kids", granted)
	f.addCollection(t, "late", other)
	child, sibling := f.addProfile(t, "child", true), f.addProfile(t, "sibling", true)
	adult := f.addProfile(t, "adult", false)
	// A favorite is the profile's own mark and never a way to a channel: the
	// child keeps both marks through every step below.
	for _, id := range []string{granted, other} {
		if err := f.repo.AddFavorite(ctx, child.UserID, child.ProfileID, id); err != nil {
			t.Fatalf("favorite: %v", err)
		}
	}
	capability := Capability{Enabled: true, TimeshiftWindowSeconds: 1800}
	allowed := func(scope access.Scope) ProfileCapability {
		t.Helper()
		got, err := f.projector.ProfileCapability(ctx, scope, capability)
		if err != nil {
			t.Fatalf("profile capability: %v", err)
		}
		return got
	}

	if got := f.sees(t, child, granted, other); !reflect.DeepEqual(got, seesAll()) {
		t.Errorf("a child without a grant sees %+v, want nothing", got)
	}
	if collections, _, err := f.projector.VisibleCollections(ctx, child, CollectionQuery{}); err != nil || len(collections) != 0 {
		t.Errorf("a child without a grant has collections %v, %v; want none", collections, err)
	}
	if got := allowed(child); got != (ProfileCapability{}) {
		t.Errorf("capability of a child without a grant = %+v, want not allowed and no timeshift", got)
	}
	if got := f.sees(t, adult, granted, other); !reflect.DeepEqual(got, seesAll(granted, other)) {
		t.Errorf("an adult profile sees %+v, want both channels", got)
	}
	if got, want := allowed(adult), (ProfileCapability{Allowed: true, TimeshiftWindowSeconds: 1800}); got != want {
		t.Errorf("capability of an unrestricted profile = %+v, want %+v", got, want)
	}
	limited := adult
	limited.MaxAdvisoryAge = 12
	if got, want := allowed(limited), (ProfileCapability{Allowed: true}); got != want {
		t.Errorf("capability of a profile with a maturity limit = %+v, want %+v", got, want)
	}

	f.grant(t, child, kids)
	if got := f.sees(t, child, granted, other); !reflect.DeepEqual(got, seesAll(granted)) {
		t.Errorf("a child granted one collection sees %+v, want only %s", got, granted)
	}
	collections, _, err := f.projector.VisibleCollections(ctx, child, CollectionQuery{})
	if err != nil || len(collections) != 1 || collections[0].ID != kids || !slices.Equal(collections[0].ChannelIDs, []string{granted}) {
		t.Errorf("a granted child's collections = %+v, %v; want the granted one with its channel", collections, err)
	}
	if got, want := allowed(child), (ProfileCapability{Allowed: true}); got != want {
		t.Errorf("capability of a granted child = %+v, want %+v", got, want)
	}
	if got := f.sees(t, sibling, granted, other); !reflect.DeepEqual(got, seesAll()) {
		t.Errorf("a second child of the account sees %+v, want nothing: grants are per profile", got)
	}

	f.grant(t, child)
	if got := f.sees(t, child, granted, other); !reflect.DeepEqual(got, seesAll()) {
		t.Errorf("a child whose grant was taken back sees %+v, want nothing", got)
	}
}

// TestProjectionIsPerProfileDB pins that a projection belongs to one profile
// of one account: a profile id presented with another account's id, and a
// scope with no profile, get nothing; and one profile's favorites and hidden
// collections neither show on, nor move the lineup revision of, a second
// profile of the same account.
func TestProjectionIsPerProfileDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	channel := f.channelID
	collection := f.addCollection(t, "movies", channel)
	first, second := f.addProfile(t, "first", false), f.addProfile(t, "second", false)

	if got := f.sees(t, first, channel); !reflect.DeepEqual(got, seesAll(channel)) {
		t.Fatalf("an unrestricted profile sees %+v, want the channel", got)
	}
	stranger := access.Scope{UserID: f.addAccount(t), ProfileID: first.ProfileID}
	for name, scope := range map[string]access.Scope{
		"a profile id of another account": stranger,
		"a scope with no profile":         {UserID: f.userID},
	} {
		if got := f.sees(t, scope, channel); !reflect.DeepEqual(got, seesAll()) {
			t.Errorf("%s sees %+v, want nothing", name, got)
		}
		if got, err := f.projector.ProfileCapability(ctx, scope, Capability{Enabled: true, TimeshiftWindowSeconds: 1800}); err != nil || got != (ProfileCapability{}) {
			t.Errorf("capability of %s = %+v, %v; want not allowed", name, got, err)
		}
	}

	read := func(scope access.Scope) (VisibleChannel, []string, string) {
		t.Helper()
		got, err := f.projector.VisibleChannel(ctx, scope, channel)
		if err != nil {
			t.Fatalf("visible channel: %v", err)
		}
		collections, revision, err := f.projector.VisibleCollections(ctx, scope, CollectionQuery{})
		if err != nil {
			t.Fatalf("visible collections: %v", err)
		}
		var ids []string
		for _, c := range collections {
			if c.ID == collection {
				ids = append(ids, c.ID)
			}
		}
		return got, ids, revision
	}
	_, _, firstBefore := read(first)
	_, _, secondBefore := read(second)
	if err := f.repo.AddFavorite(ctx, first.UserID, first.ProfileID, channel); err != nil {
		t.Fatalf("favorite: %v", err)
	}
	if err := f.repo.HideCollection(ctx, first.UserID, first.ProfileID, collection); err != nil {
		t.Fatalf("hide: %v", err)
	}
	f.grant(t, first, collection)

	got, collections, firstAfter := read(first)
	if !got.Favorite || !got.Listed || len(collections) != 0 || firstAfter == firstBefore {
		t.Errorf("the first profile after its own changes: favorite %v, listed %v, collections %v, revision changed %v; want a listed favorite, the collection hidden, a new revision",
			got.Favorite, got.Listed, collections, firstAfter != firstBefore)
	}
	got, collections, secondAfter := read(second)
	if got.Favorite || !slices.Equal(collections, []string{collection}) || secondAfter != secondBefore {
		t.Errorf("the second profile after the first's changes: favorite %v, collections %v, revision changed %v; want none of the first's state",
			got.Favorite, collections, secondAfter != secondBefore)
	}
}

// TestDisabledChannelsAreNotProjectedDB pins that a channel which is
// disabled, no longer present, or of a disabled source is in nobody's
// projection, however a profile could otherwise reach it: not listed, not
// found by id, no guide row, no tune, for a profile that favorited it and
// for a child granted its collection.
func TestDisabledChannelsAreNotProjectedDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	on := f.channelID
	off := f.addChannel(t, "Off", false, "")
	source, err := f.repo.CreateSource(ctx, Source{Kind: SourceKindTuner, Name: f.prefix + "tuner"})
	if err != nil {
		t.Fatalf("create source: %v", err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_sources WHERE id = $1`, source.ID) })
	var ofDisabledSource, gone string
	for id, in := range map[*string]Channel{
		&ofDisabledSource: {SourceID: source.ID, Name: "Antenna", Enabled: true, Present: true},
		&gone:             {SourceID: ScheduledSourceID, Name: "Gone", Enabled: true},
	} {
		channel, err := f.repo.CreateChannel(ctx, in)
		if err != nil {
			t.Fatalf("create channel: %v", err)
		}
		t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM tv_channels WHERE id = $1`, channel.ID) })
		*id = channel.ID
	}
	all := []string{on, off, ofDisabledSource, gone}
	file := f.addMovie(t, movie{Name: "open", Folder: f.folderID})
	for _, id := range all {
		f.addSlots(t, id, file)
	}
	collection := f.addCollection(t, "everything", all...)
	adult, child := f.addProfile(t, "adult", false), f.addProfile(t, "child", true)
	f.grant(t, child, collection)
	for _, id := range all {
		if err := f.repo.AddFavorite(ctx, adult.UserID, adult.ProfileID, id); err != nil {
			t.Fatalf("favorite: %v", err)
		}
	}

	for name, scope := range map[string]access.Scope{"an adult who favorited them": adult, "a child granted them": child} {
		if got := f.sees(t, scope, all...); !reflect.DeepEqual(got, seesAll(on)) {
			t.Errorf("%s sees %+v, want only the enabled channel %s", name, got, on)
		}
		collections, _, err := f.projector.VisibleCollections(ctx, scope, CollectionQuery{})
		if err != nil {
			t.Fatalf("visible collections: %v", err)
		}
		for _, c := range collections {
			if c.ID == collection && !slices.Equal(c.ChannelIDs, []string{on}) {
				t.Errorf("%s: the collection lists %v, want only %s", name, c.ChannelIDs, on)
			}
		}
	}
}

// addEpisodeAndExtraFiles seeds, in the fixture's library, the files whose
// item is not the title they name, and appends each one's label and id to
// names and files. An episode is decided by its series, whatever title its
// file names: show, which it returns, is rated above a PG-13 ceiling and the
// other series under it. An extra's file is never scheduled, and one that is
// also linked to a title (the schema allows both links) is still an extra's.
// movie is an existing movie's id.
func (f *projectionFixture) addEpisodeAndExtraFiles(t *testing.T, movie string, names []string, files []int) ([]string, []int, string) {
	t.Helper()
	main := f.folderID
	show := f.addItem(t, "show", "series", "Title of show", "Drama", main)
	kids := f.addItem(t, "kids", "series", "Title of kids", "Drama", main)
	f.exec(t, `UPDATE media_items SET content_rating_age = 17, advisory_age = 7 WHERE content_id = $1`, show)
	f.exec(t, `UPDATE media_items SET content_rating_age = 8, advisory_age = 7 WHERE content_id = $1`, kids)
	f.exec(t, `INSERT INTO episodes (content_id, series_id, season_number, episode_number, title)
		VALUES ($1 || '-e1', $1, 1, 1, 'Pilot'), ($1 || '-e2', $1, 1, 2, 'Second'), ($2 || '-e1', $2, 1, 1, 'Pilot')`, show, kids)
	f.exec(t, `INSERT INTO media_extras (content_id, parent_id, kind) VALUES ($1 || '-extra', $1, 'trailer')`, movie)
	for name, seed := range map[string]fileSeed{
		"episode":                      {Item: show, Episode: show + "-e1"},
		"episode filed under a movie":  {Item: movie, Episode: show + "-e2"},
		"episode filed under no title": {Episode: kids + "-e1"},
		"extra":                        {Item: movie, Extra: movie + "-extra"},
	} {
		seed.Folder, seed.Minutes = main, 60
		names, files = append(names, name), append(files, f.addFile(t, seed))
	}
	return names, files, show
}

// TestSlotsFollowTheCatalogDB pins the slot rule against the real catalog:
// each limit a profile can have takes exactly the slots whose file playback
// would refuse it, a file marked missing and an extra's file are gone for
// everyone, an episode follows its series and not the title its file names,
// and a title allowance or the server's unrated-content setting gives back
// only what it names. For every profile the guide and a tune of each slot agree, and
// nothing a client could receive names a slot the profile may not play.
func TestSlotsFollowTheCatalogDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	main, other := f.folderID, f.addLibrary(t, "other")
	movies := []movie{
		{Name: "open", Folder: main, Age: 8, Advisory: 7},
		{Name: "elsewhere", Folder: other, Age: 8, Advisory: 7},
		// In both libraries, its file in the main one.
		{Name: "shared", Folder: main, AlsoIn: other, Age: 8, Advisory: 7},
		{Name: "mature", Folder: main, Age: 17, Advisory: 7},
		{Name: "unrated", Folder: main, Advisory: 7},
		{Name: "unadvised", Folder: main, Age: 8},
		{Name: "missing", Folder: main, Age: 8, Advisory: 7, Missing: true},
		{Name: "uhd", Folder: main, Age: 8, Advisory: 7, Resolution: "2160p"},
	}
	var names []string
	var files []int
	for _, m := range movies {
		names, files = append(names, m.Name), append(files, f.addMovie(t, m))
	}
	open := f.prefix + "open"
	names, files, show := f.addEpisodeAndExtraFiles(t, open, names, files)
	slots := f.addSlots(t, f.channelID, files...)

	ceiling := access.MaturityLimits{MaxContentRating: "PG-13"}
	profile := f.addProfile(t, "viewer", false)
	scoped := func(edit func(*access.Scope)) access.Scope {
		scope := profile
		edit(&scope)
		return scope
	}
	cases := []struct {
		name  string
		scope access.Scope
		// denied names the slots the profile may not play, besides the
		// missing file's and the extra's, which nobody may.
		denied []string
	}{
		{"no limits", profile, nil},
		{"a library the profile cannot see", scoped(func(s *access.Scope) { s.AllowedLibraryIDs = []int{main} }), []string{"elsewhere"}},
		{"no library allowed", scoped(func(s *access.Scope) { s.AllowedLibraryIDs = []int{} }),
			[]string{"open", "elsewhere", "shared", "mature", "unrated", "unadvised", "uhd", "episode",
				"episode filed under a movie", "episode filed under no title"}},
		{"a library hidden from the profile", scoped(func(s *access.Scope) { s.DisabledLibraryIDs = []int{other} }), []string{"elsewhere", "shared"}},
		{"a rating ceiling", scoped(func(s *access.Scope) { s.MaturityLimits = ceiling }),
			[]string{"mature", "unrated", "episode", "episode filed under a movie"}},
		{"a rating ceiling on a server that allows unrated content", scoped(func(s *access.Scope) {
			s.MaturityLimits = ceiling
			s.AllowUnratedContent = true
		}), []string{"mature", "episode", "episode filed under a movie"}},
		{"a rating ceiling with a title allowance", scoped(func(s *access.Scope) {
			s.MaturityLimits = ceiling.WithAllowedTitles([]string{show})
		}), []string{"mature", "unrated"}},
		{"a rating ceiling with an allowance for the movie an episode is filed under", scoped(func(s *access.Scope) {
			s.MaturityLimits = ceiling.WithAllowedTitles([]string{open})
		}), []string{"mature", "unrated", "episode", "episode filed under a movie"}},
		{"an advisory age limit", scoped(func(s *access.Scope) { s.MaxAdvisoryAge = 10 }), nil},
		{"an advisory age that is required", scoped(func(s *access.Scope) {
			s.MaxAdvisoryAge = 10
			s.RequireAdvisoryAge = true
		}), []string{"unadvised"}},
		{"a playback quality ceiling", scoped(func(s *access.Scope) { s.MaxPlaybackQuality = access.PlaybackQualityStandard }), []string{"uhd"}},
	}
	from, to := f.start, f.start.Add(time.Duration(len(slots))*time.Hour)
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			guide, err := f.projector.GuideWindow(ctx, tc.scope, []string{f.channelID}, from, to)
			if err != nil || len(guide.Rows) != 1 {
				t.Fatalf("guide = %d rows, %v; want the channel's", len(guide.Rows), err)
			}
			shown := map[string]bool{}
			for _, cell := range guide.Rows[0].Cells {
				if cell.Program != nil {
					shown[cell.Program.ID] = true
				}
			}
			received, err := json.Marshal(guide)
			if err != nil {
				t.Fatalf("encode guide: %v", err)
			}
			for i, slot := range slots {
				want := names[i] != "missing" && names[i] != "extra" && !slices.Contains(tc.denied, names[i])
				if shown[slot.ID] != want {
					t.Errorf("slot %q in the guide = %v, want %v", names[i], shown[slot.ID], want)
				}
				tune, err := f.projector.CanTune(ctx, tc.scope, f.channelID, slot.StartAt.Add(20*time.Minute))
				if err != nil {
					t.Fatalf("tune %q: %v", names[i], err)
				}
				if tunable := tune.Program != nil && tune.Program.ID == slot.ID; tunable != shown[slot.ID] {
					t.Errorf("slot %q: tunable %v but shown %v; tune and the guide must agree", names[i], tunable, shown[slot.ID])
				}
				if !wellFormedTune(tune, slot, 20*time.Minute) {
					t.Errorf("tune of %q = %+v; want 20m into the slot until its end, or unavailable with no position", names[i], tune)
				}
				if want {
					continue
				}
				if secret := slotTrace(t, slot, string(received), tune); secret != "" {
					t.Errorf("slot %q is denied, and what the profile receives still holds %q", names[i], secret)
				}
			}
		})
	}
}

// wellFormedTune reports whether tune is either position into slot, ending
// with it, or unavailable time with no position.
func wellFormedTune(tune Tune, slot Program, position time.Duration) bool {
	if tune.Program == nil {
		return tune.Unavailable == UnavailableNoProgram && tune.Position == 0
	}
	return tune.Position == position && tune.Until.Equal(slot.EndAt) && tune.Unavailable == ""
}

// slotTrace returns the first thing naming slot that the encoded guide or the
// tune holds, or "".
func slotTrace(t *testing.T, slot Program, guide string, tune Tune) string {
	t.Helper()
	tuned, err := json.Marshal(tune)
	if err != nil {
		t.Fatalf("encode tune: %v", err)
	}
	for _, secret := range []string{slot.ID, `"` + slot.Title + `"`, `"` + slot.Subtitle + `"`, fmt.Sprintf(`"FileID":%d}`, *slot.FileID)} {
		if strings.Contains(guide, secret) || strings.Contains(string(tuned), secret) {
			return secret
		}
	}
	return ""
}

// TestDeniedSlotLooksLikeNoSlotDB pins that a profile cannot tell a slot it
// may not play from time with nothing scheduled: for a profile kept out of
// the file's library, the guide and the tune answer with the slot on the
// timeline are, value for value, what they are once the slot is deleted. Two
// denied slots in a row are one stretch; its total length is what shows.
func TestDeniedSlotLooksLikeNoSlotDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	main, other := f.folderID, f.addLibrary(t, "other")
	open := f.addMovie(t, movie{Name: "open", Folder: main})
	hidden := f.addMovie(t, movie{Name: "hidden", Folder: other})
	slots := f.addSlots(t, f.channelID, open, hidden, hidden, open)
	restricted := f.addProfile(t, "restricted", false)
	restricted.AllowedLibraryIDs = []int{main}

	read := func() (Guide, Tune) {
		t.Helper()
		guide, err := f.projector.GuideWindow(ctx, restricted, []string{f.channelID}, f.start.Add(30*time.Minute), f.start.Add(5*time.Hour))
		if err != nil {
			t.Fatalf("guide: %v", err)
		}
		tune, err := f.projector.CanTune(ctx, restricted, f.channelID, slots[1].StartAt.Add(10*time.Minute))
		if err != nil {
			t.Fatalf("tune: %v", err)
		}
		return guide, tune
	}
	guide, tune := read()
	cells := guide.Rows[0].Cells
	if len(cells) != 4 || cells[0].Program == nil || cells[1].Program != nil || cells[2].Program == nil || cells[3].Program != nil ||
		!cells[1].StartAt.Equal(slots[1].StartAt) || !cells[1].EndAt.Equal(slots[2].EndAt) {
		t.Fatalf("cells = %+v; want the first slot, one unavailable stretch over both denied slots, the last slot, and the empty rest of the window", cells)
	}
	if tune.Program != nil || !tune.Until.Equal(slots[1].StartAt.Add(10*time.Minute+tuneLookahead)) {
		t.Errorf("tune in the first denied slot = %+v; want unavailable for the whole lookahead, which ends inside the second and so does not show where the first ends", tune)
	}

	f.exec(t, `DELETE FROM tv_epg_programs WHERE id = ANY($1)`, []string{slots[1].ID, slots[2].ID})
	emptyGuide, emptyTune := read()
	if !reflect.DeepEqual(guide, emptyGuide) {
		t.Errorf("the guide with denied slots %+v differs from the guide without them %+v", guide, emptyGuide)
	}
	if !reflect.DeepEqual(tune, emptyTune) {
		t.Errorf("the tune of a denied slot %+v differs from the tune of empty time %+v", tune, emptyTune)
	}
}

// TestSlotIDsCarryNoOrderDB pins that a slot's id says nothing of its place
// on the timeline, whichever write made it: a profile is shown the ids of the
// slots it may play, and ids handed out in schedule order would let it count
// the slots hidden between two of them. Sixteen ids generated in start order
// and found sorted, either way, is what ordered ids look like; random ones
// come out sorted once in 10^13 runs.
func TestSlotIDsCarryNoOrderDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	file := f.addMovie(t, movie{Name: "open", Folder: f.folderID})
	created := f.addChannel(t, "Created", true, "")
	f.addSlots(t, created, slices.Repeat([]int{file}, 16)...)
	if _, err := f.materializer.Materialize(ctx, f.channelID, time.Now()); err != nil {
		t.Fatalf("materialize: %v", err)
	}
	for name, channelID := range map[string]string{"slots created one at a time": created, "slots a schedule run wrote": f.channelID} {
		slots := f.channelSlots(t, channelID)
		if len(slots) < 16 {
			t.Fatalf("%s: %d slots, want at least 16", name, len(slots))
		}
		ids := slotIDs(slots[:16])
		descending := slices.Clone(ids)
		slices.Reverse(descending)
		if slices.IsSorted(ids) || slices.IsSorted(descending) {
			t.Errorf("%s have ids in start order: %v", name, ids)
		}
	}
}

// TestLineupRevisionIgnoresUnseenChannelsDB pins that a profile's lineup
// revision does not move when an administrator puts a channel the profile
// cannot see into a collection it can: a channel above its rating ceiling,
// then a disabled one. Each write replaces the collection's channels, which
// bumps the collection row. A channel the profile does see moves it.
func TestLineupRevisionIgnoresUnseenChannelsDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	seen, joining, disabled := f.channelID, f.addChannel(t, "Joining", true, ""), f.addChannel(t, "Disabled", false, "")
	late := f.addChannel(t, "Late", true, "")
	f.exec(t, `UPDATE tv_channels SET content_rating = 'TV-MA' WHERE id = $1`, late)
	collection := f.addCollection(t, "movies", seen)
	profile := f.addProfile(t, "viewer", false)
	profile.MaxContentRating = "PG-13"

	read := func() (string, []string) {
		t.Helper()
		collections, revision, err := f.projector.VisibleCollections(ctx, profile, CollectionQuery{})
		if err != nil {
			t.Fatalf("visible collections: %v", err)
		}
		for _, c := range collections {
			if c.ID == collection {
				return revision, c.ChannelIDs
			}
		}
		t.Fatalf("the profile is not shown its collection")
		return "", nil
	}
	before, _ := read()
	for _, step := range []struct {
		name     string
		channels []string
	}{
		{"a channel above the ceiling", []string{seen, late}},
		{"a disabled channel", []string{seen, late, disabled}},
	} {
		f.setCollectionChannels(t, collection, step.channels...)
		revision, shown := read()
		if !slices.Equal(shown, []string{seen}) {
			t.Fatalf("after %s joined, the profile's collection lists %v, want only %s", step.name, shown, seen)
		}
		if revision != before {
			t.Errorf("%s joining the collection moved the revision of a profile that cannot see it", step.name)
		}
	}
	f.setCollectionChannels(t, collection, seen, late, disabled, joining)
	if revision, shown := read(); revision == before || !slices.Equal(shown, []string{seen, joining}) {
		t.Errorf("after a channel the profile sees joined: channels %v, revision moved %v; want both channels and a new revision", shown, revision != before)
	}
}

// TestLineupRevisionFollowsOnlyShownMovesDB pins that dragging a collection a
// profile is not shown leaves its lineup revision alone, though the move
// writes new positions to the collections it is shown, and that a move which
// changes the order it reads does move the revision.
func TestLineupRevisionFollowsOnlyShownMovesDB(t *testing.T) {
	// The order is the whole database's, so it needs one of its own.
	t.Setenv("SILO_TEST_DATABASE_URL", dbtest.Own(t))
	f := newProjectionFixture(t)
	first, second := f.addCollection(t, "first", f.channelID), f.addCollection(t, "second", f.channelID)
	unseen := f.addCollection(t, "unseen", f.channelID)
	child := f.addProfile(t, "child", true)
	f.grant(t, child, first, second)

	read := func() (string, []string) {
		t.Helper()
		collections, revision, err := f.projector.VisibleCollections(t.Context(), child, CollectionQuery{})
		if err != nil {
			t.Fatalf("visible collections: %v", err)
		}
		ids := make([]string, 0, len(collections))
		for _, c := range collections {
			ids = append(ids, c.ID)
		}
		return revision, ids
	}
	move := func(ids ...string) []string {
		t.Helper()
		current, err := f.repo.CollectionOrder(t.Context())
		if err != nil {
			t.Fatalf("collection order: %v", err)
		}
		changed, err := f.repo.ReplaceCollectionOrder(t.Context(), current, ids)
		if err != nil {
			t.Fatalf("move: %v", err)
		}
		return changed
	}

	before, _ := read()
	if changed := move(unseen, first, second); !slices.Contains(changed, first) && !slices.Contains(changed, second) {
		t.Fatalf("the move wrote %v, want a new position for a collection the profile sees", changed)
	}
	if revision, shown := read(); revision != before || !slices.Equal(shown, []string{first, second}) {
		t.Errorf("after an unseen collection moved: collections %v, revision moved %v; want the same order and revision", shown, revision != before)
	}
	move(unseen, second, first)
	if revision, shown := read(); revision == before || !slices.Equal(shown, []string{second, first}) {
		t.Errorf("after a seen collection moved: collections %v, revision moved %v; want the new order and revision", shown, revision != before)
	}
}

// TestChildWithNothingToSeeIsNotAllowedDB pins that a child profile is told
// TV is for it only while it sees a channel. A grant alone is not enough:
// the capability turns off when the granted channel is above the profile's
// ceiling, when it is disabled, and when the granted collection is emptied.
func TestChildWithNothingToSeeIsNotAllowedDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	channel := f.channelID
	collection := f.addCollection(t, "kids", channel)
	child := f.addProfile(t, "child", true)
	f.grant(t, child, collection)
	limited := child
	limited.MaxContentRating = "PG-13"
	allowed := func(scope access.Scope) bool {
		t.Helper()
		got, err := f.projector.ProfileCapability(ctx, scope, Capability{Enabled: true})
		if err != nil {
			t.Fatalf("profile capability: %v", err)
		}
		return got.Allowed
	}

	if !allowed(child) || !allowed(limited) {
		t.Fatal("a child granted a collection with a channel it sees is not allowed")
	}
	f.exec(t, `UPDATE tv_channels SET content_rating = 'TV-MA' WHERE id = $1`, channel)
	// A child without a limit of its own has one on Live.
	if allowed(child) || allowed(limited) {
		t.Errorf("with the granted channel rated TV-MA: allowed without a ceiling %v, under PG-13 %v; want neither", allowed(child), allowed(limited))
	}
	f.exec(t, `UPDATE tv_channels SET content_rating = '', enabled = false WHERE id = $1`, channel)
	if allowed(child) {
		t.Error("a child whose only granted channel is disabled is allowed")
	}
	f.exec(t, `UPDATE tv_channels SET enabled = true WHERE id = $1`, channel)
	if !allowed(child) {
		t.Fatal("a child whose granted channel is enabled again is not allowed")
	}
	f.setCollectionChannels(t, collection)
	if allowed(child) {
		t.Error("a child whose only granted collection was emptied is allowed")
	}
}

// TestChannelListFollowsTheProfilesCollectionsDB pins the channel list's two
// narrowings. A channel whose every collection the profile hid is left out
// of the list and stays reachable and tunable by id. Asking for one
// collection's channels answers them in the collection's order, and answers
// ErrNotFound, not the whole list, for a collection the profile is not
// shown: one it hid, one that does not exist, and for a child one it was not
// granted.
func TestChannelListFollowsTheProfilesCollectionsDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	first, second, loose := f.channelID, f.addChannel(t, "Second", true, ""), f.addChannel(t, "Loose", true, "")
	shown := f.addCollection(t, "shown", second, first)
	hidden := f.addCollection(t, "hidden", loose)
	adult, child := f.addProfile(t, "adult", false), f.addProfile(t, "child", true)
	if err := f.repo.HideCollection(ctx, adult.UserID, adult.ProfileID, hidden); err != nil {
		t.Fatalf("hide: %v", err)
	}
	f.grant(t, child, shown)
	all := []string{first, second, loose}

	got := f.sees(t, adult, all...)
	want := seesAll(all...)
	want.Listed = slices.Sorted(slices.Values([]string{first, second}))
	if !reflect.DeepEqual(got, want) {
		t.Errorf("a profile that hid a collection sees %+v, want %+v: the hidden collection's channel unlisted and still reachable", got, want)
	}

	list := func(scope access.Scope, collectionID string) ([]string, error) {
		channels, _, err := f.projector.VisibleChannels(ctx, scope, ChannelQuery{CollectionID: collectionID})
		return channelIDs(channels), err
	}
	if ids, err := list(adult, shown); err != nil || !slices.Equal(ids, []string{second, first}) {
		t.Errorf("channels of a shown collection = %v, %v; want them in the collection's order", ids, err)
	}
	for name, query := range map[string]struct {
		scope        access.Scope
		collectionID string
	}{
		"a collection the profile hid":        {adult, hidden},
		"a collection that does not exist":    {adult, f.prefix + "none"},
		"a collection not granted to a child": {child, hidden},
	} {
		if ids, err := list(query.scope, query.collectionID); !errors.Is(err, ErrNotFound) {
			t.Errorf("channels of %s = %v, %v; want ErrNotFound", name, ids, err)
		}
	}
}

// afterQuery is a pgx tracer that runs do once, when the first statement
// containing match has been read to its end.
type afterQuery struct {
	match string
	do    func()
	done  bool
}

type afterQueryKey struct{}

func (a *afterQuery) TraceQueryStart(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, afterQueryKey{}, strings.Contains(data.SQL, a.match))
}

func (a *afterQuery) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryEndData) {
	if matched, _ := ctx.Value(afterQueryKey{}).(bool); matched && !a.done {
		a.done = true
		a.do()
	}
}

// TestProjectionReadsOneSnapshotDB pins that a projection is decided on one
// moment of the database. An administrator takes a child's grant back and
// then adds a channel to the collection, between the projection's read of
// the profile and its read of the collection's channels. The child must get
// what it had before or what it has after, never the added channel, which
// was at no moment in a collection granted to it.
func TestProjectionReadsOneSnapshotDB(t *testing.T) {
	f := newProjectionFixture(t)
	ctx := context.Background()
	granted, added := f.channelID, f.addChannel(t, "Added", true, "")
	collection := f.addCollection(t, "kids", granted)
	child := f.addProfile(t, "child", true)
	f.grant(t, child, collection)

	config, err := pgxpool.ParseConfig(os.Getenv("SILO_TEST_DATABASE_URL"))
	if err != nil {
		t.Fatalf("parse test database url: %v", err)
	}
	between := &afterQuery{match: "FROM user_profiles p", do: func() {
		f.grant(t, child)
		f.setCollectionChannels(t, collection, granted, added)
	}}
	config.ConnConfig.Tracer = between
	traced, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(traced.Close)

	projector := NewProjector(NewRepository(traced))
	window := func() (Guide, error) {
		return projector.GuideWindow(ctx, child, []string{granted, added}, f.start, f.start.Add(time.Hour))
	}
	// A child's first read on a server runs twice (withRatings).
	between.done = true
	if _, err := window(); err != nil {
		t.Fatalf("guide before the writes: %v", err)
	}
	between.done = false

	guide, err := window()
	if err != nil {
		t.Fatalf("guide: %v", err)
	}
	if !between.done {
		t.Fatal("the writes did not run between the projection's reads")
	}
	var rows []string
	for _, row := range guide.Rows {
		rows = append(rows, row.Channel.ID)
	}
	if !slices.Equal(rows, []string{granted}) {
		t.Errorf("guide rows = %v, want only %s: the view of the moment the projection began", rows, granted)
	}
	if got := f.sees(t, child, granted, added); !reflect.DeepEqual(got, seesAll()) {
		t.Errorf("after the writes the child sees %+v, want nothing", got)
	}
}
