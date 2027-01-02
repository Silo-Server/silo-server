package liveaccess

import (
	"github.com/Silo-Server/silo-server/internal/access"
)

// Mode is how much of Live a group or an account has.
type Mode string

const (
	// ModeAll is every channel, those added later included.
	ModeAll Mode = "all"
	// ModeChosen is what the setting's targets reach.
	ModeChosen Mode = "chosen"
	// ModeNone is no channel.
	ModeNone Mode = "none"
)

// TargetKind is what a target names.
type TargetKind string

const (
	// TargetVirtual is every channel made from the library.
	TargetVirtual TargetKind = "virtual"
	// TargetSource is every channel of a tuner or playlist.
	TargetSource TargetKind = "source"
	// TargetSourceGroup is every channel of a playlist group.
	TargetSourceGroup TargetKind = "source_group"
	// TargetCollection is every channel of a collection.
	TargetCollection TargetKind = "collection"
	// TargetChannel is one channel.
	TargetChannel TargetKind = "channel"
)

// Target is what someone has access to. Only the members its kind takes are
// set. All kinds but TargetChannel include channels added later.
type Target struct {
	Kind         TargetKind
	SourceID     string
	Group        string
	CollectionID string
	ChannelID    string
}

// Setting is a group's access, or an account's own.
type Setting struct {
	Mode Mode
	// Targets count in ModeChosen only.
	Targets []Target
}

// ProfileTarget is a channel or collection an administrator added to a
// limited profile.
type ProfileTarget struct {
	Target
	// Strict reaches channels without opening the programs a grant opens:
	// those with no rating, or no advisory age. The conversion keeps with it
	// what a profile could watch before as strict as it was.
	Strict bool
}

// ChildCeiling is the rating limit Live applies to a child profile that has
// none.
const ChildCeiling = "PG"

// Profile is what access reads of a profile.
type Profile struct {
	// Child is a kids profile.
	Child bool
	// Limited is a profile an administrator adds channels to: see IsLimited.
	Limited bool
	// Limits are the limits in force (Ceiling included).
	Limits access.MaturityLimits
	// Targets count for a limited profile only, and only channels and
	// collections do.
	Targets []ProfileTarget
}

// IsLimited reports whether a profile has less than its account: a child, one
// with a rating limit, or one that hides titles without an advisory age.
// stored are the limits on the profile's own row. A limit that a policy adds
// for one request does not make a profile limited: no administrator could then
// add a channel to it.
func IsLimited(child bool, stored access.MaturityLimits) bool {
	return child || access.HasCeiling(stored.MaxContentRating) || stored.HidesUnadvised()
}

// Ceiling is the rating limit Live applies to a profile: the stricter of its
// row's and its request's. A child's row without one counts as ChildCeiling, so
// that a request's limit never raises it.
func Ceiling(child bool, stored, request string) string {
	if child && !access.HasCeiling(stored) {
		stored = ChildCeiling
	}
	return access.StricterCeiling(stored, request)
}

// Access is what one profile has.
type Access struct {
	// Channels are the channels it has.
	Channels Set
	// Automatic are the virtual channels a limited profile has through its
	// limit alone.
	Automatic Set
	// Granted are the channels an administrator added to a limited profile
	// by a target that is not strict. On them it may also watch programs
	// with no rating or no advisory age.
	Granted Set
	// Waiting are the channels a limited profile would have through a
	// collection once an administrator allows them in it.
	Waiting Set
}

// Reach is what a setting reaches.
func (x *Index) Reach(s Setting) Set {
	switch s.Mode {
	case ModeAll:
		return x.all()
	case ModeChosen:
		reach := x.none()
		for _, t := range s.Targets {
			reach.or(x.target(t))
		}
		return reach
	}
	return x.none()
}

// target is every channel t names, waiting ones included.
func (x *Index) target(t Target) Set {
	switch t.Kind {
	case TargetVirtual:
		return x.virtual
	case TargetSource:
		set := x.none()
		set.addAll(x.sources[t.SourceID])
		return set
	case TargetSourceGroup:
		return x.inGroups([]SourceGroup{{t.SourceID, t.Group}})
	case TargetCollection:
		return x.collections[t.CollectionID].all
	case TargetChannel:
		return x.setOf([]string{t.ChannelID})
	}
	return nil
}

// profileTarget is what t gives a limited profile, and what waits in it.
func (x *Index) profileTarget(t Target) (ready, waiting Set) {
	switch t.Kind {
	case TargetCollection:
		c := x.collections[t.CollectionID]
		return c.all.Without(c.waiting), c.waiting
	case TargetChannel:
		return x.target(t), nil
	}
	return nil, nil
}

// Profile is what p has of account, its account's channels (Reach).
func (x *Index) Profile(account Set, p Profile) Access {
	within, automatic := x.rated(p.Limits.MaxContentRating)
	return x.profile(account, p, within, automatic)
}

// profile is Profile with what rated says of p's ceiling.
func (x *Index) profile(account Set, p Profile, within, automatic Set) Access {
	possible := account.And(within)
	if !p.Limited {
		return Access{Channels: possible}
	}
	added, granted, waiting := x.none(), x.none(), x.none()
	for _, t := range p.Targets {
		ready, waits := x.profileTarget(t.Target)
		added.or(ready)
		waiting.or(waits)
		if !t.Strict {
			granted.or(ready)
		}
	}
	a := Access{Automatic: possible.And(automatic), Granted: possible.And(granted)}
	a.Channels = a.Automatic.With(possible.And(added))
	a.Waiting = possible.And(waiting).Without(a.Channels)
	return a
}

// rated splits the channels by their own rating under ceiling: those it
// admits, which one without a rating always is, and the virtual ones a limited
// profile has automatically, which need a rating the server can read.
func (x *Index) rated(ceiling string) (within, automatic Set) {
	within, automatic = x.none(), x.none()
	type verdict struct{ within, known bool }
	verdicts := map[string]verdict{}
	for place, c := range x.channels {
		v, ok := verdicts[c.Rating]
		if !ok {
			age := access.StoredRating(c.Rating)
			v.known = age != nil && *age != access.UnrecognizedRatingAge
			v.within = c.Rating == "" || access.RatingAllowed(c.Rating, ceiling)
			verdicts[c.Rating] = v
		}
		if !v.within {
			continue
		}
		within.add(place)
		if c.Virtual && v.known {
			automatic.add(place)
		}
	}
	return within, automatic
}
