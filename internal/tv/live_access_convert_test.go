package tv

import (
	"fmt"
	"math/rand/v2"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// legacyWorld is a random server with allowances, as the rules in force read
// it and as the conversion does.
type legacyWorld struct {
	base *lineupBase
	old  liveaccess.Legacy
}

func randomLegacyWorld(r *rand.Rand) legacyWorld {
	pick := func(from []string) string { return from[r.IntN(len(from))] }
	old := liveaccess.Legacy{Restricted: r.IntN(3) > 0, Groups: map[int64][]liveaccess.LegacyTarget{},
		Accounts: map[int]liveaccess.LegacyAccount{}, Profiles: map[liveaccess.ProfileKey]liveaccess.LegacyProfile{}}
	var channels []Channel
	for i := range 30 {
		c := Channel{ID: fmt.Sprintf("c%02d", i), Number: fmt.Sprint(i + 1), SourceID: pick([]string{ScheduledSourceID, "list-a", "list-b"}),
			ContentRating: pick([]string{"", "", "", "TV-Y7", "TV-PG", "TV-14", "TV-MA", "NR", "Contains peril"}), Enabled: true, Present: true}
		if c.SourceID != ScheduledSourceID {
			c.SourceGroup = pick([]string{"", "News", "Kids", "Sports"})
		}
		channels = append(channels, c)
	}
	var collections []Collection
	var members []CollectionChannel
	for i := range 5 {
		c := liveaccess.Collection{ID: fmt.Sprintf("col%d", i)}
		for _, group := range []string{"News", "Kids", "Sports"} {
			if r.IntN(4) == 0 {
				c.Follows = append(c.Follows, liveaccess.SourceGroup{SourceID: pick([]string{"list-a", "list-b"}), Group: group})
			}
		}
		for _, channel := range channels {
			follows := slices.Contains(c.Follows, liveaccess.SourceGroup{SourceID: channel.SourceID, Group: channel.SourceGroup})
			switch r.IntN(8) {
			case 0:
				c.Own = append(c.Own, channel.ID)
				members = append(members, CollectionChannel{CollectionID: c.ID, ChannelID: channel.ID, Position: len(c.Own)})
			case 1:
				c.LeftOut = append(c.LeftOut, channel.ID)
			default:
				if follows {
					members = append(members, CollectionChannel{CollectionID: c.ID, ChannelID: channel.ID, Position: syncedPosition})
				}
			}
		}
		old.Collections = append(old.Collections, c)
		collections = append(collections, Collection{ID: c.ID, Name: c.ID})
	}
	targets := func(most int) (out []liveaccess.LegacyTarget) {
		for range r.IntN(most + 1) {
			t := liveaccess.LegacyTarget{}
			switch r.IntN(8) {
			case 0:
				t.All = r.IntN(3) == 0
				if !t.All {
					continue
				}
			case 1, 2:
				t.Target = liveaccess.Target{Kind: liveaccess.TargetSource, SourceID: pick([]string{"list-a", "list-b"})}
			case 3, 4:
				t.Target = liveaccess.Target{Kind: liveaccess.TargetSourceGroup, SourceID: pick([]string{"list-a", "list-b"}), Group: pick([]string{"News", "Kids", "Gone"})}
			default:
				t.Target = liveaccess.Target{Kind: liveaccess.TargetCollection, CollectionID: fmt.Sprintf("col%d", r.IntN(5))}
			}
			if !slices.Contains(out, t) {
				out = append(out, t)
			}
		}
		return out
	}
	for id := range int64(2) {
		old.Groups[id+1] = targets(3)
	}
	for user := range 4 {
		old.Accounts[user] = liveaccess.LegacyAccount{Admin: user == 0, GroupID: int64(r.IntN(3)), Targets: targets(2)}
		for n := range 3 {
			p := liveaccess.LegacyProfile{Name: fmt.Sprintf("P%d%d", user, n), Child: r.IntN(3) == 0, Targets: targets(2)}
			p.Limits.MaxContentRating = pick([]string{"", "", "G", "PG", "PG-13", "R", " "})
			if r.IntN(3) == 0 {
				p.Limits.MaxAdvisoryAge, p.Limits.RequireAdvisoryAge = 10, r.IntN(2) == 0
			}
			p.Limits.AllowUnratedContent = r.IntN(2) == 0
			old.Profiles[liveaccess.ProfileKey{UserID: user, ProfileID: p.Name}] = p
		}
	}
	base := newLineupBase(channels, collections, members, true)
	for _, c := range base.channels {
		// Off channels are converted as any other: the rules in force are
		// asked as if everything were on.
		old.Channels = append(old.Channels, liveaccess.Channel{ID: c.ID, SourceID: c.SourceID, Group: c.SourceGroup, Rating: c.ContentRating,
			Virtual: !c.isLive(), Off: r.IntN(4) == 0})
	}
	return legacyWorld{base: base, old: old}
}

// viewer is the profile as loadViewer reads it.
func (w legacyWorld) viewer(key liveaccess.ProfileKey) viewer {
	p, account := w.old.Profiles[key], w.old.Accounts[key.UserID]
	v := viewer{userID: key.UserID, profileID: key.ProfileID, isChild: p.Child, admin: account.Admin, restricted: w.old.Restricted,
		limits: p.Limits, granted: map[string]struct{}{}}
	for _, t := range p.Targets {
		if t.Kind == liveaccess.TargetCollection {
			v.granted[t.CollectionID] = struct{}{}
		}
	}
	if !w.old.Restricted || account.Admin {
		return v
	}
	v.reach = &reach{sources: map[string]struct{}{}, groups: map[sourceGroup]struct{}{}, collections: map[string]struct{}{}}
	for _, t := range slices.Concat(w.old.Groups[account.GroupID], account.Targets, p.Targets) {
		switch {
		case t.All:
			v.reach = nil
			return v
		case t.Kind == liveaccess.TargetSource:
			v.reach.sources[t.SourceID] = struct{}{}
		case t.Kind == liveaccess.TargetSourceGroup:
			v.reach.groups[sourceGroup{t.SourceID, t.Group}] = struct{}{}
		case t.Kind == liveaccess.TargetCollection:
			v.reach.collections[t.CollectionID] = struct{}{}
		}
	}
	return v
}

// TestConversionOpensNothing compares what every profile of random servers
// may watch by the rules in force (buildView, admitsLiveSlot) and after the
// conversion, for channels and for programs. Nobody may gain anything but the
// automatic virtual channels of a limited profile, and whatever else differs
// must be in the notice.
func TestConversionOpensNothing(t *testing.T) {
	slots := []Program{{Origin: ProgramOriginPlaceholder}}
	for _, rating := range []string{"", "TV-Y7", "TV-PG", "TV-14", "TV-MA", "Contains peril"} {
		slots = append(slots, Program{Origin: ProgramOriginXMLTV, Rating: rating})
	}
	seen := map[string]int{}
	for seed := range uint64(500) {
		w := randomLegacyWorld(rand.New(rand.NewPCG(seed, 7)))
		made := 0
		out := liveaccess.Convert(w.old, func() string { made++; return fmt.Sprintf("made%d", made) })
		x := liveaccess.NewIndex(out.State.Channels, out.State.Collections)
		notice := map[liveaccess.ProfileKey]liveaccess.NoticeProfile{}
		for _, p := range out.Notice.Profiles {
			notice[p.Profile] = p
		}
		for key, legacy := range w.old.Profiles {
			p, ok := out.State.Profiles[key]
			if _, account := out.State.Accounts[key.UserID]; !ok || !account {
				t.Fatalf("seed %d: profile %+v is gone", seed, key)
			}
			if legacy.Child && !access.HasCeiling(p.Limits.MaxContentRating) {
				t.Fatalf("seed %d: child %+v has no limit", seed, key)
			}
			old := w.viewer(key)
			before := buildView(old, w.base, nil)
			account := x.Reach(out.State.AccountSetting(key.UserID))
			after := x.Profile(account, p)
			now := viewer{isChild: old.isChild, limits: p.Limits}
			for place, c := range w.base.channels {
				had := before.sees(int32(place)) || before.idleBits != nil && hasBit(before.idleBits, int32(place))
				has := after.Channels.Has(place)
				_, wasGranted := before.granted[c.ID]
				where := fmt.Sprintf("seed %d, profile %+v %+v, channel %+v", seed, key, w.old.Profiles[key], c)
				neverPlayed := c.isLive() && old.limits.HidesUnadvised() && !wasGranted
				switch {
				case has && !had:
					seen["automatic"]++
					if c.isLive() || !after.Automatic.Has(place) || !slices.Contains(notice[key].Automatic, c.ID) {
						t.Fatalf("%s: gained, automatic %t, notice %+v", where, after.Automatic.Has(place), notice[key])
					}
				case had && !has && !neverPlayed:
					seen["lost"]++
					aboveChild := old.isChild && old.limits.MaxContentRating == "" && !access.RatingAllowed(c.ContentRating, liveaccess.ChildCeiling)
					if account.Has(place) && !aboveChild || !slices.Contains(notice[key].Lost, c.ID) {
						t.Fatalf("%s: lost, account has it %t, notice %+v", where, account.Has(place), notice[key])
					}
				}
				if !c.isLive() || !had {
					continue
				}
				for _, slot := range slots {
					was := old.admitsLiveSlot(c, wasGranted, slot)
					is := has && now.admitsLiveSlot(c, after.Granted.Has(place), slot)
					switch {
					case is && !was:
						t.Fatalf("%s: program rated %q opened", where, slot.Rating)
					case was && !is && has:
						seen["program"]++
						if !notice[key].ChildCeiling {
							t.Fatalf("%s: program rated %q (%s) closed and not in the notice", where, slot.Rating, slot.Origin)
						}
					}
				}
			}
		}
	}
	for _, kind := range []string{"automatic", "lost", "program"} {
		if seen[kind] == 0 {
			t.Errorf("no world had a difference of kind %s", kind)
		}
	}
	t.Logf("differences: %v", seen)
}
