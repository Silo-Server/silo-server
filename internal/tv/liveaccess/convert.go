package liveaccess

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
)

// Legacy is who had what under allowances and the access mode, before there
// were settings (tv_access_allowances, tv.access_mode).
type Legacy struct {
	// Restricted is the access mode: allowances decided. Otherwise everyone
	// had every channel, and only a profile's own collections counted.
	Restricted bool
	// Channels are every channel, those switched off or gone from their
	// source included, and Collections are as stored: a conversion while a
	// source is off must not take its channels away.
	Channels    []Channel
	Collections []Collection
	// Groups are every access group's allowances.
	Groups   map[int64][]LegacyTarget
	Accounts map[int]LegacyAccount
	Profiles map[ProfileKey]LegacyProfile
}

// LegacyTarget is one allowance: every channel, or a source, a playlist group
// or a collection.
type LegacyTarget struct {
	All bool
	Target
}

// LegacyAccount is an account and its own allowances, which added to its
// group's.
type LegacyAccount struct {
	Admin   bool
	GroupID int64
	Targets []LegacyTarget
}

// LegacyProfile is a profile and its own allowances, which added to its
// account's and its group's. Its collections were also its grants: all a
// child had, and what opened programs without a rating or an advisory age.
type LegacyProfile struct {
	Name  string
	Child bool
	// Limits are those on the profile's own row.
	Limits  access.MaturityLimits
	Targets []LegacyTarget
}

// MadeCollection is a collection the conversion makes of what else limited
// profiles could watch from tuners and playlists: one for all that could watch
// the same, in parts of maxMadeChannels. Its id says what it holds, so a backup
// converted again is given the same.
type MadeCollection struct {
	Collection
	Name string
}

// maxMadeChannels is how many channels of its own a collection can be saved
// with (the admin API's limit).
const maxMadeChannels = 10_000

// Notice is what the conversion changed for profiles, for the administrator
// to read. Lists are of channel ids in the order of Legacy.Channels.
type Notice struct {
	Profiles []NoticeProfile
}

// NoticeProfile is what changed for one profile.
type NoticeProfile struct {
	Profile ProfileKey
	// Lost are channels it had and has no longer.
	Lost []string
	// Restorable says that some of them come back when its account is given
	// them: its limit isn't why they are gone.
	Restorable bool
	// Automatic are virtual channels it gains through its limit.
	Automatic []string
	// ChildCeiling says that it is a child without a rating limit, for whom
	// Live now applies ChildCeiling: to channels, those in Lost, and to the
	// programs on the channels it keeps.
	ChildCeiling bool
}

// Conversion is what the settings start as.
type Conversion struct {
	// State has the made collections among its Collections, and Allowed
	// filled in for every collection a limited profile has.
	State  State
	Made   []MadeCollection
	Notice Notice
}

// Convert turns allowances into settings so that nobody has more than
// before, apart from virtual channels within a limited profile's rating,
// which are automatic now.
func Convert(old Legacy) Conversion {
	out := Conversion{State: State{
		Channels: old.Channels, Collections: slices.Clone(old.Collections),
		Groups: make(map[int64]Setting, len(old.Groups)), Accounts: make(map[int]Account, len(old.Accounts)),
		Profiles: make(map[ProfileKey]Profile, len(old.Profiles)),
	}}
	s := &out.State
	for id, targets := range old.Groups {
		s.Groups[id] = Setting{Mode: ModeAll}
		if old.Restricted {
			s.Groups[id] = settingOf(targets)
		}
	}
	for id, account := range old.Accounts {
		s.Accounts[id] = Account{Admin: account.Admin, GroupID: account.GroupID, Own: old.ownSetting(account)}
	}

	x := NewIndex(old.Channels, old.Collections)
	had := make(map[ProfileKey]Set, len(old.Profiles))
	for key, p := range old.Profiles {
		had[key] = old.channels(x, key)
		s.Profiles[key] = Profile{Child: p.Child, Limited: IsLimited(p.Child, p.Limits), Limits: p.limits()}
	}
	allowed := map[string]Set{}
	// What is kept, and for whom, in the order of the first profile each is for.
	type rest struct {
		channels Set
		profiles []ProfileKey
	}
	kept, order := map[string]*rest{}, []*rest{}
	for _, key := range s.Keys() {
		p, before := s.Profiles[key], old.Profiles[key]
		if !p.Limited {
			continue
		}
		p.Targets = before.collections()
		possible := s.possible(x, key)
		held := x.none()
		for _, t := range p.Targets {
			members := x.collections[t.CollectionID]
			held.or(members.all)
			if allowed[t.CollectionID] == nil {
				allowed[t.CollectionID] = x.none()
			}
			allowed[t.CollectionID].or(members.waiting.And(possible))
		}
		// What else it could watch. A child had nothing but its collections.
		_, automatic := x.rated(p.Limits.MaxContentRating)
		other := had[key].And(possible).Without(held).Without(automatic)
		for _, id := range x.IDs(other.And(x.virtual)) {
			p.Targets = append(p.Targets, ProfileTarget{Target: Target{Kind: TargetChannel, ChannelID: id}})
		}
		// Without an advisory age no live program plays unless its channel
		// was granted, and these were not.
		if live := other.Without(x.virtual); live.Len() > 0 && !p.Limits.HidesUnadvised() {
			same := kept[live.key()]
			if same == nil {
				same = &rest{channels: live}
				kept[live.key()], order = same, append(order, same)
			}
			same.profiles = append(same.profiles, key)
		}
		s.Profiles[key] = p
	}
	// Two lists that differ can have a part in common, which is then one
	// collection for the profiles of both.
	type part struct {
		ids      []string
		profiles []ProfileKey
	}
	parts, made := map[string]*part{}, []*part{}
	for _, r := range order {
		for ids := range slices.Chunk(x.IDs(r.channels), maxMadeChannels) {
			id := madeID(ids)
			if parts[id] == nil {
				parts[id] = &part{ids: ids}
				made = append(made, parts[id])
			}
			parts[id].profiles = append(parts[id].profiles, r.profiles...)
			for _, key := range r.profiles {
				p := s.Profiles[key]
				p.Targets = append(p.Targets, ProfileTarget{Target: Target{Kind: TargetCollection, CollectionID: id}, Strict: true})
				s.Profiles[key] = p
			}
		}
	}
	// Those for the same profiles are numbered.
	type holders struct {
		first ProfileKey
		count int
	}
	named := map[holders]int{}
	for _, r := range made {
		of := holders{r.profiles[0], len(r.profiles)}
		c := MadeCollection{Collection: Collection{ID: madeID(r.ids), Own: r.ids}, Name: madeName(old.Profiles[of.first].Name, of.count)}
		if named[of]++; named[of] > 1 {
			c.Name = fmt.Sprintf("%s (%d)", c.Name, named[of])
		}
		out.Made = append(out.Made, c)
		s.Collections = append(s.Collections, c.Collection)
	}
	for i := range s.Collections {
		c := &s.Collections[i]
		if set, ok := allowed[c.ID]; ok {
			c.Allowed = x.IDs(set)
		}
	}
	out.Notice = old.notice(s, had)
	return out
}

func (old *Legacy) notice(s *State, had map[ProfileKey]Set) Notice {
	x := NewIndex(s.Channels, s.Collections)
	var out Notice
	for _, key := range s.Keys() {
		p, before := s.Profiles[key], old.Profiles[key]
		now := x.Profile(x.Reach(s.AccountSetting(key.UserID)), p)
		lost := had[key].Without(now.Channels)
		if p.Limits.HidesUnadvised() {
			// It could open these and never watch anything on them.
			lost = lost.Without(old.neverPlayed(x, key))
		}
		change := NoticeProfile{
			Profile: key, Lost: x.IDs(lost), Restorable: lost.Without(x.Reach(s.AccountSetting(key.UserID))).And(x.within(p)).Len() > 0, Automatic: x.IDs(now.Channels.Without(had[key])),
			ChildCeiling: p.Child && !access.HasCeiling(before.Limits.MaxContentRating) && had[key].Len() > 0,
		}
		if len(change.Lost) > 0 || len(change.Automatic) > 0 || change.ChildCeiling {
			out.Profiles = append(out.Profiles, change)
		}
	}
	return out
}

// neverPlayed are the live channels an advisory age limit shut to a profile:
// all but those of its own collections.
func (old *Legacy) neverPlayed(x *Index, key ProfileKey) Set {
	granted := x.none()
	for _, t := range old.Profiles[key].collections() {
		granted.or(x.collections[t.CollectionID].all)
	}
	return x.all().Without(x.virtual).Without(granted)
}

// channels are what a profile had, by the rules of allowances: a channel its
// allowances reach, for a child also one of its own collections, that its
// rating limit admits. Live stream limits and what is on air decided what it
// was shown, not what it had.
func (old *Legacy) channels(x *Index, key ProfileKey) Set {
	p, account := old.Profiles[key], old.Accounts[key.UserID]
	reach := x.all()
	if old.Restricted && !account.Admin {
		reach = x.Reach(settingOf(slices.Concat(old.group(account), account.Targets, p.Targets)))
	}
	if p.Child {
		granted := x.none()
		for _, t := range p.collections() {
			granted.or(x.collections[t.CollectionID].all)
		}
		reach = reach.And(granted)
	}
	within, _ := x.rated(p.Limits.MaxContentRating)
	return reach.And(within)
}

func (old *Legacy) group(account LegacyAccount) []LegacyTarget {
	if account.GroupID == 0 {
		return nil
	}
	return old.Groups[account.GroupID]
}

// ownSetting is an account's own setting: what it had, when that was more
// than its group's. An administrator's counts once it is one no longer.
func (old *Legacy) ownSetting(account LegacyAccount) *Setting {
	switch {
	case !old.Restricted && !account.Admin && account.GroupID == 0:
		return &Setting{Mode: ModeAll}
	case !old.Restricted || len(account.Targets) == 0:
		return nil
	}
	return new(settingOf(slices.Concat(old.group(account), account.Targets)))
}

// collections are the profile's own collections.
func (p LegacyProfile) collections() []ProfileTarget {
	var out []ProfileTarget
	for _, t := range p.Targets {
		if !t.All && t.Kind == TargetCollection {
			out = append(out, ProfileTarget{Target: t.Target})
		}
	}
	slices.SortFunc(out, func(a, b ProfileTarget) int { return CompareTargets(a.Target, b.Target) })
	return out
}

// limits are the profile's limits as Live applies them now.
func (p LegacyProfile) limits() access.MaturityLimits {
	limits := p.Limits
	limits.MaxContentRating = Ceiling(p.Child, limits.MaxContentRating, "")
	return limits
}

// settingOf is the setting that has what targets reached together: each
// once, and a playlist group only when its whole source is not there too.
func settingOf(targets []LegacyTarget) Setting {
	seen := map[Target]bool{}
	for _, t := range targets {
		if t.All {
			return Setting{Mode: ModeAll}
		}
		seen[t.Target] = true
	}
	if len(seen) == 0 {
		return Setting{Mode: ModeNone}
	}
	out := Setting{Mode: ModeChosen}
	for t := range seen {
		if t.Kind == TargetSourceGroup && seen[Target{Kind: TargetSource, SourceID: t.SourceID}] {
			continue
		}
		out.Targets = append(out.Targets, t)
	}
	slices.SortFunc(out.Targets, CompareTargets)
	return out
}

// within are the channels a profile's rating limit admits.
func (x *Index) within(p Profile) Set {
	within, _ := x.rated(p.Limits.MaxContentRating)
	return within
}

// madeID is the id of the collection made of channels.
func madeID(channels []string) string {
	sum := sha256.Sum256([]byte(strings.Join(slices.Sorted(slices.Values(channels)), "\x00")))
	return "live-" + hex.EncodeToString(sum[:12])
}

// madeName is the name of a collection made for a profile, and for others that
// could watch the same: how many it is for, that one included.
func madeName(profile string, count int) string {
	profile = strings.TrimSpace(profile)
	if count > 1 {
		return fmt.Sprintf("Channels of %s and %d more", profile, count-1)
	}
	if strings.HasSuffix(strings.ToLower(profile), "s") {
		return profile + "' channels"
	}
	return profile + "'s channels"
}
