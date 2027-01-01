package tv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/database/dbtest"
	"github.com/Silo-Server/silo-server/migrations"
)

// accessFixture is a lineup on a database of the test's own (the access
// mode is a server-wide row): two live sources, the fixture's scheduled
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
	if err := f.pool.QueryRow(context.Background(), `INSERT INTO access_groups (name) VALUES ($1) RETURNING id`, f.prefix+"group").Scan(&f.groupID); err != nil {
		t.Fatalf("create group: %v", err)
	}
	f.exec(t, `UPDATE users SET access_group_id = $1 WHERE id = $2`, f.groupID, f.userID)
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

func (f *accessFixture) setMode(t *testing.T, mode AccessMode) {
	t.Helper()
	f.exec(t, `INSERT INTO server_settings (key, value) VALUES ($1, $2) ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`,
		SettingAccessMode, string(mode))
	forgetLiveAnswers()
}

func (f *accessFixture) clearAllowances(t *testing.T) {
	t.Helper()
	f.exec(t, `DELETE FROM tv_access_allowances`)
	forgetLiveAnswers()
}

func (f *accessFixture) allow(t *testing.T, subject AccessSubject, targets ...AccessTarget) {
	t.Helper()
	current, err := f.repo.AllowanceSet(context.Background(), subject)
	if err != nil {
		t.Fatalf("list allowances: %v", err)
	}
	for _, a := range current.Allowances {
		targets = append(targets, a.Target)
	}
	if _, _, err := f.repo.ReplaceAllowanceSetIf(context.Background(), subject, targets, f.userID, nil); err != nil {
		t.Fatalf("allow %+v %+v: %v", subject, targets, err)
	}
	forgetLiveAnswers()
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

type matrixTarget struct {
	name   string
	target func(f *accessFixture) AccessTarget
	// reaches is the fixture's channels the target reaches.
	reaches func(f *accessFixture) []string
}

func matrixTargets() []matrixTarget {
	return []matrixTarget{
		{"all", func(*accessFixture) AccessTarget { return AccessTarget{Kind: AccessTargetAll} },
			func(f *accessFixture) []string { return f.allChannels }},
		{"source", func(f *accessFixture) AccessTarget {
			return AccessTarget{Kind: AccessTargetSource, SourceID: f.sourceID}
		},
			func(f *accessFixture) []string { return []string{f.news, f.sports, f.newsPG} }},
		{"source group", func(f *accessFixture) AccessTarget {
			return AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.sourceID, Group: "News"}
		}, func(f *accessFixture) []string { return []string{f.news, f.newsPG} }},
		{"collection", func(f *accessFixture) AccessTarget {
			return AccessTarget{Kind: AccessTargetCollection, CollectionID: f.collection}
		},
			func(f *accessFixture) []string { return []string{f.sports, f.otherNews, f.channelID} }},
	}
}

// TestAccessMatrixDB runs every combination of the access mode, an
// administrator's or a regular account's profile, adult or child, one
// allowance of the account's group, the account or the profile, each kind
// of target, and a rating ceiling or none, against what the rules say it
// reaches: rule 3 (mode and allowances), rule 4 (a child sees only its own
// collection allowances), rule 5 (a channel rated R is above PG-13, and an
// unrated live channel with no guide has nothing under it but by the
// profile's own collection allowance).
func TestAccessMatrixDB(t *testing.T) {
	f := newAccessFixture(t)
	type profile struct {
		name         string
		scope        access.Scope
		admin, child bool
	}
	profiles := []profile{{"adult", f.adult, false, false}, {"kid", f.kid, false, true},
		{"admin", f.boss, true, false}, {"admin's kid", f.bossKid, true, true}}
	subjects := []string{"group", "user", "profile"}
	cases := 0
	for _, mode := range []AccessMode{AccessEveryone, AccessRestricted} {
		f.setMode(t, mode)
		for _, p := range profiles {
			for _, from := range subjects {
				for _, target := range matrixTargets() {
					f.clearAllowances(t)
					var subject AccessSubject
					switch from {
					case "group":
						subject = AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}
					case "user":
						subject = AccessSubject{Kind: AccessSubjectUser, UserID: p.scope.UserID}
					default:
						subject = AccessSubject{Kind: AccessSubjectProfile, UserID: p.scope.UserID, ProfileID: p.scope.ProfileID}
					}
					f.allow(t, subject, target.target(f))
					// The administrator's account is in no group.
					inGroup := from != "group" || !p.admin
					for _, ceiling := range []string{"", "PG-13"} {
						scope := p.scope
						scope.MaxContentRating = ceiling
						f.exec(t, "UPDATE user_profiles SET max_content_rating = $1 WHERE user_id = $2 AND id = $3", ceiling, scope.UserID, scope.ProfileID)
						var want []string
						for _, id := range f.allChannels {
							reaches := slices.Contains(target.reaches(f), id) && inGroup
							rule3 := mode == AccessEveryone || p.admin || reaches
							own := from == "profile" && target.name == "collection" && slices.Contains(target.reaches(f), id)
							rule4 := !p.child || own
							rule5 := ceiling == "" || id == f.channelID || id == f.newsPG || id == f.otherNews && own
							if rule3 && rule4 && rule5 {
								want = append(want, id)
							}
						}
						name := fmt.Sprintf("%s/%s/%s allows %s/ceiling %q", mode, p.name, from, target.name, ceiling)
						got := f.seen(t, scope)
						if !slices.Equal(got, want) {
							t.Errorf("%s: sees %v, want %v", name, got, want)
						}
						capability, err := f.projector.ProfileCapability(context.Background(), scope, Capability{})
						if err != nil || capability.Allowed != (len(want) > 0) {
							t.Errorf("%s: allowed %v, %v; want %v", name, capability.Allowed, err, len(want) > 0)
						}
						f.explainAgrees(t, name, scope, want)
						cases++
					}
				}
			}
		}
	}
	t.Logf("%d cases", cases)
}

// explainAgrees checks that the explanation says of each channel what the
// lineup shows.
func (f *accessFixture) explainAgrees(t *testing.T, name string, scope access.Scope, visible []string) {
	t.Helper()
	for _, id := range f.allChannels {
		explained, err := f.projector.ExplainAccess(context.Background(), scope, id)
		if err != nil {
			t.Fatalf("%s: explain %s: %v", name, id, err)
		}
		if explained.Channel.Visible != slices.Contains(visible, id) {
			t.Errorf("%s: explanation of %s says visible %v: %+v", name, id, explained.Channel.Visible, explained.Channel.Rules)
		}
	}
}

// TestAccessIsTheUnionOfGroupUserAndProfileDB: a profile reaches what its
// group's, its account's and its own allowances reach together, and
// another profile of the account does not have the first one's own.
func TestAccessIsTheUnionOfGroupUserAndProfileDB(t *testing.T) {
	f := newAccessFixture(t)
	f.setMode(t, AccessRestricted)
	f.allow(t, AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}, AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.other, Group: "News"})
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.sourceID, Group: "Sports"})
	f.allow(t, AccessSubject{Kind: AccessSubjectProfile, UserID: f.userID, ProfileID: f.adult.ProfileID},
		AccessTarget{Kind: AccessTargetCollection, CollectionID: f.collection})
	second := f.addProfile(t, "second", false)
	want := []string{f.channelID, f.sports, f.otherNews}
	slices.Sort(want)
	if got := f.seen(t, f.adult); !slices.Equal(got, want) {
		t.Errorf("the adult sees %v, want %v", got, want)
	}
	want = []string{f.sports, f.otherNews}
	slices.Sort(want)
	if got := f.seen(t, second); !slices.Equal(got, want) {
		t.Errorf("the account's other profile sees %v, want %v (its group's and its account's only)", got, want)
	}
	explained, err := f.projector.ExplainAccess(context.Background(), f.adult, f.otherNews)
	if err != nil || len(explained.Allowances) != 3 || !explained.Channel.Visible {
		t.Fatalf("explain: %+v, %v", explained, err)
	}
	for _, rule := range explained.Channel.Rules {
		if rule.Rule == "access_mode" && (rule.Reason != "allowance" || len(rule.Via) != 2) {
			t.Errorf("rule 3 passed by %+v; want the group's source group and the profile's collection", rule.Via)
		}
	}
	// The profile changed after the request resolved its scope.
	f.exec(t, "UPDATE user_profiles SET max_content_rating = 'PG-13' WHERE user_id = $1 AND id = $2", f.userID, f.adult.ProfileID)
	explained, err = f.projector.ExplainAccess(t.Context(), f.adult, f.sports)
	if err != nil || explained.Channel.Visible || explained.Channels != 2 {
		t.Errorf("expected the current profile ceiling to hide Sports: %+v, %v", explained, err)
	}
	// A scope policy sets a stricter ceiling than the profile's own, or the
	// only one: the explanation says what the lineup shows under it.
	for _, own := range []string{"", "R"} {
		f.exec(t, "UPDATE user_profiles SET max_content_rating = $3 WHERE user_id = $1 AND id = $2", f.userID, f.adult.ProfileID, own)
		scope := f.adult
		scope.MaxContentRating = "PG-13"
		f.explainAgrees(t, "a policy's ceiling over "+own, scope, f.seen(t, scope))
	}
	// The live switch changes during the explanation. The lineup and the
	// verdict for the channel must reflect the same state.
	var offered atomic.Bool
	t.Cleanup(SetLiveChannelsOffered(func(context.Context) bool { return offered.Swap(true) }))
	explained, err = f.projector.ExplainAccess(t.Context(), f.adult, f.otherNews)
	if err != nil || explained.Channel.Visible || explained.Channels != 1 {
		t.Errorf("expected only the scheduled channel with live off: %+v, %v", explained, err)
	}
}

// TestUnratedLiveChannelsAreCountedDB: the live channels without a rating
// that viewers have: not one that is off, one of a source that is off, or a
// scheduled channel.
func TestUnratedLiveChannelsAreCountedDB(t *testing.T) {
	f := newAccessFixture(t)
	count := func(want int) {
		t.Helper()
		if n, err := f.repo.UnratedLiveChannels(t.Context()); err != nil || n != want {
			t.Errorf("%d unrated live channels, %v; want %d", n, err, want)
		}
	}
	count(2)
	f.exec(t, `UPDATE tv_channels SET enabled = false WHERE id = $1`, f.news)
	count(1)
	f.exec(t, `UPDATE tv_sources SET enabled = false WHERE id = $1`, f.other)
	count(0)
}

// TestGuideRatedLiveChannelsAreCountedDB: of the live channels viewers have,
// those whose guide gives a program that has not ended a rating the server
// can read. None is 0: no guide rates anything.
func TestGuideRatedLiveChannelsAreCountedDB(t *testing.T) {
	f := newAccessFixture(t)
	count := func(when string, want int) {
		t.Helper()
		f.repo.rated.held.Store(nil) // as after ratedAheadFresh
		if n, err := f.repo.GuideRatedLiveChannels(t.Context()); err != nil || n != want {
			t.Errorf("%s: %d live channels rated by their guide, %v; want %d", when, n, err, want)
		}
	}
	program := func(channelID, rating string, ends time.Duration) {
		t.Helper()
		end := time.Now().UTC().Add(ends)
		if _, err := f.repo.CreateProgram(t.Context(), Program{ChannelID: channelID, StartAt: end.Add(-time.Hour), EndAt: end, Title: "Show",
			Rating: rating, Origin: ProgramOriginXMLTV}); err != nil {
			t.Fatal(err)
		}
	}
	program(f.news, "", time.Hour)
	program(f.news, "PG", -time.Hour)
	program(f.otherNews, "no rating anyone knows", time.Hour)
	count("a guide that rates nothing ahead", 0)
	program(f.news, "PG", 30*time.Hour)
	program(f.news, "R", 40*time.Hour)
	count("a rated program tomorrow", 1)
	f.exec(t, `UPDATE tv_channels SET enabled = false WHERE id = $1`, f.news)
	count("its channel turned off", 0)
}

// TestRestrictedWithNoAllowanceFailsClosedDB: switched to restricted with
// no allowance, a regular profile has no Live TV at all and every read by
// id answers as for a channel that does not exist; an administrator's
// profile still sees every channel.
func TestRestrictedWithNoAllowanceFailsClosedDB(t *testing.T) {
	f := newAccessFixture(t)
	f.setMode(t, AccessRestricted)
	if got := f.seen(t, f.adult); len(got) != 0 {
		t.Errorf("a regular profile sees %v with no allowance", got)
	}
	if capability, err := f.projector.ProfileCapability(context.Background(), f.adult, Capability{}); err != nil || capability.Allowed {
		t.Errorf("capability %+v, %v; want not allowed", capability, err)
	}
	if err := f.projector.SetFavorite(context.Background(), f.adult, f.news, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("a favorite of a profile with no Live TV: %v, want ErrNotFound", err)
	}
	if got := f.seen(t, f.boss); !slices.Equal(got, f.allChannels) {
		t.Errorf("an administrator's profile sees %v, want every channel", got)
	}
	if counts, err := f.repo.RestrictedAccessCounts(context.Background()); err != nil || counts.Accounts != 0 || counts.Administrators < 1 {
		t.Errorf("counts %+v, %v; want no account and the administrators", counts, err)
	}
	f.allow(t, AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}, AccessTarget{Kind: AccessTargetSource, SourceID: f.other})
	if counts, err := f.repo.RestrictedAccessCounts(context.Background()); err != nil || counts.Accounts != 1 {
		t.Errorf("counts %+v, %v; want the group's one account", counts, err)
	}
}

// TestADeniedChannelReadsAsMissingDB: for a profile that may not reach a
// channel, every read by its id answers exactly as for an id no channel
// has, and costs the same statements.
func TestADeniedChannelReadsAsMissingDB(t *testing.T) {
	f := newAccessFixture(t)
	f.setMode(t, AccessRestricted)
	// News of source A only: the collection holds none of it.
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.sourceID, Group: "News"})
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

// TestAllowancesGoWithWhatTheyNameDB: deleting a group, an account, a
// profile, a source or a collection deletes the allowances that name it; a
// group a source stops listing keeps its allowance, which reaches it again
// when the source lists a group of exactly that text.
func TestAllowancesGoWithWhatTheyNameDB(t *testing.T) {
	f := newAccessFixture(t)
	f.setMode(t, AccessRestricted)
	count := func() int {
		var n int
		if err := f.pool.QueryRow(context.Background(), `SELECT count(*) FROM tv_access_allowances`).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	group := AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.sourceID, Group: "News"}
	f.allow(t, AccessSubject{Kind: AccessSubjectProfile, UserID: f.userID, ProfileID: f.adult.ProfileID}, group)
	if got := f.seen(t, f.adult); !slices.Equal(got, sortedIDs(f.news, f.newsPG)) {
		t.Fatalf("sees %v", got)
	}
	// The group goes from the source (renamed upstream) and comes back.
	f.exec(t, `UPDATE tv_channels SET source_group = 'Headlines' WHERE source_id = $1 AND source_group = 'News'`, f.sourceID)
	if got := f.seen(t, f.adult); len(got) != 0 || count() != 1 {
		t.Errorf("with the group gone: sees %v, %d allowances; want nothing and the allowance kept", got, count())
	}
	set, err := f.repo.AllowanceSet(context.Background(), AccessSubject{Kind: AccessSubjectProfile, UserID: f.userID, ProfileID: f.adult.ProfileID})
	if err != nil || len(set.Allowances) != 1 || set.Allowances[0].Channels != 0 {
		t.Errorf("the kept allowance reads %+v, %v; want 0 channels", set.Allowances, err)
	}
	f.exec(t, `UPDATE tv_channels SET source_group = 'News' WHERE source_id = $1 AND source_group = 'Headlines'`, f.sourceID)
	if got := f.seen(t, f.adult); !slices.Equal(got, sortedIDs(f.news, f.newsPG)) {
		t.Errorf("with the group back: sees %v", got)
	}
	// A group of other text, even one that shows the same, is not it.
	f.exec(t, `UPDATE tv_channels SET source_group = 'News ' WHERE id = $1`, f.news)
	if got := f.seen(t, f.adult); !slices.Equal(got, []string{f.newsPG}) {
		t.Errorf("a group stored as other text: sees %v, want only the channel whose text matches", got)
	}

	f.clearAllowances(t)
	kept := f.addAccount(t)
	f.allow(t, AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}, AccessTarget{Kind: AccessTargetAll})
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: kept}, AccessTarget{Kind: AccessTargetSource, SourceID: f.other})
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, AccessTarget{Kind: AccessTargetCollection, CollectionID: f.collection})
	f.allow(t, AccessSubject{Kind: AccessSubjectProfile, UserID: f.userID, ProfileID: f.kid.ProfileID}, AccessTarget{Kind: AccessTargetSource, SourceID: f.sourceID})
	for _, step := range []struct {
		name, statement string
		arg             any
		left            int
	}{
		{"the profile", `DELETE FROM user_profiles WHERE id = $1`, f.kid.ProfileID, 3},
		{"the collection", `DELETE FROM tv_collections WHERE id = $1`, f.collection, 2},
		{"the source", `DELETE FROM tv_sources WHERE id = $1`, f.other, 1},
		{"the group", `DELETE FROM access_groups WHERE id = $1`, f.groupID, 0},
	} {
		f.exec(t, step.statement, step.arg)
		if n := count(); n != step.left {
			t.Errorf("after deleting %s: %d allowances, want %d", step.name, n, step.left)
		}
	}
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: kept}, AccessTarget{Kind: AccessTargetAll})
	f.exec(t, `DELETE FROM users WHERE id = $1`, kept)
	if n := count(); n != 0 {
		t.Errorf("after deleting the account: %d allowances", n)
	}
}

func sortedIDs(ids ...string) []string {
	ids = slices.Clone(ids)
	slices.Sort(ids)
	return ids
}

// TestAllowanceWritesAreCheckedDB: a write refuses, at its place, a target
// it cannot allow, and changes nothing.
func TestAllowanceWritesAreCheckedDB(t *testing.T) {
	f := newAccessFixture(t)
	subject := AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}
	f.allow(t, subject, AccessTarget{Kind: AccessTargetAll})
	long := make([]byte, MaxAllowanceGroupBytes+1)
	for i := range long {
		long[i] = 'x'
	}
	for _, c := range []struct {
		name    string
		targets []AccessTarget
		index   int
	}{
		{"an unknown kind", []AccessTarget{{Kind: "everything"}}, 0},
		{"every channel with a source", []AccessTarget{{Kind: AccessTargetAll, SourceID: f.sourceID}}, 0},
		{"a source that does not exist", []AccessTarget{{Kind: AccessTargetAll}, {Kind: AccessTargetSource, SourceID: "nope"}}, 1},
		{"the scheduled source", []AccessTarget{{Kind: AccessTargetSource, SourceID: ScheduledSourceID}}, 0},
		{"a source with a group", []AccessTarget{{Kind: AccessTargetSource, SourceID: f.sourceID, Group: "News"}}, 0},
		{"a source group with no group", []AccessTarget{{Kind: AccessTargetSourceGroup, SourceID: f.sourceID}}, 0},
		{"a group too long", []AccessTarget{{Kind: AccessTargetSourceGroup, SourceID: f.sourceID, Group: string(long)}}, 0},
		{"a collection that does not exist", []AccessTarget{{Kind: AccessTargetCollection, CollectionID: "nope"}}, 0},
		{"a target twice", []AccessTarget{{Kind: AccessTargetSource, SourceID: f.other}, {Kind: AccessTargetSource, SourceID: f.other}}, 1},
	} {
		_, _, err := f.repo.ReplaceAllowanceSetIf(context.Background(), subject, c.targets, f.userID, nil)
		refused, ok := errors.AsType[*AllowanceError](err)
		if !ok || refused.Index != c.index || !errors.Is(err, ErrInvalidInput) {
			t.Errorf("%s: %v, want refused at %d", c.name, err, c.index)
		}
	}
	if _, _, err := f.repo.ReplaceAllowanceSetIf(context.Background(), AccessSubject{Kind: AccessSubjectGroup, GroupID: -1}, nil, f.userID, nil); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown group: %v, want ErrNotFound", err)
	}
	set, err := f.repo.AllowanceSet(context.Background(), subject)
	if err != nil || len(set.Allowances) != 1 || set.Allowances[0].Target.Kind != AccessTargetAll {
		t.Errorf("after the refusals: %+v, %v; want the one allowance", set.Allowances, err)
	}
	// Kept allowances keep who gave them and when.
	first := set.Allowances[0].GrantedAt
	before, after, err := f.repo.ReplaceAllowanceSetIf(context.Background(), subject, []AccessTarget{{Kind: AccessTargetAll}, {Kind: AccessTargetSource, SourceID: f.other}}, f.adminID, nil)
	if err != nil || len(before.Allowances) != 1 || len(after.Allowances) != 2 || !after.Allowances[0].GrantedAt.Equal(first) || *after.Allowances[0].GrantedByUserID != f.userID || *after.Allowances[1].GrantedByUserID != f.adminID {
		t.Errorf("replace: %+v -> %+v, %v", before, after, err)
	}
}

// TestEveryoneModeIgnoresAllowancesDB: in everyone mode an account's or a
// group's allowances change nothing a profile sees, nor its revision.
func TestEveryoneModeIgnoresAllowancesDB(t *testing.T) {
	f := newAccessFixture(t)
	before := f.revision(t, f.adult)
	seenBefore := f.seen(t, f.adult)
	f.allow(t, AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}, AccessTarget{Kind: AccessTargetSource, SourceID: f.other})
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.sourceID, Group: "News"})
	if after := f.revision(t, f.adult); after != before {
		t.Errorf("the revision moved from %s to %s", before, after)
	}
	if got := f.seen(t, f.adult); !slices.Equal(got, seenBefore) || !slices.Equal(got, f.allChannels) {
		t.Errorf("sees %v, want every channel", got)
	}
	// A stored mode this server does not know is restricted.
	f.setMode(t, "sometimes")
	if got := f.seen(t, f.adult); !slices.Equal(got, sortedIDs(f.news, f.newsPG, f.otherNews)) {
		t.Errorf("an unknown mode: sees %v, want what the allowances reach", got)
	}
}

// TestRestrictedReadsCostWhatEveryoneReadsCostDB: each read of a profile's
// channels (a guide page, the channel list, On Now, live access to one
// channel, the capability) runs the statements in restricted mode that it
// runs in everyone, allowances or not, and one that sees no channel runs no
// more, with one exception: live access asks whether the channel is in an
// allowed collection, one statement, as it does for a child's grant. The
// counts are logged for the record.
func TestRestrictedReadsCostWhatEveryoneReadsCostDB(t *testing.T) {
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
	type costs struct{ everyone, none, some, admin int64 }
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
		got[i].everyone = cost(i, f.adult)
	}
	f.setMode(t, AccessRestricted)
	for i := range reads {
		got[i].none = cost(i, f.adult)
	}
	f.allow(t, AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}, AccessTarget{Kind: AccessTargetSource, SourceID: f.other})
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, AccessTarget{Kind: AccessTargetCollection, CollectionID: f.collection})
	for i := range reads {
		got[i].some, got[i].admin = cost(i, f.adult), cost(i, f.boss)
	}
	// What each read costs, exactly: a change of cost changes it
	// too. Restricted with allowances costs what everyone costs but where
	// noted; live access asks once more whether the channel is in an allowed
	// collection, the statement a child's grant already costs.
	want := map[string]costs{
		"a guide page":             {everyone: 7, none: 6, some: 7, admin: 7},
		"the channel list":         {everyone: 6, none: 6, some: 6, admin: 6},
		"On Now":                   {everyone: 7, none: 6, some: 7, admin: 7},
		"live access to a channel": {everyone: 5, none: 4, some: 6, admin: 5},
		"the capability":           {everyone: 6, none: 6, some: 6, admin: 6},
	}
	for i, c := range got {
		t.Logf("%s: %d statements in everyone; restricted: %d with allowances, %d for an administrator, %d with none",
			reads[i].name, c.everyone, c.some, c.admin, c.none)
		if c != want[reads[i].name] {
			t.Errorf("%s ran %+v statements, want %+v", reads[i].name, c, want[reads[i].name])
		}
	}
}

// TestALostAllowanceLeavesTheCacheWithinItsBoundDB: a cached lineup that
// shows a channel an allowance no longer reaches is dropped by the
// allowance write's cue at once, and without a cue it is served no longer
// than LineupCacheTTL.
func TestALostAllowanceLeavesTheCacheWithinItsBoundDB(t *testing.T) {
	// The bound the contract states; the steps below follow the constant.
	if LineupCacheTTL > 30*time.Second {
		t.Fatalf("LineupCacheTTL is %v, past the 30 s the contract states", LineupCacheTTL)
	}
	f := newAccessFixture(t)
	f.setMode(t, AccessRestricted)
	now := time.Now()
	f.projector.EnableLineupCache()
	f.projector.cache.now = func() time.Time { return now }
	user := AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}
	f.allow(t, user, AccessTarget{Kind: AccessTargetSource, SourceID: f.other})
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
	if _, _, err := f.repo.ReplaceAllowanceSetIf(context.Background(), user, nil, f.userID, nil); err != nil {
		t.Fatal(err)
	}
	// No cue: served from the cache until the bound, not after it.
	now = now.Add(LineupCacheTTL - time.Second)
	if !lists() {
		t.Log("the cache let the view go before its bound")
	}
	now = now.Add(time.Second)
	if lists() {
		t.Errorf("a now-denied channel is listed %v after the allowance was removed", LineupCacheTTL)
	}
	// With the cue an allowance write publishes (a profile's: views).
	f.allow(t, user, AccessTarget{Kind: AccessTargetSource, SourceID: f.other})
	f.projector.Drop(DropViews)
	if !lists() {
		t.Fatal("the allowed channel is not listed again")
	}
	if _, _, err := f.repo.ReplaceAllowanceSetIf(context.Background(), user, nil, f.userID, nil); err != nil {
		t.Fatal(err)
	}
	f.projector.Drop(CueDropOf(EventGuideChanged, mustJSON(t, Cue{})))
	if lists() {
		t.Error("a now-denied channel is listed after the cue")
	}
	// The mode's and a group's cue drop the views too.
	if drop := CueDropOf(EventGuideChanged, mustJSON(t, Cue{Access: true})); drop != DropViews {
		t.Errorf("an access cue drops %v, want the views", drop)
	}
}

// TestALostAllowanceEndsLiveAccessDB: live access, which a running session
// asks on every fetch, refuses a channel once the allowance that reached
// it is gone, the account leaves the group that held it, or the mode
// turns restricted: at once after a cue, within liveAccessFresh without.
func TestALostAllowanceEndsLiveAccessDB(t *testing.T) {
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
		t.Fatalf("everyone: %v", err)
	}
	f.exec(t, `INSERT INTO server_settings (key, value) VALUES ($1, 'restricted') ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, SettingAccessMode)
	f.projector.Drop(DropViews) // the mode's cue
	if err := ask(); !errors.Is(err, ErrNotFound) {
		t.Errorf("restricted with no allowance: %v, want ErrNotFound", err)
	}
	f.allow(t, AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}, AccessTarget{Kind: AccessTargetSource, SourceID: f.other})
	if err := ask(); err != nil {
		t.Fatalf("allowed through the group: %v", err)
	}
	f.exec(t, `UPDATE users SET access_group_id = NULL WHERE id = $1`, f.userID)
	f.projector.Drop(DropViews) // the account write's cue
	if err := ask(); !errors.Is(err, ErrNotFound) {
		t.Errorf("out of the group: %v, want ErrNotFound", err)
	}
	// The account's own allowance needs no group.
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, AccessTarget{Kind: AccessTargetAll})
	if err := ask(); err != nil {
		t.Fatalf("allowed through the account, in no group: %v", err)
	}
	f.exec(t, `DELETE FROM tv_access_allowances WHERE user_id = $1 AND profile_id IS NULL`, f.userID)
	f.projector.Drop(DropViews) // the allowance write's cue
	if err := ask(); !errors.Is(err, ErrNotFound) {
		t.Errorf("the account's allowance taken away: %v, want ErrNotFound", err)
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

// newAdminReadsFixture holds an allowance of each kind of subject: the
// group's source A, the account's group News of A and every channel, the
// child's collection, and the adult's group News of B.
func newAdminReadsFixture(t *testing.T) (f *accessFixture, group, user, kid, adult AccessSubject) {
	t.Helper()
	f = newAccessFixture(t)
	group = AccessSubject{Kind: AccessSubjectGroup, GroupID: f.groupID}
	user = AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}
	kid = AccessSubject{Kind: AccessSubjectProfile, UserID: f.userID, ProfileID: f.kid.ProfileID}
	adult = AccessSubject{Kind: AccessSubjectProfile, UserID: f.userID, ProfileID: f.adult.ProfileID}
	f.allow(t, group, AccessTarget{Kind: AccessTargetSource, SourceID: f.sourceID})
	f.allow(t, user, AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.sourceID, Group: "News"}, AccessTarget{Kind: AccessTargetAll})
	f.allow(t, kid, AccessTarget{Kind: AccessTargetCollection, CollectionID: f.collection})
	f.allow(t, adult, AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.other, Group: "News"})
	return f, group, user, kid, adult
}

// TestWhoReachesASourceOrACollectionDB: who reaches a source or a
// collection is each subject with the allowances that reach any of its
// channels, whole or in part.
func TestWhoReachesASourceOrACollectionDB(t *testing.T) {
	f, group, user, kid, adult := newAdminReadsFixture(t)

	reach, err := f.repo.ReachOf(context.Background(), f.sourceID, "", nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	got := map[AccessSubjectKey]AccessReachItem{}
	for _, item := range reach.Items {
		got[item.Subject.Key()] = item
	}
	if reach.Channels != 3 || len(reach.Items) != 3 || !got[group.Key()].Whole || !got[user.Key()].Whole || len(got[user.Key()].Via) != 2 {
		t.Errorf("who reaches source A: %d channels, %+v", reach.Channels, reach.Items)
	}
	if item, ok := got[kid.Key()]; !ok || item.Whole {
		t.Errorf("the child reaches part of source A through its collection: %+v", item)
	}
	reach, err = f.repo.ReachOf(context.Background(), "", f.collection, nil, 50)
	if err != nil {
		t.Fatal(err)
	}
	got = map[AccessSubjectKey]AccessReachItem{}
	for _, item := range reach.Items {
		got[item.Subject.Key()] = item
	}
	if reach.Channels != 3 || !got[kid.Key()].Whole || got[group.Key()].Whole || got[adult.Key()].Whole || !got[user.Key()].Whole {
		t.Errorf("who reaches the collection: %d channels, %+v", reach.Channels, reach.Items)
	}
	if _, err := f.repo.ReachOf(context.Background(), "no-such-source", "", nil, 50); !errors.Is(err, ErrNotFound) {
		t.Errorf("an unknown source: %v", err)
	}
	f.checkReachPages(t, user, kid)
}

func (f *accessFixture) checkReachPages(t *testing.T, user, kid AccessSubject) {
	t.Helper()
	// On the second page an unrelated profile sorts before the child.
	// News and the Sports collection cover the source. A collection containing
	// the News channels overlaps that group and cannot replace Sports.
	news := f.addCollection(t, "just-news", f.news, f.newsPG)
	f.allow(t, kid, AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.sourceID, Group: "News"})
	f.allow(t, user, AccessTarget{Kind: AccessTargetCollection, CollectionID: news})
	f.exec(t, "DELETE FROM tv_access_allowances WHERE user_id = $1 AND target = 'all'", f.userID)
	f.setMode(t, AccessRestricted)
	first, err := f.repo.ReachOf(t.Context(), f.sourceID, "", nil, 2)
	if err != nil || first.Mode != AccessRestricted || len(first.Items) != 2 || !first.More || first.Items[1].Subject.AccessSubject != user || first.Items[1].Whole || len(first.Items[1].Via) != 2 {
		t.Fatalf("overlapping allowances on the first page: %+v, %v", first, err)
	}
	after := first.Items[1].Subject.Key()
	last, err := f.repo.ReachOf(t.Context(), f.sourceID, "", &after, 2)
	if err != nil || last.More || len(last.Items) != 1 || last.Items[0].Subject.AccessSubject != kid || !last.Items[0].Whole || len(last.Items[0].Via) != 2 {
		t.Errorf("a group and a collection together on the last page: %+v, %v", last, err)
	}
	f.allow(t, user, AccessTarget{Kind: AccessTargetAll})
	f.exec(t, "UPDATE tv_sources SET enabled = false WHERE id = $1", f.sourceID)
	reach, err := f.repo.ReachOf(context.Background(), f.sourceID, "", nil, 50)
	if err != nil || reach.Channels != 0 || len(reach.Items) != 2 || reach.Items[0].Whole || reach.Items[1].Whole {
		t.Errorf("a disabled source should list its source and all allowances without full coverage: %+v, %v", reach, err)
	}
}

// TestAnAllowanceOfEveryChannelStillNeedsAChannelDB: in restricted mode a
// profile allowed every channel may use Live TV only while it sees one; with
// every channel off it is refused as a profile with no allowance is, and
// its writes too. So is an administrator's profile, and any in everyone mode.
func TestAnAllowanceOfEveryChannelStillNeedsAChannelDB(t *testing.T) {
	f := newAccessFixture(t)
	ctx := context.Background()
	f.setMode(t, AccessRestricted)
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, AccessTarget{Kind: AccessTargetAll})
	if capability, err := f.projector.ProfileCapability(ctx, f.adult, Capability{}); err != nil || !capability.Allowed {
		t.Fatalf("allowed every channel: %+v, %v", capability, err)
	}
	f.exec(t, `UPDATE tv_channels SET enabled = false`)
	if capability, err := f.projector.ProfileCapability(ctx, f.adult, Capability{}); err != nil || capability.Allowed {
		t.Errorf("every channel off, restricted: %+v, %v; want not allowed", capability, err)
	}
	if err := f.projector.SetCollectionHidden(ctx, f.adult, f.collection, true); !errors.Is(err, ErrNotFound) {
		t.Errorf("a write of a profile that sees nothing: %v, want ErrNotFound", err)
	}
	if capability, err := f.projector.ProfileCapability(ctx, f.boss, Capability{}); err != nil || capability.Allowed {
		t.Errorf("an administrator's profile with every channel off: %+v, %v; want not allowed", capability, err)
	}
	f.setMode(t, AccessEveryone)
	if capability, err := f.projector.ProfileCapability(ctx, f.adult, Capability{}); err != nil || capability.Allowed {
		t.Errorf("every channel off, everyone mode: %+v, %v; want not allowed", capability, err)
	}
}

// TestLosingTheLastChannelOfAnUnlistedCollectionIsToldDB: an account can be
// allowed a collection its profiles are not shown. An edit that empties it
// takes an adult's last channel, and that profile is told at once. A child of
// the account sees nothing of it and is told nothing.
func TestLosingTheLastChannelOfAnUnlistedCollectionIsToldDB(t *testing.T) {
	f := newAccessFixture(t)
	f.setMode(t, AccessRestricted)
	f.exec(t, `UPDATE tv_collections SET default_visible = false WHERE id = $1`, f.collection)
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, AccessTarget{Kind: AccessTargetCollection, CollectionID: f.collection})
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

// TestTVAccessUpgradeCopiesPendingGrantDB runs the actual migration in a
// second connection while an older server is replacing a grant. The new
// table must contain the replacement as soon as the upgrade commits.
func TestTVAccessUpgradeCopiesPendingGrantDB(t *testing.T) {
	f := newAccessFixture(t)
	ctx, cancel := context.WithTimeout(t.Context(), 15*time.Second)
	defer cancel()
	sql, err := migrations.FS.ReadFile("sql/20261211120000_add_tv_access_allowances.sql")
	if err != nil {
		t.Fatal(err)
	}
	up, down, _ := strings.Cut(string(sql), "-- +goose Down")
	if _, err := f.pool.Exec(ctx, down); err != nil {
		t.Fatal(err)
	}
	next := f.addCollection(t, "replacement", f.news)
	const grant = "INSERT INTO tv_profile_collection_grants (user_id, profile_id, collection_id) VALUES ($1, $2, $3)"
	f.exec(t, grant, f.userID, f.kid.ProfileID, f.collection)
	writer, err := f.pool.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = writer.Rollback(context.Background()) }()
	if _, err := writer.Exec(ctx, "DELETE FROM tv_profile_collection_grants WHERE profile_id = $1", f.kid.ProfileID); err != nil {
		t.Fatal(err)
	}
	if _, err := writer.Exec(ctx, grant, f.userID, f.kid.ProfileID, next); err != nil {
		t.Fatal(err)
	}

	migrator, err := f.pool.Acquire(ctx)
	if err != nil {
		t.Fatal(err)
	}
	pid := migrator.Conn().PgConn().PID()
	done := make(chan error, 1)
	go func() {
		defer migrator.Release()
		done <- pgx.BeginFunc(ctx, migrator, func(tx pgx.Tx) error {
			_, err := tx.Exec(ctx, up)
			return err
		})
	}()
	// Until the migration waits on this connection its copy might still
	// be ahead of us, and a broken upgrade could pass by chance.
	for {
		select {
		case err := <-done:
			t.Fatalf("upgrade finished while the grant was pending: %v", err)
		default:
		}
		var blocked bool
		if err := writer.QueryRow(ctx, "SELECT pg_backend_pid() = ANY(pg_blocking_pids($1))", pid).Scan(&blocked); err != nil {
			t.Fatal(err)
		}
		if blocked {
			break
		}
	}
	if err := writer.Commit(ctx); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	set, err := f.repo.AllowanceSet(ctx, AccessSubject{Kind: AccessSubjectProfile, UserID: f.userID, ProfileID: f.kid.ProfileID})
	if err != nil || len(set.Allowances) != 1 || set.Allowances[0].Target.CollectionID != next {
		t.Fatalf("upgraded allowances %v (%v), want only the newly granted collection %s", set.Allowances, err, next)
	}
}

// TestGrantsTableFollowsProfileCollectionAllowancesDB: during a rolling
// update a server of the build before reads and writes
// tv_profile_collection_grants. A grant it writes or removes is the
// profile's collection allowance, a profile collection allowance this build
// writes or removes is its grant, and no other allowance is one.
func TestGrantsTableFollowsProfileCollectionAllowancesDB(t *testing.T) {
	f := newAccessFixture(t)
	ctx := context.Background()
	grants := func() []string {
		t.Helper()
		rows, err := f.pool.Query(ctx, `SELECT user_id::text || '/' || profile_id || '/' || collection_id FROM tv_profile_collection_grants ORDER BY 1`)
		if err != nil {
			t.Fatal(err)
		}
		out, err := pgx.CollectRows(rows, pgx.RowTo[string])
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	allowed := func(scope access.Scope) []AccessTarget {
		t.Helper()
		set, err := f.repo.AllowanceSet(ctx, AccessSubject{Kind: AccessSubjectProfile, UserID: scope.UserID, ProfileID: scope.ProfileID})
		if err != nil {
			t.Fatal(err)
		}
		out := make([]AccessTarget, len(set.Allowances))
		for i, a := range set.Allowances {
			out[i] = a.Target
		}
		return out
	}
	collection := AccessTarget{Kind: AccessTargetCollection, CollectionID: f.collection}
	grant := func(scope access.Scope) string {
		return fmt.Sprintf("%d/%s/%s", scope.UserID, scope.ProfileID, f.collection)
	}

	// The build before grants the child the collection, then takes it away.
	f.exec(t, `INSERT INTO tv_profile_collection_grants (user_id, profile_id, collection_id, granted_by_user_id) VALUES ($1, $2, $3, $4)`,
		f.kid.UserID, f.kid.ProfileID, f.collection, f.adminID)
	if got := allowed(f.kid); !slices.Equal(got, []AccessTarget{collection}) {
		t.Errorf("after an earlier build's grant, the child's allowances %+v, want the collection", got)
	}
	f.exec(t, `DELETE FROM tv_profile_collection_grants WHERE profile_id = $1`, f.kid.ProfileID)
	if got := allowed(f.kid); len(got) != 0 {
		t.Errorf("after an earlier build removed the grant, the child's allowances %+v, want none", got)
	}

	// This build allows the adult the collection; an account's collection
	// allowance and a source allowance are no grant.
	f.allow(t, AccessSubject{Kind: AccessSubjectProfile, UserID: f.adult.UserID, ProfileID: f.adult.ProfileID}, collection)
	f.allow(t, AccessSubject{Kind: AccessSubjectUser, UserID: f.userID}, collection, AccessTarget{Kind: AccessTargetSource, SourceID: f.sourceID})
	if got := grants(); !slices.Equal(got, []string{grant(f.adult)}) {
		t.Errorf("after this build's allowances, the grants %v, want the adult's collection", got)
	}
	if _, _, err := f.repo.ReplaceAllowanceSetIf(ctx, AccessSubject{Kind: AccessSubjectProfile, UserID: f.adult.UserID, ProfileID: f.adult.ProfileID},
		nil, f.adminID, nil); err != nil {
		t.Fatal(err)
	}
	if got := grants(); len(got) != 0 {
		t.Errorf("after this build removed the allowance, the grants %v, want none", got)
	}

	// A grant changed in place (as deleting the admin who gave it nulls its
	// giver) changes its allowance in place: the same row, the same id. And
	// the other way.
	f.exec(t, `INSERT INTO tv_profile_collection_grants (user_id, profile_id, collection_id, granted_by_user_id) VALUES ($1, $2, $3, $4)`,
		f.adult.UserID, f.adult.ProfileID, f.collection, f.adminID)
	row := func() (id int64, by *int) {
		t.Helper()
		if err := f.pool.QueryRow(ctx, `SELECT id, granted_by_user_id FROM tv_access_allowances
			WHERE user_id = $1 AND profile_id = $2 AND target = 'collection' AND collection_id = $3`,
			f.adult.UserID, f.adult.ProfileID, f.collection).Scan(&id, &by); err != nil {
			t.Fatal(err)
		}
		return id, by
	}
	before, _ := row()
	f.exec(t, `UPDATE tv_profile_collection_grants SET granted_by_user_id = NULL WHERE profile_id = $1`, f.adult.ProfileID)
	if after, by := row(); after != before || by != nil {
		t.Errorf("after the grant's giver was nulled, the allowance is row %d given by %v, want row %d given by nobody", after, by, before)
	}
	f.exec(t, `UPDATE tv_access_allowances SET granted_by_user_id = $1 WHERE id = $2`, f.adminID, before)
	var by *int
	if err := f.pool.QueryRow(ctx, `SELECT granted_by_user_id FROM tv_profile_collection_grants WHERE profile_id = $1`, f.adult.ProfileID).Scan(&by); err != nil || by == nil || *by != f.adminID {
		t.Errorf("after the allowance's giver was set, the grant's giver %v (%v), want %d", by, err, f.adminID)
	}
	f.exec(t, `DELETE FROM tv_profile_collection_grants WHERE profile_id = $1`, f.adult.ProfileID)

	// Deleting the collection takes both with it.
	f.allow(t, AccessSubject{Kind: AccessSubjectProfile, UserID: f.kid.UserID, ProfileID: f.kid.ProfileID}, collection)
	f.exec(t, `DELETE FROM tv_collections WHERE id = $1`, f.collection)
	if got := grants(); len(got) != 0 {
		t.Errorf("after the collection was deleted, the grants %v, want none", got)
	}
	if got := allowed(f.kid); len(got) != 0 {
		t.Errorf("after the collection was deleted, the child's allowances %+v, want none", got)
	}
}

// TestAccessAdminEdgesDB: the scheduled source has no reach to read (it is
// no source an allowance names); a stale writer is told it is stale before
// a target it names, deleted since, is judged; and a grant from the
// collection's side keeps a profile within the allowance cap.
func TestAccessAdminEdgesDB(t *testing.T) {
	f := newAccessFixture(t)
	ctx := context.Background()
	if _, err := f.repo.ReachOf(ctx, ScheduledSourceID, "", nil, 50); !errors.Is(err, ErrNotFound) {
		t.Errorf("reach of the scheduled source: %v, want ErrNotFound", err)
	}

	stale := errors.New("stale")
	adult := AccessSubject{Kind: AccessSubjectProfile, UserID: f.adult.UserID, ProfileID: f.adult.ProfileID}
	_, _, err := f.repo.ReplaceAllowanceSetIf(ctx, adult, []AccessTarget{{Kind: AccessTargetCollection, CollectionID: f.prefix + "deleted"}}, f.adminID,
		func([]Allowance) error { return stale })
	if !errors.Is(err, stale) {
		t.Errorf("a stale write naming a missing collection: %v, want the guard's refusal", err)
	}

	targets := make([]AccessTarget, MaxAllowances)
	for i := range targets {
		targets[i] = AccessTarget{Kind: AccessTargetSourceGroup, SourceID: f.sourceID, Group: fmt.Sprintf("group %d", i)}
	}
	if _, _, err := f.repo.ReplaceAllowanceSetIf(ctx, adult, targets, f.adminID, nil); err != nil {
		t.Fatal(err)
	}
	_, err = f.repo.ReplaceCollectionProfiles(ctx, f.collection, []ProfileRef{{UserID: f.adult.UserID, ProfileID: f.adult.ProfileID}}, f.adminID)
	if field, ok := errors.AsType[*FieldError](err); !ok || field.Field != "profiles" {
		t.Errorf("a grant past the cap: %v, want a refusal at profiles", err)
	}
	if got, err := f.repo.AllowanceSet(ctx, adult); err != nil || len(got.Allowances) != MaxAllowances {
		t.Errorf("after the refused grant: %d allowances (%v), want %d", len(got.Allowances), err, MaxAllowances)
	}
}
