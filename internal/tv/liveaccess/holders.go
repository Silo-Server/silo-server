package liveaccess

import (
	"cmp"
	"maps"
	"slices"
)

// Subject is who has a setting: a group, an account, or, with both of the
// last, a limited profile.
type Subject struct {
	GroupID   int64
	UserID    int
	ProfileID string
}

// Compare orders groups before accounts before profiles, each by id.
func (a Subject) Compare(b Subject) int {
	rank := func(s Subject) int {
		switch {
		case s.GroupID != 0:
			return 0
		case s.ProfileID == "":
			return 1
		}
		return 2
	}
	return cmp.Or(cmp.Compare(rank(a), rank(b)), cmp.Compare(a.GroupID, b.GroupID), cmp.Compare(a.UserID, b.UserID), cmp.Compare(a.ProfileID, b.ProfileID))
}

// Subjects are all whose access can be set, in order: groups, accounts that
// are no administrator's, and limited profiles.
func (s *State) Subjects() []Subject {
	out := []Subject{}
	for id := range s.Groups {
		out = append(out, Subject{GroupID: id})
	}
	for id, account := range s.Accounts {
		if !account.Admin {
			out = append(out, Subject{UserID: id})
		}
	}
	for key, p := range s.Profiles {
		if p.Limited {
			out = append(out, Subject{UserID: key.UserID, ProfileID: key.ProfileID})
		}
	}
	slices.SortFunc(out, Subject.Compare)
	return out
}

// Holder is what a subject's own setting gives it of some channels.
type Holder struct {
	Subject
	Mode Mode
	// Has is set when the setting gives it what was asked about: all channels,
	// the collection asked about, or any of a source's.
	Has bool
	// Channels counts those it can watch now, and Via are the targets that give
	// them.
	Channels int
	Via      []Target
	// UsedBy are the accounts that follow a group.
	UsedBy []int
	// The rest of them, for a limited profile.
	NotInAccount, AboveLimit, Waiting int
}

// Holders are who holds a source or a collection.
type Holders struct {
	// Channels counts the target's channels that are not off.
	Channels int
	// Waiting are a collection's channels that wait for an administrator. None
	// do while no limited profile has the collection, nor one that is off.
	Waiting []string
	// Holders are the groups, the accounts with a setting of their own and the
	// limited profiles, those that don't have the target included.
	Holders []Holder
}

// Holders lists who holds target, a source, the virtual channels or a
// collection.
func (s *State) Holders(target Target) Holders { return newSide(s).holders(target, s.holders()) }

// CollectionSummary is who holds a collection and how many of its channels
// wait.
type CollectionSummary struct {
	Holders []Subject
	Waiting int
}

// CollectionSummaries are those of every collection, by its id, as Holders
// has them. They work out nobody's channels.
func (s *State) CollectionSummaries() map[string]CollectionSummary {
	given := map[string][]Subject{}
	every := []Subject{} // have all channels
	limited := map[string]bool{}
	for _, subject := range s.Subjects() {
		var setting Setting
		switch {
		case subject.ProfileID != "":
			for _, t := range s.Profiles[ProfileKey{UserID: subject.UserID, ProfileID: subject.ProfileID}].Targets {
				if t.Kind == TargetCollection {
					limited[t.CollectionID] = true
					given[t.CollectionID] = append(given[t.CollectionID], subject)
				}
			}
			continue
		case subject.GroupID != 0:
			setting = s.Groups[subject.GroupID]
		default:
			if own := s.Accounts[subject.UserID].Own; own != nil {
				setting = *own
			}
		}
		switch setting.Mode {
		case ModeAll:
			every = append(every, subject)
		case ModeChosen:
			for _, t := range setting.Targets {
				if t.Kind == TargetCollection {
					given[t.CollectionID] = append(given[t.CollectionID], subject)
				}
			}
		}
	}
	x := NewIndex(s.Channels, s.Collections)
	out := make(map[string]CollectionSummary, len(s.Collections))
	for _, c := range s.Collections {
		summary := CollectionSummary{Holders: slices.Concat(every, given[c.ID])}
		slices.SortFunc(summary.Holders, Subject.Compare)
		if limited[c.ID] {
			summary.Waiting = x.collections[c.ID].waiting.Without(x.off).Len()
		}
		out[c.ID] = summary
	}
	return out
}

func (s *side) holders(target Target, held map[string][]ProfileKey) Holders {
	x := s.x
	asked := x.target(target)
	on := asked.Without(x.off)
	out := Holders{Channels: on.Len()}
	if target.Kind == TargetCollection && len(held[target.CollectionID]) > 0 {
		out.Waiting = x.IDs(x.collections[target.CollectionID].waiting.Without(x.off))
	}
	followers := map[int64][]int{}
	for _, id := range slices.Sorted(maps.Keys(s.state.Accounts)) {
		if account := s.state.Accounts[id]; !account.Admin && account.Own == nil {
			followers[account.GroupID] = append(followers[account.GroupID], id)
		}
	}
	for _, subject := range s.state.Subjects() {
		h := Holder{Subject: subject}
		switch {
		case subject.ProfileID != "":
			h = s.limitedHolder(ProfileKey{UserID: subject.UserID, ProfileID: subject.ProfileID}, target, on)
		case subject.GroupID != 0:
			h.UsedBy = followers[subject.GroupID]
			s.settingHolder(&h, s.state.Groups[subject.GroupID], target, on)
		default:
			own := s.state.Accounts[subject.UserID].Own
			if own == nil {
				continue
			}
			s.settingHolder(&h, *own, target, on)
		}
		out.Holders = append(out.Holders, h)
	}
	return out
}

func (s *side) settingHolder(h *Holder, setting Setting, target Target, on Set) {
	h.Mode = setting.Mode
	h.Channels = s.x.Reach(setting).And(on).Len()
	if setting.Mode == ModeChosen {
		gives := make(map[Target]Set, len(setting.Targets))
		for _, t := range setting.Targets {
			gives[t] = s.x.target(t)
		}
		h.Via = via(gives, on)
	}
	h.Has = setting.Mode == ModeAll || target.Kind != TargetCollection && h.Channels > 0 ||
		setting.Mode == ModeChosen && slices.Contains(setting.Targets, target)
}

func (s *side) limitedHolder(key ProfileKey, target Target, on Set) Holder {
	p, a := s.state.Profiles[key], s.access(key)
	within := s.ratings[p.Limits.MaxContentRating][0] // access filled it in
	could := on.And(s.reaches[key.UserID])
	h := Holder{Subject: Subject{UserID: key.UserID, ProfileID: key.ProfileID}, Mode: ModeChosen, Channels: a.Channels.And(on).Len(),
		NotInAccount: on.Without(could).Len(), AboveLimit: could.Without(within).Len(), Waiting: a.Waiting.And(on).Len()}
	h.Via = via(s.gives(key), a.Channels.And(on))
	h.Has = target.Kind != TargetCollection && h.Channels+h.Waiting > 0 ||
		slices.ContainsFunc(p.Targets, func(t ProfileTarget) bool { return t.Target == target })
	return h
}
