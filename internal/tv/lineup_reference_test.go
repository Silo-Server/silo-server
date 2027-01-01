package tv

import (
	"cmp"
	"slices"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// refLineup is what the reference projection lays out for a profile.
type refLineup struct {
	viewer      viewer
	channels    []VisibleChannel
	collections []VisibleCollection
	offered     []VisibleCollection
	granted     map[string]struct{}
	hideable    map[string]struct{}
	index       map[string]int
	// idle are the channels the profile reads by id alone: it may watch
	// nothing on them.
	idle      map[string]VisibleChannel
	listedAll []VisibleChannel
}

// referenceLineup lays out one profile's lineup by itself, with no shared base:
// the plain form of the rules, which the shared lineup is checked against
// (TestSharedLineupsAnswerAsTheReference). It applies rules 3 to 5 to
// channels, which the store already narrowed by rule 2, and lays the result out
// for the profile. members are the collections' channels, each collection's in
// position order.
func referenceLineup(v viewer, channels []Channel, collections []Collection, members []CollectionChannel, rated map[string]string) refLineup {
	l := refLineup{viewer: v, granted: map[string]struct{}{}, hideable: map[string]struct{}{}, idle: map[string]VisibleChannel{}}
	l.channels = make([]VisibleChannel, 0, len(channels))
	for _, channel := range channels {
		has, granted := referenceAccess(v, channel, members)
		if !has {
			continue
		}
		if granted {
			l.granted[channel.ID] = struct{}{}
		}
		_, favorite := v.favorites[channel.ID]
		if referenceIdle(v.limits.MaxContentRating, channel, granted, rated[channel.ID]) {
			l.idle[channel.ID] = VisibleChannel{Channel: channel, Favorite: favorite}
			continue
		}
		l.channels = append(l.channels, VisibleChannel{Channel: channel, Favorite: favorite})
	}
	sortChannels(l.channels)
	visible := make(map[string]*VisibleChannel, len(l.channels))
	l.index = make(map[string]int, len(l.channels))
	for i := range l.channels {
		visible[l.channels[i].ID] = &l.channels[i]
		l.index[l.channels[i].ID] = i
	}

	// A collection is shown when the profile has not hidden it, it is a filter
	// in the guide and, for a limited profile, it was added to the profile. Not
	// showing a collection restricts nothing.
	//
	// A collection is offered when it is shown or would be but for the
	// profile's own mark. The mark counts for nothing on a collection that is not
	// offered: the profile cannot see such a collection to take the mark
	// back, so it must not unlist the collection's channels, and what joins
	// or leaves a collection the profile is not shown must not reach it.
	offered := make(map[string]bool, len(collections))
	for _, collection := range collections {
		given := !v.limited
		for _, target := range v.targets {
			given = given || target.CollectionID == collection.ID
		}
		offered[collection.ID] = collection.DefaultVisible && given
	}
	offeredChannels := map[string][]string{}
	inShown, inHidden := map[string]bool{}, map[string]bool{}
	for _, member := range members {
		if visible[member.ChannelID] == nil || !offered[member.CollectionID] {
			continue
		}
		offeredChannels[member.CollectionID] = append(offeredChannels[member.CollectionID], member.ChannelID)
		if _, hidden := v.hidden[member.CollectionID]; hidden {
			inHidden[member.ChannelID] = true
		} else {
			inShown[member.ChannelID] = true
		}
	}
	unlisted := 0
	for i := range l.channels {
		channel := &l.channels[i]
		channel.Listed = channel.Favorite || inShown[channel.ID] || !inHidden[channel.ID]
		if !channel.Listed {
			unlisted++
		}
	}
	if unlisted == 0 {
		l.listedAll = l.channels[:len(l.channels):len(l.channels)]
	} else {
		l.listedAll = make([]VisibleChannel, 0, len(l.channels)-unlisted)
		for _, channel := range l.channels {
			if channel.Listed {
				l.listedAll = append(l.listedAll, channel)
			}
		}
	}
	for _, collection := range collections {
		ids := offeredChannels[collection.ID]
		if len(ids) == 0 {
			continue
		}
		switch collection.ChannelOrder {
		case ChannelOrderNumber:
			sortIDsByChannel(ids, visible)
		case ChannelOrderName:
			slices.SortFunc(ids, func(a, b string) int {
				return cmp.Or(compareNames(visible[a].Channel, visible[b].Channel), cmp.Compare(a, b))
			})
		}
		_, hidden := v.hidden[collection.ID]
		l.hideable[collection.ID] = struct{}{}
		l.offered = append(l.offered, VisibleCollection{Collection: collection, ChannelIDs: ids, Hidden: hidden})
		if !hidden {
			l.collections = append(l.collections, VisibleCollection{Collection: collection, ChannelIDs: ids})
		}
	}
	return l
}

// seenChannels are the channels the lineup's profile sees, in lineup order.
func (l lineup) seenChannels() []VisibleChannel {
	out := make([]VisibleChannel, 0, l.seenLen())
	for k := range l.seenLen() {
		out = append(out, l.visible(l.seenAt(k)))
	}
	return out
}

// sortIDsByChannel puts channel ids in lineup order, reading each
// channel's number and name once.
func sortIDsByChannel(ids []string, visible map[string]*VisibleChannel) {
	keys := make([]channelKey, len(ids))
	for i, id := range ids {
		keys[i] = keyOf(visible[id].Channel, i)
	}
	slices.SortFunc(keys, compareKeys)
	sorted := make([]string, len(ids))
	for i, k := range keys {
		sorted[i] = ids[k.index]
	}
	copy(ids, sorted)
}

// sortChannels puts channels in lineup order (compareKeys). It reads
// each channel's number and name once and sorts small keys, not the
// channels: a lineup with live channels can hold tens of thousands.
func sortChannels(channels []VisibleChannel) {
	keys := make([]channelKey, len(channels))
	for i := range channels {
		keys[i] = keyOf(channels[i].Channel, i)
	}
	slices.SortFunc(keys, compareKeys)
	sorted := make([]VisibleChannel, len(channels))
	for i, k := range keys {
		sorted[i] = channels[k.index]
	}
	copy(channels, sorted)
}

// referenceIdle reports a live channel with nothing for a profile with a
// ceiling: one without a rating, unless it is granted or a program ahead is
// rated within the ceiling.
func referenceIdle(ceiling string, channel Channel, granted bool, ahead string) bool {
	if ceiling == "" || channel.SourceID == ScheduledSourceID || channel.ContentRating != "" {
		return false
	}
	return ceiling == "BOGUS" || !granted && (ahead == "" || !access.RatingAllowed(ahead, ceiling))
}

// referenceAccess is live access in its plain form, for one channel: whether
// the profile has it, and whether its programs without a rating are open to
// the profile because it was added to it.
func referenceAccess(v viewer, channel Channel, members []CollectionChannel) (has, granted bool) {
	names := func(t liveaccess.Target) (named, waiting bool) {
		switch t.Kind {
		case liveaccess.TargetVirtual:
			return !channel.isLive(), false
		case liveaccess.TargetSource:
			return channel.isLive() && channel.SourceID == t.SourceID, false
		case liveaccess.TargetSourceGroup:
			return channel.isLive() && channel.SourceID == t.SourceID && channel.SourceGroup == t.Group, false
		case liveaccess.TargetChannel:
			return channel.ID == t.ChannelID, false
		}
		for _, m := range members {
			if m.CollectionID == t.CollectionID && m.ChannelID == channel.ID {
				return true, m.Waiting
			}
		}
		return false, false
	}
	account := v.setting.Mode == liveaccess.ModeAll
	if v.setting.Mode == liveaccess.ModeChosen {
		for _, t := range v.setting.Targets {
			named, _ := names(t)
			account = account || named
		}
	}
	if !account || channel.ContentRating != "" && !access.RatingAllowed(channel.ContentRating, v.limits.MaxContentRating) {
		return false, false
	}
	if !v.limited {
		return true, false
	}
	age := access.StoredRating(channel.ContentRating)
	has = !channel.isLive() && age != nil && *age != access.UnrecognizedRatingAge
	for _, t := range v.targets {
		if named, waiting := names(t.Target); named && !waiting {
			has, granted = true, granted || !t.Strict
		}
	}
	return has, granted
}
