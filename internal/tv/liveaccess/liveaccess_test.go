package liveaccess

import (
	"fmt"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
)

const (
	groupFriends = 2
	userSam      = 1 // follows a group with every channel
	userGuest    = 2 // follows Relatives
)

var (
	sports = SourceGroup{"list", "Sports"}
	kids   = SourceGroup{"list", "Kids"}
	kid    = ProfileKey{userSam, "kid"} // a child without a rating limit
	teen   = ProfileKey{userSam, "teen"}
	guest  = ProfileKey{userGuest, "guest"}
)

// server is a small server: Relatives has the virtual channels and the
// collection "game", which follows Sports less fight.
func server() *State {
	return &State{
		Channels: []Channel{
			{ID: "movies", Virtual: true, Rating: "PG-13"}, {ID: "cartoons", Virtual: true, Rating: "TV-Y7"},
			{ID: "slow", Virtual: true, Rating: "TV-G"}, {ID: "home", Virtual: true}, {ID: "odd", Virtual: true, Rating: "XX-9"},
			{ID: "news", SourceID: "tuner"}, {ID: "weather", SourceID: "tuner", Off: true},
			{ID: "one", SourceID: "list", Group: "Sports"}, {ID: "two", SourceID: "list", Group: "Sports"},
			{ID: "fight", SourceID: "list", Group: "Sports", Rating: "TV-MA"},
			{ID: "toons", SourceID: "list", Group: "Kids"}, {ID: "teen", SourceID: "list", Group: "Kids", Rating: "TV-14"},
		},
		Collections: []Collection{
			{ID: "kids", Own: []string{"cartoons"}, Follows: []SourceGroup{kids}},
			{ID: "game", Follows: []SourceGroup{sports}, LeftOut: []string{"fight"}},
		},
		Groups:   map[int64]Setting{1: {Mode: ModeAll}, groupFriends: chosen(Target{Kind: TargetVirtual}, collection("game"))},
		Accounts: map[int]Account{userSam: {GroupID: 1}, userGuest: {GroupID: groupFriends}},
		Profiles: map[ProfileKey]Profile{kid: limited(true, ""), teen: limited(false, "PG-13"), guest: {}},
	}
}

func chosen(targets ...Target) Setting { return Setting{Mode: ModeChosen, Targets: targets} }
func collection(id string) Target      { return Target{Kind: TargetCollection, CollectionID: id} }
func channel(id string) Target         { return Target{Kind: TargetChannel, ChannelID: id} }

func limited(child bool, ceiling string, targets ...Target) Profile {
	p := Profile{Child: child, Limited: true, Limits: access.MaturityLimits{MaxContentRating: Ceiling(child, ceiling, "")}}
	for _, t := range targets {
		p.Targets = append(p.Targets, ProfileTarget{Target: t})
	}
	return p
}

func (s *State) has(key ProfileKey) string {
	x := NewIndex(s.Channels, s.Collections)
	return strings.Join(x.IDs(x.Profile(x.Reach(s.AccountSetting(key.UserID)), s.Profiles[key]).Channels), " ")
}

func (s *State) waits(key ProfileKey) string {
	x := NewIndex(s.Channels, s.Collections)
	return strings.Join(x.IDs(x.Profile(x.Reach(s.AccountSetting(key.UserID)), s.Profiles[key]).Waiting), " ")
}

func (s *State) edit(id string, change func(*Collection)) {
	s.Collections = slices.Clone(s.Collections)
	i := slices.IndexFunc(s.Collections, func(c Collection) bool { return c.ID == id })
	change(&s.Collections[i])
}

func want(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s: %q, want %q", what, got, want)
	}
}

func TestRules(t *testing.T) {
	const everything = "movies cartoons slow home odd news weather one two fight toons teen"
	s := server()
	want(t, "a child without a limit", s.has(kid), "cartoons slow")
	want(t, "a limited profile", s.has(teen), "movies cartoons slow")
	want(t, "a regular profile of a group", s.has(guest), "movies cartoons slow home odd one two")

	s.Accounts[userGuest] = Account{GroupID: groupFriends, Own: &Setting{Mode: ModeChosen, Targets: []Target{channel("news"), {Kind: TargetSourceGroup, SourceID: "list", Group: "Sports"}}}}
	want(t, "an own setting replaces the group's", s.has(guest), "news one two fight")
	s.Accounts[userGuest] = Account{GroupID: groupFriends, Own: &Setting{Mode: ModeNone, Targets: []Target{{Kind: TargetVirtual}}}}
	want(t, "no channels, whatever is stored", s.has(guest), "")
	s.Accounts[userGuest] = Account{Admin: true, Own: &Setting{Mode: ModeNone}}
	want(t, "an administrator", s.has(guest), everything)

	// What cannot be read denies.
	s.Accounts[userGuest] = Account{}
	want(t, "no group and no setting", s.has(guest), "")
	s.Accounts[userGuest] = Account{Own: &Setting{Mode: "most"}}
	want(t, "an unknown mode", s.has(guest), "")
	s.Accounts[userGuest] = Account{Own: new(chosen(Target{Kind: "later"}, channel("gone"), collection("gone"), channel("news")))}
	want(t, "unknown targets", s.has(guest), "news")

	// Nothing broad counts on a limited profile, a rating above its limit is
	// never added, and it has no more than its account.
	s.Profiles[kid] = limited(true, "", Target{Kind: TargetVirtual}, Target{Kind: TargetSource, SourceID: "list"},
		Target{Kind: TargetSourceGroup, SourceID: "list", Group: "Kids"}, channel("fight"), channel("odd"), channel("home"), channel("one"))
	want(t, "a child's targets", s.has(kid), "cartoons slow home one")
	s.Accounts[userSam] = Account{Own: new(chosen(Target{Kind: TargetSource, SourceID: "tuner"}, channel("cartoons")))}
	want(t, "a child of an account with less", s.has(kid), "cartoons")
	s.Accounts[userSam] = Account{Admin: true}
	want(t, "a child of an administrator", s.has(kid), "cartoons slow home one")
}

func TestLimitedAndCeiling(t *testing.T) {
	for _, c := range []struct {
		name   string
		child  bool
		limits access.MaturityLimits
		want   bool
	}{
		{"no limit", false, access.MaturityLimits{}, false},
		{"a child", true, access.MaturityLimits{}, true},
		{"a rating limit", false, access.MaturityLimits{MaxContentRating: "R"}, true},
		{"an advisory age alone", false, access.MaturityLimits{MaxAdvisoryAge: 12}, false},
		{"a required advisory age", false, access.MaturityLimits{MaxAdvisoryAge: 12, RequireAdvisoryAge: true}, true},
	} {
		if got := IsLimited(c.child, c.limits); got != c.want {
			t.Errorf("%s: limited %t, want %t", c.name, got, c.want)
		}
	}
	want(t, "a child without a limit", Ceiling(true, "", ""), "PG")
	want(t, "a child with a looser one", Ceiling(true, "R", ""), "R")
	want(t, "a child without a limit, and a request with a looser one", Ceiling(true, "", "PG-13"), "PG")
	want(t, "a child without a limit, and a request with a stricter one", Ceiling(true, "", "G"), "G")
	want(t, "a policy's stricter one", Ceiling(false, "PG-13", "G"), "G")
	want(t, "a policy cannot loosen it", Ceiling(false, "G", "R"), "G")
}

// TestWaiting walks one collection through what makes its channels wait.
func TestWaiting(t *testing.T) {
	s := server()
	step := func(change func(after *State)) ([]Approval, *State) {
		after := *s
		after.Profiles = map[ProfileKey]Profile{}
		for key, p := range s.Profiles {
			after.Profiles[key] = p
		}
		change(&after)
		approvals := Approve(s, &after)
		before := s
		s = &after
		return approvals, before
	}

	approvals, _ := step(func(after *State) { after.Profiles[kid] = limited(true, "", collection("kids")) })
	want(t, "the first profile's review", fmt.Sprint(approvals), "[{kids [toons]}]")
	want(t, "the child", s.has(kid), "cartoons slow toons")

	// A refresh is no review: everyone else has the channel, limited
	// profiles wait.
	s.Channels = append(slices.Clone(s.Channels), Channel{ID: "midnight", SourceID: "list", Group: "Kids"})
	want(t, "the new channel", s.has(kid), "cartoons slow toons")
	want(t, "what waits", s.waits(kid), "midnight")

	// A second profile neither allows it nor what the first could not have.
	approvals, _ = step(func(after *State) { after.Profiles[teen] = limited(false, "PG-13", collection("kids")) })
	want(t, "the second profile's review", fmt.Sprint(approvals), "[]")
	want(t, "the second profile", s.has(teen), "movies cartoons slow toons")
	want(t, "what waits for it", s.waits(teen), "teen midnight")

	// One answer counts for all.
	_, before := step(func(after *State) {
		after.edit("kids", func(c *Collection) { c.Allowed = append(slices.Clone(c.Allowed), "midnight") })
	})
	for _, change := range Diff(before, s) {
		want(t, "allowing it, "+change.Profile.ProfileID, fmt.Sprint(change.Added.IDs, change.Opened.IDs), "[midnight] []")
	}

	// Following another group allows its channels, not the one that waits.
	approvals, _ = step(func(after *State) {
		after.edit("kids", func(c *Collection) { c.Follows = append(slices.Clone(c.Follows), sports) })
	})
	want(t, "another group's review", fmt.Sprint(approvals), "[{kids [one two]}]")
	want(t, "still waiting", s.waits(teen), "teen")

	// Left out and put back is an answer; so is adding by hand.
	step(func(after *State) { after.edit("kids", func(c *Collection) { c.LeftOut = []string{"toons"} }) })
	want(t, "left out", s.has(kid), "cartoons slow one two midnight")
	approvals, _ = step(func(after *State) { after.edit("kids", func(c *Collection) { c.LeftOut = nil }) })
	want(t, "put back", fmt.Sprint(approvals), "[{kids [toons]}]")
	step(func(after *State) {
		after.edit("kids", func(c *Collection) { c.Own = append(slices.Clone(c.Own), "teen") })
	})
	want(t, "added by hand", s.has(teen), "movies cartoons slow one two toons teen midnight")

	// A group no longer followed is forgotten: it is reviewed when it comes back.
	step(func(after *State) { after.edit("kids", func(c *Collection) { c.Follows = []SourceGroup{kids} }) })
	approvals, _ = step(func(after *State) {
		after.edit("kids", func(c *Collection) { c.Follows = []SourceGroup{kids, sports} })
	})
	want(t, "followed again", fmt.Sprint(approvals), "[{kids [one two]}]")
}

// TestApproveLeavesWaiting has what a first review does not allow: a channel
// that is off, and one that moved into a followed group with the old answer.
func TestApproveLeavesWaiting(t *testing.T) {
	before, after := server(), server()
	for _, s := range []*State{before, after} {
		s.Channels = append(s.Channels, Channel{ID: "asleep", SourceID: "list", Group: "Kids", Off: true})
	}
	after.Profiles[kid] = limited(true, "", collection("kids"))
	want(t, "the review", fmt.Sprint(Approve(before, after)), "[{kids [toons]}]")
	want(t, "waiting", after.waits(kid), "asleep")

	before, after = server(), server()
	for _, s := range []*State{before, after} {
		s.Profiles[kid] = limited(true, "", collection("kids"))
		s.edit("kids", func(c *Collection) { c.Follows, c.Allowed = []SourceGroup{kids, sports}, []string{"toons", "one"} })
	}
	after.Channels[slices.IndexFunc(after.Channels, func(c Channel) bool { return c.ID == "toons" })].Group = "Sports"
	Approve(before, after)
	want(t, "after a move", after.has(kid), "cartoons slow one")
}

func TestDiff(t *testing.T) {
	change := func(edit func(after *State)) map[string]ProfileChange {
		before, after := server(), server()
		before.Profiles[teen] = Profile{Limited: true, Limits: access.MaturityLimits{MaxContentRating: "PG-13"},
			Targets: []ProfileTarget{{Target: channel("one"), Strict: true}}}
		after.Profiles[teen] = before.Profiles[teen]
		edit(after)
		out := map[string]ProfileChange{}
		for _, c := range Diff(before, after) {
			out[c.Profile.ProfileID] = c
		}
		return out
	}

	// Match night goes, and Sports gives what it gave and one more.
	got := change(func(after *State) {
		after.Groups[groupFriends] = chosen(Target{Kind: TargetVirtual}, Target{Kind: TargetSourceGroup, SourceID: "list", Group: "Sports"})
	})
	want(t, "who changes", fmt.Sprint(len(got)), "1")
	want(t, "added", fmt.Sprint(got["guest"].Added.IDs, got["guest"].Removed.IDs), "[fight] []")
	if stays := got["guest"].Stays; len(stays) != 2 || stays[0].ChannelID != "one" || stays[0].Via[0].Kind != TargetSourceGroup {
		t.Errorf("stays: %+v", stays)
	}

	// A channel that is off is seen later.
	got = change(func(after *State) { after.Accounts[userGuest] = Account{Own: &Setting{Mode: ModeAll}} })
	want(t, "all channels", fmt.Sprint(got["guest"].Added.IDs, got["guest"].LaterAdded.IDs, got["guest"].Stays), "[news fight toons teen] [weather] []")

	// The same channel by a target that is not strict opens programs, though
	// the list of channels stays the same.
	got = change(func(after *State) {
		p := after.Profiles[teen]
		p.Targets = append(slices.Clone(p.Targets), ProfileTarget{Target: collection("game")})
		after.Profiles[teen] = p
		after.edit("game", func(c *Collection) { c.Allowed = []string{"one"} })
	})
	want(t, "opened", fmt.Sprint(got["teen"].Added.IDs, got["teen"].Opened.IDs, got["teen"].ChangesAccess()), "[] [one] true")

	// So does a rating on the channel, which its unrated programs take, and a
	// looser limit opens rated ones.
	rate := func(after *State) {
		after.Channels[slices.IndexFunc(after.Channels, func(c Channel) bool { return c.ID == "one" })].Rating = "TV-PG"
	}
	got = change(rate)
	want(t, "opened by a rating", fmt.Sprint(got["teen"].Opened.IDs, got["teen"].ChangesAccess(), len(got["guest"].Opened.IDs)), "[one] true 0")
	got = change(func(after *State) {
		p := after.Profiles[teen]
		p.Limits.MaxContentRating = "R"
		after.Profiles[teen] = p
	})
	want(t, "a looser limit", got["teen"].Limits.Before.Ceiling+" to "+got["teen"].Limits.After.Ceiling, "PG-13 to R")
	got = change(func(after *State) {
		p := after.Profiles[teen]
		p.Limits.MaxAdvisoryAge = 15
		after.Profiles[teen] = p
	})
	want(t, "another advisory age", fmt.Sprint(got["teen"].ChangesAccess()), "true")

	// A target that is strict no longer is reported though a rating already
	// lets unrated programs play.
	before, after := server(), server()
	for _, s := range []*State{before, after} {
		rate(s)
		s.Profiles[teen] = Profile{Limited: true, Limits: access.MaturityLimits{MaxContentRating: "PG-13"},
			Targets: []ProfileTarget{{Target: channel("one"), Strict: s == before}}}
	}
	if changes := Diff(before, after); len(changes) != 1 || !changes[0].ChangesAccess() || changes[0].Opened.Count != 0 {
		t.Errorf("a strict target that is opened: %+v", changes)
	}

	// The reverse is reported too, and switching a channel off is no change of
	// anybody's access.
	if changes := Diff(after, before); len(changes) != 1 || changes[0].Ungranted.Count != 1 {
		t.Errorf("a grant that becomes strict: %+v", changes)
	}
	after = server()
	after.Channels[slices.IndexFunc(after.Channels, func(c Channel) bool { return c.ID == "one" })].Off = true
	if changes := Diff(server(), after); len(changes) != 0 {
		t.Errorf("a channel switched off: %+v", changes)
	}

	// A channel the profile could not watch before is added, and only that.
	got = change(func(after *State) {
		p := after.Profiles[teen]
		p.Targets = []ProfileTarget{{Target: channel("fight")}}
		after.Profiles[teen] = p
		after.Channels[slices.IndexFunc(after.Channels, func(c Channel) bool { return c.ID == "fight" })].Rating = "TV-PG"
	})
	want(t, "added", fmt.Sprint(got["teen"].Added.IDs, got["teen"].Stays), "[fight] []")

	// A deleted source takes its channels from everyone who had them.
	got = change(func(after *State) {
		after.Channels = slices.DeleteFunc(after.Channels, func(c Channel) bool { return c.SourceID == "list" })
	})
	want(t, "a deleted source", fmt.Sprint(got["guest"].Removed.IDs, got["teen"].Removed.IDs), "[one two] [one]")
	want(t, "a deleted profile", fmt.Sprint(change(func(after *State) { delete(after.Profiles, kid) })["kid"].Removed.IDs), "[cartoons slow]")
}

// TestPeopleAndChannels has who has a channel and what a profile has, through
// what and why not.
func TestPeopleAndChannels(t *testing.T) {
	s := server()
	s.Profiles[kid] = limited(true, "", collection("kids"))
	describe := func(target Target) string {
		page, more := s.People(target, nil, nil, 2)
		rest, _ := s.People(target, nil, &page.People[1].Profile, 2)
		if !more || len(rest.People) != 1 {
			t.Fatalf("%+v: pages of %d and %d", target, len(page.People), len(rest.People))
		}
		var out []string
		for _, p := range append(page.People, rest.People...) {
			out = append(out, fmt.Sprintf("%s %d/%d%s via %d all %t automatic %t waiting %d group %d", p.Profile.ProfileID, p.Channels, page.Channels, p.Reason, len(p.Via), p.All, p.Automatic, p.Waiting, p.GroupID))
		}
		return strings.Join(out, "; ")
	}
	want(t, "the Sports group's source", describe(Target{Kind: TargetSource, SourceID: "list"}),
		"kid 0/5waiting via 0 all true automatic false waiting 1 group 1; teen 0/5not_added via 0 all true automatic false waiting 0 group 1; guest 2/5 via 1 all false automatic false waiting 0 group 2")
	want(t, "a cartoon", describe(channel("cartoons")),
		"kid 1/1 via 1 all true automatic true waiting 0 group 1; teen 1/1 via 0 all true automatic true waiting 0 group 1; guest 1/1 via 1 all false automatic false waiting 0 group 2")
	want(t, "a channel that is off", describe(channel("weather")),
		"kid 0/0off via 0 all true automatic false waiting 0 group 1; teen 0/0off via 0 all true automatic false waiting 0 group 1; guest 0/0off via 0 all false automatic false waiting 0 group 2")

	first, more := s.ProfileChannels(kid, 0, 7, nil)
	second, last := s.ProfileChannels(kid, 7, 7, nil)
	var got []string
	for _, c := range append(first.Channels, second.Channels...) {
		got = append(got, c.ID+":"+string(c.Reason))
	}
	want(t, "a child's channels", strings.Join(got, " "),
		"movies:rating cartoons: slow: home:not_added odd:rating news:not_added weather:not_added one:not_added two:not_added fight:rating toons:waiting teen:rating")
	if !more || last || first.Total != 2 {
		t.Errorf("pages: more %t then %t, %d channels in all", more, last, first.Total)
	}
}

// TestHolders has who was given a collection or a source, and that channels
// wait only in a collection a limited profile has.
func TestHolders(t *testing.T) {
	s := server()
	s.Accounts[9] = Account{Admin: true}
	s.Accounts[10] = Account{GroupID: groupFriends, Own: &Setting{Mode: ModeChosen, Targets: []Target{channel("toons")}}}
	s.Profiles[kid] = limited(true, "", collection("game"))
	s.Accounts[userSam] = Account{GroupID: groupFriends}
	describe := func(h Holders) string {
		out := fmt.Sprintf("%d on, waiting %v:", h.Channels, h.Waiting)
		for _, h := range h.Holders {
			out += fmt.Sprintf(" %d/%d/%s has %t %d via %d used %d out %d above %d waits %d;", h.GroupID, h.UserID, h.ProfileID, h.Has, h.Channels, len(h.Via), len(h.UsedBy), h.NotInAccount, h.AboveLimit, h.Waiting)
		}
		return out
	}
	all := map[string]Holders{"game": s.Holders(collection("game")), "kids": s.Holders(collection("kids"))}
	for id, summary := range s.CollectionSummaries() {
		var has []Subject
		for _, h := range all[id].Holders {
			if h.Has {
				has = append(has, h.Subject)
			}
		}
		if !slices.Equal(summary.Holders, has) || summary.Waiting != len(all[id].Waiting) {
			t.Errorf("%s: summary %+v, want %v and %d waiting", id, summary, has, len(all[id].Waiting))
		}
	}
	want(t, "a collection a child has", describe(all["game"]), "2 on, waiting [one two]: 1/0/ has true 2 via 0 used 0 out 0 above 0 waits 0; 2/0/ has true 2 via 1 used 2 out 0 above 0 waits 0;"+
		" 0/10/ has false 0 via 0 used 0 out 0 above 0 waits 0; 0/1/kid has true 0 via 0 used 0 out 0 above 0 waits 2; 0/1/teen has false 0 via 0 used 0 out 0 above 0 waits 0;")
	// An account that has one of its channels another way doesn't have the
	// collection.
	want(t, "a collection no child has", describe(all["kids"]), "3 on, waiting []: 1/0/ has true 3 via 0 used 0 out 0 above 0 waits 0; 2/0/ has false 1 via 1 used 2 out 0 above 0 waits 0;"+
		" 0/10/ has false 1 via 1 used 0 out 0 above 0 waits 0; 0/1/kid has false 1 via 0 used 0 out 2 above 0 waits 0; 0/1/teen has false 1 via 0 used 0 out 2 above 0 waits 0;")
	want(t, "a source", describe(s.Holders(Target{Kind: TargetSource, SourceID: "list"})), "5 on, waiting []: 1/0/ has true 5 via 0 used 0 out 0 above 0 waits 0; 2/0/ has true 2 via 1 used 2 out 0 above 0 waits 0;"+
		" 0/10/ has true 1 via 1 used 0 out 0 above 0 waits 0; 0/1/kid has true 0 via 0 used 0 out 3 above 0 waits 2; 0/1/teen has false 0 via 0 used 0 out 3 above 0 waits 0;")
}

// TestDraft has the numbers an editor shows before anything is saved.
func TestDraft(t *testing.T) {
	s := server()
	tuner, list := Target{Kind: TargetSource, SourceID: "tuner"}, Target{Kind: TargetSource, SourceID: "list"}
	got := s.DraftSetting(chosen(tuner, list), collection("game"))
	want(t, "a setting", fmt.Sprintf("%d %v %+v", got.Channels, got.Single, got.Collections[1]),
		"6 [one two] {CollectionID:game Channels:2 Off:0 Ready:2 NotInAccount:0 AboveLimit:0 Waiting:0 Adds:2 CoveredBy:list}")
	draft := s.DraftProfile(kid, []Target{collection("kids")}, collection("kids"))
	want(t, "the first child with a collection", fmt.Sprintf("%d %v %+v %v", draft.Channels, draft.Automatic, draft.Collections[0], draft.Single),
		"3 [cartoons slow] {CollectionID:kids Channels:3 Off:0 Ready:2 NotInAccount:0 AboveLimit:1 Waiting:0 Adds:1 CoveredBy:} [toons]")
	// Another has it, and the playlist channel waits for both.
	s.Profiles[teen] = limited(false, "PG-13", collection("kids"))
	draft = s.DraftProfile(kid, []Target{collection("kids")}, collection("kids"))
	want(t, "the second", fmt.Sprintf("%d %+v %v", draft.Channels, draft.Collections[0], draft.Single),
		"2 {CollectionID:kids Channels:3 Off:0 Ready:1 NotInAccount:0 AboveLimit:1 Waiting:1 Adds:0 CoveredBy:} []")
}

func TestConvertKeepsMoreThanASettingHolds(t *testing.T) {
	old := Legacy{Restricted: true, Groups: map[int64][]LegacyTarget{}, Accounts: map[int]LegacyAccount{}}
	group := func(source string, n int) (out []LegacyTarget) {
		for i := range n {
			out = append(out, LegacyTarget{Target: Target{Kind: TargetSourceGroup, SourceID: source, Group: fmt.Sprint(i)}})
		}
		return out
	}
	old.Groups[1] = group("a", 200)
	old.Accounts[1] = LegacyAccount{GroupID: 1, Targets: group("b", 200)}
	old.Accounts[2] = LegacyAccount{GroupID: 1}
	old.Accounts[3] = LegacyAccount{}
	got := Convert(old).State.Accounts
	if n := len(got[1].Own.Targets); n != 400 {
		t.Errorf("an account that had 400 targets keeps %d", n)
	}
	if got[2].Own != nil || got[3].Own != nil {
		t.Error("an account with nothing of its own got a setting")
	}
}

// TestConvertSharesWhatProfilesKeepAlike: profiles that could watch the same
// from a playlist share the collections made for it, each no larger than one can
// be saved, under ids a second conversion gives again. One that could watch
// something else has its own, but for a part that is the same.
func TestConvertSharesWhatProfilesKeepAlike(t *testing.T) {
	old := Legacy{Accounts: map[int]LegacyAccount{1: {GroupID: 1}}, Groups: map[int64][]LegacyTarget{1: nil}, Profiles: map[ProfileKey]LegacyProfile{}}
	for i := range maxMadeChannels + 5 {
		old.Channels = append(old.Channels, Channel{ID: fmt.Sprintf("c%05d", i), SourceID: "list"})
	}
	old.Channels = append(old.Channels, Channel{ID: "late", SourceID: "list", Rating: "R"})
	for id, rating := range map[string]string{"a": "PG", "b": "PG-13", "c": "R"} {
		old.Profiles[ProfileKey{UserID: 1, ProfileID: id}] = LegacyProfile{Name: "Profile " + id, Limits: access.MaturityLimits{MaxContentRating: rating}}
	}
	got, again := Convert(old), Convert(old)
	if !reflect.DeepEqual(got, again) {
		t.Error("the same server converted twice gives different collections")
	}
	var names []string
	for _, made := range got.Made {
		names = append(names, fmt.Sprintf("%s: %d", made.Name, len(made.Own)))
	}
	if want := []string{"Channels of Profile a and 1 more: 10000", "Channels of Profile a and 1 more (2): 5", "Profile c's channels (2): 6"}; !slices.Equal(names, want) {
		t.Fatalf("made %v, want %v", names, want)
	}
	a, b := got.State.Profiles[ProfileKey{1, "a"}].Targets, got.State.Profiles[ProfileKey{1, "b"}].Targets
	if len(a) != 2 || !slices.Equal(a, b) || !a[0].Strict || !a[1].Strict {
		t.Errorf("the two that could watch the same have %v and %v", a, b)
	}
	if c := got.State.Profiles[ProfileKey{1, "c"}].Targets; len(c) != 2 || c[0] != a[0] || c[1] == a[1] {
		t.Errorf("the third has %v, want the part it shares and one of its own", c)
	}
}

// BenchmarkReview is a change to a group on a large server: 3,000 playlist
// channels in 60 groups, 200 profiles, each limited one with a collection.
func BenchmarkReview(b *testing.B) {
	r := rand.New(rand.NewPCG(1, 2))
	s := &State{Groups: map[int64]Setting{1: chosen(Target{Kind: TargetSource, SourceID: "list"})}, Accounts: map[int]Account{}, Profiles: map[ProfileKey]Profile{}}
	for i := range 3000 {
		s.Channels = append(s.Channels, Channel{ID: fmt.Sprint(i), SourceID: "list", Group: fmt.Sprint(i % 60), Rating: []string{"", "TV-PG", "TV-MA"}[r.IntN(3)]})
	}
	for i := range 200 {
		c := Collection{ID: fmt.Sprint(i)}
		for _, place := range r.Perm(3000)[:2000] {
			c.Own = append(c.Own, fmt.Sprint(place))
		}
		s.Collections = append(s.Collections, c)
		s.Accounts[i/4] = Account{GroupID: 1}
		s.Profiles[ProfileKey{i / 4, fmt.Sprint(i)}] = limited(i%2 == 0, "PG-13", collection(c.ID))
	}
	after := *s
	after.Groups = map[int64]Setting{1: chosen(Target{Kind: TargetSourceGroup, SourceID: "list", Group: "7"})}
	b.ResetTimer()
	for b.Loop() {
		Approve(s, &after)
		Diff(s, &after)
	}
}
