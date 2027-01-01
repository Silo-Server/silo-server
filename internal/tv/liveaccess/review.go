package liveaccess

import (
	"cmp"
	"slices"

	"github.com/Silo-Server/silo-server/internal/access"
)

// ProfileKey names a profile of an account.
type ProfileKey struct {
	UserID    int
	ProfileID string
}

// Account is what access reads of an account.
type Account struct {
	// Admin is a server administrator, who has every channel.
	Admin bool
	// GroupID is its access group, 0 for none.
	GroupID int64
	// Own is its own setting, nil when it follows its group.
	Own *Setting
}

// State is everything that decides who has which channels. A change is
// reviewed by comparing the state before it with the state after it.
type State struct {
	Channels    []Channel
	Collections []Collection
	Groups      map[int64]Setting
	Accounts    map[int]Account
	Profiles    map[ProfileKey]Profile
}

// AccountSetting is the setting in force for an account.
func (s *State) AccountSetting(userID int) Setting {
	account, ok := s.Accounts[userID]
	switch {
	case !ok:
		return Setting{Mode: ModeNone}
	case account.Admin:
		return Setting{Mode: ModeAll}
	case account.Own != nil:
		return *account.Own
	}
	// A group that does not exist has the zero Setting, which has nothing.
	return s.Groups[account.GroupID]
}

// Keys are the profiles in order: by account, then by id.
func (s *State) Keys() []ProfileKey {
	keys := make([]ProfileKey, 0, len(s.Profiles))
	for key := range s.Profiles {
		keys = append(keys, key)
	}
	slices.SortFunc(keys, func(a, b ProfileKey) int {
		return cmp.Or(cmp.Compare(a.UserID, b.UserID), cmp.Compare(a.ProfileID, b.ProfileID))
	})
	return keys
}

// holders are the limited profiles that hold each collection.
func (s *State) holders() map[string][]ProfileKey {
	out := map[string][]ProfileKey{}
	for _, key := range s.Keys() {
		p := s.Profiles[key]
		if !p.Limited {
			continue
		}
		for _, t := range p.Targets {
			if t.Kind == TargetCollection {
				out[t.CollectionID] = append(out[t.CollectionID], key)
			}
		}
	}
	return out
}

// possible is what limits a profile whatever is added to it: its account's
// channels its rating limit admits.
func (s *State) possible(x *Index, key ProfileKey) Set {
	within, _ := x.rated(s.Profiles[key].Limits.MaxContentRating)
	return x.Reach(s.AccountSetting(key.UserID)).And(within)
}

// Approval are the followed channels of a collection that saving a change
// allows for limited profiles. A review lists them.
type Approval struct {
	CollectionID string
	ChannelIDs   []string
}

// Approve completes after, the state a change by an administrator leads to,
// with what the change itself answers for waiting channels, and returns what
// a review has to list:
//
//   - When the first limited profile gets a collection, or a collection one has
//     follows another playlist group, the channels in it now are allowed, as
//     far as a profile that holds it can watch them now. One that is off waits.
//   - A channel put back after it was left out is allowed.
//   - A channel added by hand never waits, and stays allowed if it is later
//     only followed.
//   - A channel left out, moved to another group, or of a group no longer
//     followed, is forgotten.
//
// Only a change an administrator reviewed may be completed so. After any
// other, a source's refresh or a household's own edit of a profile, channels
// wait.
func Approve(before, after *State) []Approval {
	was := make(map[string]Collection, len(before.Collections))
	for _, c := range before.Collections {
		was[c.ID] = c
	}
	heldBefore, held := before.holders(), after.holders()
	x := NewIndex(after.Channels, after.Collections)
	moved := x.moved(before.Channels)
	var approvals []Approval
	after.Collections = slices.Clone(after.Collections)
	for i := range after.Collections {
		c := &after.Collections[i]
		old := was[c.ID]
		inUse := len(held[c.ID]) > 0
		first := inUse && len(heldBefore[c.ID]) == 0
		var newGroups []SourceGroup
		for _, group := range c.Follows {
			if !slices.Contains(old.Follows, group) {
				newGroups = append(newGroups, group)
			}
		}
		can := x.none()
		if inUse && (first || len(newGroups) > 0) {
			for _, key := range held[c.ID] {
				can.or(after.possible(x, key))
			}
			can = can.Without(x.off)
		}
		followed := x.inGroups(c.Follows).Without(x.setOf(c.LeftOut))
		now := can.And(followed)
		if !first {
			now = now.And(x.inGroups(newGroups))
		}
		now.or(followed.And(x.setOf(old.LeftOut)))
		own, allowed := x.setOf(c.Own), x.setOf(c.Allowed).Without(moved)
		if listed := now.Without(own).Without(allowed); inUse && listed.Len() > 0 {
			approvals = append(approvals, Approval{CollectionID: c.ID, ChannelIDs: x.IDs(listed)})
		}
		addedByHand := own.Without(x.setOf(old.Own))
		c.Allowed = x.IDs(allowed.With(now).With(addedByHand).And(followed))
	}
	return approvals
}

// moved are the channels that were in another group in before.
func (x *Index) moved(before []Channel) Set {
	moved := x.none()
	for _, c := range before {
		if place, ok := x.places[c.ID]; ok && x.channels[place].Group != c.Group {
			moved.add(place)
		}
	}
	return moved
}

// ProfileChange is what a change does to one profile. Every list is of
// channel ids in lineup order.
type ProfileChange struct {
	Profile ProfileKey
	// Before and After count the channels it can watch now.
	Before, After int
	// Added and Removed are seen as soon as the change is saved. LaterAdded
	// and LaterRemoved are channels nobody can watch now, seen when they are
	// switched on again.
	Added, Removed           []string
	LaterAdded, LaterRemoved []string
	// Opened are live channels it keeps on which it may now also watch
	// programs with no rating of their own; Closed are those where it no
	// longer may. Adding the channel, giving it a rating and changing the
	// profile's limits all decide that.
	Opened, Closed []string
	// Granted are live channels it keeps that are added to it now and were
	// not before, or only strictly: programs without a rating stay open on
	// them whatever the channel's rating becomes.
	Granted []string
	// Limits is set when its rating or advisory limit changed while it keeps
	// channels: other programs play on them.
	Limits *LimitChange
	// Stays are channels it keeps although a target that gave them went.
	Stays []Stay
	// Waiting are channels that start to wait for it.
	Waiting []string
}

// LimitChange is a profile's limits before and after a change.
type LimitChange struct{ Before, After ProgramLimits }

// ProgramLimits are the limits that decide which programs play. The advisory
// age counts for library files on virtual channels.
type ProgramLimits struct {
	Ceiling         string
	AdvisoryAge     int
	RequireAdvisory bool
	AllowUnrated    bool
}

func programLimits(m access.MaturityLimits) ProgramLimits {
	return ProgramLimits{m.MaxContentRating, m.MaxAdvisoryAge, m.HidesUnadvised(), m.AllowUnratedContent}
}

// Empty reports a change that does nothing to the profile.
func (c ProfileChange) Empty() bool {
	return !c.ChangesAccess() && len(c.Stays)+len(c.Waiting) == 0
}

// ChangesAccess reports a change to what the profile can watch, now or
// later: one an administrator has to review.
func (c ProfileChange) ChangesAccess() bool {
	return len(c.Added)+len(c.Removed)+len(c.LaterAdded)+len(c.LaterRemoved)+len(c.Opened)+len(c.Closed)+len(c.Granted) > 0 || c.Limits != nil
}

// Stay is a channel that stays, and through what.
type Stay struct {
	ChannelID string
	// Via are targets that still give it. Automatic says that a limited
	// profile has it through its limit.
	Via       []Target
	Automatic bool
}

// Diff is what the change from before to after does, for each profile it
// does something to. A profile only one of the states has is compared with
// having nothing. A channel only one of them has is compared by its id.
func Diff(before, after *State) []ProfileChange {
	a, b := newSide(before), newSide(after)
	a.face(b)
	b.face(a)
	keys := after.Keys()
	for _, key := range before.Keys() {
		if _, ok := after.Profiles[key]; !ok {
			keys = append(keys, key)
		}
	}
	var out []ProfileChange
	for _, key := range keys {
		if change := diffProfile(a, b, key); !change.Empty() {
			out = append(out, change)
		}
	}
	return out
}

// side is one of the states a Diff compares, with what it works out once.
type side struct {
	state   *State
	x       *Index
	reaches map[int]Set
	// ratings are rated's answers by ceiling.
	ratings map[string][2]Set
	// places are this side's places on the other, -1 for a channel it
	// lacks; nil when both have the same channels in the same order.
	places []int
}

func newSide(s *State) *side {
	return &side{state: s, x: NewIndex(s.Channels, s.Collections), reaches: map[int]Set{}, ratings: map[string][2]Set{}}
}

func (s *side) access(key ProfileKey) Access {
	p, ok := s.state.Profiles[key]
	if !ok {
		return Access{Channels: s.x.none()}
	}
	account, ok := s.reaches[key.UserID]
	if !ok {
		account = s.x.Reach(s.state.AccountSetting(key.UserID))
		s.reaches[key.UserID] = account
	}
	ceiling := p.Limits.MaxContentRating
	rated, ok := s.ratings[ceiling]
	if !ok {
		rated[0], rated[1] = s.x.rated(ceiling)
		s.ratings[ceiling] = rated
	}
	return s.x.profile(account, p, rated[0], rated[1])
}

// on is set as other's places: other knows the same channels by id, in
// another order when the change adds or removes one.
func (s *side) on(other *side, set Set) Set {
	if s.places == nil {
		return set
	}
	out := other.x.none()
	set.each(func(place int) {
		if there := s.places[place]; there >= 0 {
			out.add(there)
		}
	})
	return out
}

// face works out places.
func (s *side) face(other *side) {
	if len(s.x.channels) == len(other.x.channels) && sameOrder(s.x.channels, other.x.channels) {
		return
	}
	s.places = make([]int, len(s.x.channels))
	for i, c := range s.x.channels {
		place, ok := other.x.places[c.ID]
		if !ok {
			place = -1
		}
		s.places[i] = place
	}
}

func sameOrder(a, b []Channel) bool {
	if len(a) == 0 || &a[0] == &b[0] {
		return true
	}
	for i := range a {
		if a[i].ID != b[i].ID {
			return false
		}
	}
	return true
}

func diffProfile(a, b *side, key ProfileKey) ProfileChange {
	was, is := a.access(key), b.access(key)
	had, has := was.Channels, is.Channels
	hadNow, hasNow := had.Without(a.x.off), has.Without(b.x.off)
	out := ProfileChange{Profile: key, Before: hadNow.Len(), After: hasNow.Len()}

	added, removed := hasNow.Without(a.on(b, hadNow)), hadNow.Without(b.on(a, hasNow))
	out.Added, out.Removed = b.x.IDs(added), a.x.IDs(removed)
	out.LaterAdded = b.x.IDs(has.Without(a.on(b, had)).Without(added))
	out.LaterRemoved = a.x.IDs(had.Without(b.on(a, has)).Without(removed))

	kept := has.And(a.on(b, had))
	opens, opened := b.playsUnrated(key, is), a.on(b, a.playsUnrated(key, was))
	out.Opened = b.x.IDs(kept.And(opens.Without(opened)))
	out.Closed = b.x.IDs(kept.And(opened.Without(opens)))

	out.Granted = b.x.IDs(kept.And(is.Granted).Without(a.on(b, was.Granted)).Without(b.x.virtual))
	limits := LimitChange{programLimits(a.state.Profiles[key].Limits), programLimits(b.state.Profiles[key].Limits)}
	if kept.Len() > 0 && limits.Before != limits.After {
		out.Limits = &limits
	}

	out.Waiting = b.x.IDs(is.Waiting.Without(b.x.off).Without(a.on(b, was.Waiting)))
	out.Stays = stays(a, b, key, is, a.on(b, hadNow).And(hasNow))
	return out
}

// playsUnrated are the live channels of a on which the profile may watch a
// program that has no rating of its own: what the guide and a session decide
// for one (tv's viewer.admitsLiveSlot). Such a program takes the channel's
// rating.
func (s *side) playsUnrated(key ProfileKey, a Access) Set {
	limits := s.state.Profiles[key].Limits
	live := a.Channels.Without(s.x.virtual)
	if limits.HidesUnadvised() {
		live = live.And(a.Granted)
	}
	if !access.HasCeiling(limits.MaxContentRating) || limits.AllowUnratedContent {
		return live
	}
	// A rating on a channel the profile has is within its limit.
	plays := live.And(a.Granted)
	live.each(func(place int) {
		if s.x.channels[place].Rating != "" {
			plays.add(place)
		}
	})
	return plays
}

// gives are the targets that decide what a profile has, and what each gives
// it: its own when it is limited, else its account's. A setting of every
// channel or none has no targets.
func (s *side) gives(key ProfileKey) map[Target]Set {
	p, ok := s.state.Profiles[key]
	out := map[Target]Set{}
	if ok && p.Limited {
		for _, t := range p.Targets {
			ready, _ := s.x.profileTarget(t.Target)
			out[t.Target] = ready
		}
		return out
	}
	if setting := s.state.AccountSetting(key.UserID); ok && setting.Mode == ModeChosen {
		for _, t := range setting.Targets {
			out[t] = s.x.target(t)
		}
	}
	return out
}

// stays are the channels of kept, those the profile could and still can
// watch, that a target gave it before and no longer does.
func stays(a, b *side, key ProfileKey, is Access, kept Set) []Stay {
	before, after := a.gives(key), b.gives(key)
	gone := b.x.none()
	for t, gave := range before {
		gone.or(a.on(b, gave).Without(after[t]))
	}
	still := gone.And(kept)
	if p := b.state.Profiles[key]; !p.Limited && b.state.AccountSetting(key.UserID).Mode == ModeAll {
		return nil // it has everything now: nothing to explain
	}
	targets := make([]Target, 0, len(after))
	for t := range after {
		targets = append(targets, t)
	}
	slices.SortFunc(targets, CompareTargets)
	var out []Stay
	still.each(func(place int) {
		stay := Stay{ChannelID: b.x.channels[place].ID, Automatic: is.Automatic.Has(place)}
		for _, t := range targets {
			if after[t].Has(place) {
				stay.Via = append(stay.Via, t)
			}
		}
		out = append(out, stay)
	})
	return out
}

// CompareTargets orders targets: virtual channels, sources, playlist groups,
// collections, channels, then by what they name.
func CompareTargets(a, b Target) int {
	return cmp.Or(cmp.Compare(kindRank(a.Kind), kindRank(b.Kind)), cmp.Compare(a.SourceID, b.SourceID), cmp.Compare(a.Group, b.Group),
		cmp.Compare(a.CollectionID, b.CollectionID), cmp.Compare(a.ChannelID, b.ChannelID))
}

func kindRank(kind TargetKind) int {
	return slices.Index([]TargetKind{TargetVirtual, TargetSource, TargetSourceGroup, TargetCollection, TargetChannel}, kind)
}
