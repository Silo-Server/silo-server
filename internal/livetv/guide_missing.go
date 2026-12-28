package livetv

import (
	"strings"
	"time"
)

// A guide's document varies: one refresh lists a channel, the next leaves
// it out, a later one brings it back. A live channel whose guide channel is
// missing from an applied refresh keeps its mapping and the listings it has,
// and gets nothing new, until GuideKeepRefreshes refreshes in a row over
// GuideKeepFor or more have left it out. Then the mapping is judged again
// from nothing and the listings go. Both bounds hold: a guide read every
// quarter of an hour is not given up on within the hour, nor one read once a
// week after a single miss.
//
// Missing is a guide channel that is not in the document, and one the
// document gives no program that ends after now: an old copy of a channel
// says nothing of what is on. A refresh that failed or was held says
// nothing either way and is not counted.
const (
	GuideKeepRefreshes = 3
	GuideKeepFor       = 24 * time.Hour
)

// GuideMissesOver reports that a channel whose guide channel misses applied
// refreshes in a row have left out, the first at since, keeps its listings
// no longer.
func GuideMissesOver(misses int, since, now time.Time) bool {
	return misses >= GuideKeepRefreshes && now.Sub(since) >= GuideKeepFor
}

// weaker reports a match found now that does not stand against a mapping
// whose guide channel is missing: none; or one by name alone against a
// guide id, kept or refused, unless the guide names that channel for the
// first time and so has most likely renamed the id.
func (x guideIndex) weaker(found, current GuideMapping) bool {
	switch found.Match {
	case GuideMatchNone:
		return true
	case GuideMatchName:
		return current.Match == GuideMatchSharedID || current.Match == GuideMatchID && !x.guide[found.ChannelKey].New
	default:
		return false
	}
}

// keeps reports a channel that keeps the mapping it has because its guide
// channel is missing:
//
//   - by guide id, or refused as shared_id: the document does not list the
//     guide channel, and the channel's guide id still names it. A guide id
//     the source changed is no miss.
//   - by name: the document does not list the guide channel; or lists it
//     under another name that resembles the channel's. A name that two guide
//     channels now have is refused at once, as it always is.
func (x guideIndex) keeps(guideSourceID string, c MappableChannel) bool {
	current := c.Current
	if c.LastMiss || current.GuideSourceID != guideSourceID || current.ChannelKey == "" {
		return false
	}
	guide, listed := x.guide[current.ChannelKey]
	switch current.Match {
	case GuideMatchID, GuideMatchSharedID:
		return !listed && strings.EqualFold(BoundKey(strings.TrimSpace(c.GuideID)), current.ChannelKey)
	case GuideMatchName:
		if !listed {
			return true
		}
		if x.ambiguous[guide.Key] || len(x.byName[NormalizeGuideName(c.Name)]) > 1 {
			return false
		}
		offered, stray := guideOffers(guide, x.declared[guide.Key])
		return judge(parseName(c.Name), offered, stray).resembles
	default:
		return false
	}
}

// missing reports a mapping of the source whose guide channel has nothing
// to show from this document: not listed, or no program ahead.
func (x guideIndex) missing(guideSourceID string, m GuideMapping) bool {
	if m.GuideSourceID != guideSourceID || !m.Match.Matched() {
		return false
	}
	guide, listed := x.guide[m.ChannelKey]
	return !listed || guide.NoPrograms || guide.NothingAhead
}
