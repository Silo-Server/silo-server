package liveaccess

// CollectionFit is what a collection would give a subject.
type CollectionFit struct {
	CollectionID string
	// Channels counts all it holds, and Off those of them that are off.
	Channels, Off int
	// Ready counts those the subject has through it. The rest, for a limited
	// profile, is not in its account's access, above its rating limit, or
	// waits.
	Ready, NotInAccount, AboveLimit, Waiting int
	// CoveredBy is a source that is chosen and has all its channels, "" for
	// none.
	CoveredBy string
}

// Draft is what a setting that isn't saved would give.
type Draft struct {
	// Channels counts what the subject could watch now.
	Channels int
	// Automatic are the virtual channels a limited profile has through its
	// limit.
	Automatic   []string
	Collections []CollectionFit
}

// DraftSetting is what setting would give a group or an account.
func (s *State) DraftSetting(setting Setting) Draft {
	x := NewIndex(s.Channels, s.Collections)
	out := Draft{Channels: x.Reach(setting).Without(x.off).Len()}
	for _, c := range s.Collections {
		all := x.collections[c.ID].all
		fit := CollectionFit{CollectionID: c.ID, Channels: all.Len(), Off: all.And(x.off).Len()}
		fit.Ready = fit.Channels - fit.Off
		if setting.Mode == ModeChosen && fit.Channels > 0 {
			for _, t := range setting.Targets {
				if (t.Kind == TargetSource || t.Kind == TargetVirtual) && all.Without(x.target(t)).Len() == 0 {
					fit.CoveredBy = t.SourceID
					if t.Kind == TargetVirtual {
						fit.CoveredBy = string(TargetVirtual)
					}
				}
			}
		}
		out.Collections = append(out.Collections, fit)
	}
	return out
}

// DraftProfile is what targets would give a limited profile. A collection
// that would be the first such profile's gives the channels it holds now, as
// saving allows them (Approve).
func (s *State) DraftProfile(key ProfileKey, targets []Target) Draft {
	before, after := *s, *s
	p := s.Profiles[key]
	p.Targets = nil
	for _, t := range targets {
		p.Targets = append(p.Targets, ProfileTarget{Target: t})
	}
	after.Profiles = make(map[ProfileKey]Profile, len(s.Profiles))
	for k, other := range s.Profiles {
		after.Profiles[k] = other
	}
	after.Profiles[key] = p
	Approve(&before, &after)
	side := newSide(&after)
	x := side.x
	a := side.access(key)
	out := Draft{Channels: a.Channels.Without(x.off).Len(), Automatic: x.IDs(a.Automatic.Without(x.off))}

	holders := s.holders()
	account := side.reaches[key.UserID]
	within := side.ratings[p.Limits.MaxContentRating][0]
	for _, c := range s.Collections {
		m := x.collections[c.ID]
		on := m.all.Without(x.off)
		fit := CollectionFit{CollectionID: c.ID, Channels: m.all.Len(), Off: m.all.And(x.off).Len()}
		fit.NotInAccount = on.Without(account).Len()
		could := on.And(account)
		fit.AboveLimit = could.Without(within).Len()
		could = could.And(within)
		if len(holders[c.ID]) > 0 {
			fit.Waiting = could.And(m.waiting).Len()
		}
		fit.Ready = could.Len() - fit.Waiting
		out.Collections = append(out.Collections, fit)
	}
	return out
}
