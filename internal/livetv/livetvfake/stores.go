package livetvfake

import (
	"cmp"
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

var (
	_ livetv.SourceStore = (*SourceStore)(nil)
	_ livetv.Playability = (*SourceStore)(nil)
	_ livetv.GuideStore  = (*GuideStore)(nil)
)

// SourceStore keeps sources, their configs and their channels in maps. It
// keeps ApplyLineup's rules: a known key keeps its channel id, a new key is
// a new channel, and a channel no longer listed is marked absent.
type SourceStore struct {
	// Now is the store's clock; time.Now unless a test sets it.
	Now func() time.Time

	mu       sync.Mutex
	next     int
	sources  map[string]livetv.Source
	configs  map[string]livetv.SourceConfig
	channels map[string][]livetv.SourceChannel // by source id
	locators map[string]livetv.Secret          // by channel id
	// moved is when each channel's address was last written, by channel id:
	// its version (LocatorVersion).
	moved map[string]time.Time
	// clocks are the sources' removal clocks, by source id; absentAt the
	// clock at which each absent channel left, and absentSeen how many
	// refreshes that moved the clock have not listed it, by channel id
	// (livetv.Source.RemoveUnlistedAfterDays), as sourcestore keeps them.
	clocks     map[string]removalClock
	absentAt   map[string]time.Duration
	absentSeen map[string]int
}

func NewSourceStore() *SourceStore {
	return &SourceStore{Now: time.Now, sources: map[string]livetv.Source{}, configs: map[string]livetv.SourceConfig{},
		channels: map[string][]livetv.SourceChannel{}, locators: map[string]livetv.Secret{}, moved: map[string]time.Time{}, clocks: map[string]removalClock{},
		absentAt: map[string]time.Duration{}, absentSeen: map[string]int{}}
}

func (s *SourceStore) id(prefix string) string {
	s.next++
	return fmt.Sprintf("%s-%d", prefix, s.next)
}

func (s *SourceStore) ListSources(context.Context) ([]livetv.Source, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := slices.Collect(maps.Values(s.sources))
	slices.SortFunc(out, func(a, b livetv.Source) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (s *SourceStore) GetSource(_ context.Context, id string) (livetv.Source, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	source, ok := s.sources[id]
	if !ok {
		return livetv.Source{}, livetv.ErrNotFound
	}
	return source, nil
}

func (s *SourceStore) GetPlaybackSource(ctx context.Context, id string) (livetv.Source, error) {
	return s.GetSource(ctx, id)
}

func (s *SourceStore) apply(source *livetv.Source, edit livetv.SourceEdit) {
	if edit.Name != nil {
		source.Name = *edit.Name
	}
	if edit.RemoveUnlistedAfterDays != nil {
		source.RemoveUnlistedAfterDays = *edit.RemoveUnlistedAfterDays
	}
	if edit.ChangesHeavily != nil {
		source.ChangesHeavily = *edit.ChangesHeavily
	}
	if edit.InferProgramKinds != nil {
		source.InferProgramKinds = *edit.InferProgramKinds
	}
	if edit.Enabled != nil {
		source.Enabled = *edit.Enabled
	}
	if edit.StreamLimit != nil {
		source.StreamLimit = *edit.StreamLimit
	}
	if edit.NumberMode != nil {
		source.NumberMode = *edit.NumberMode
	}
	if edit.NumberStart != nil {
		source.NumberStart = *edit.NumberStart
	}
	if edit.RefreshInterval != nil {
		source.RefreshInterval = *edit.RefreshInterval
	}
	if edit.NewChannels != nil {
		source.NewChannels = *edit.NewChannels
	}
	if edit.FollowedGroups != nil {
		source.FollowedGroups = livetv.NormalizeFollowedGroups(*edit.FollowedGroups)
	}
	if edit.Config != nil {
		s.configs[source.ID] = *edit.Config
		source.ConfigPresent = true
		switch {
		case edit.Config.Tuner != nil:
			source.AddressOrigin, source.AddressFile = livetv.AddressOrigin(edit.Config.Tuner.BaseURL), ""
		case edit.Config.Playlist != nil:
			location := edit.Config.Playlist.Location
			source.AddressOrigin, source.AddressFile = livetv.AddressOrigin(location.URL), location.File
		}
		source.ConfigGeneration++
		source.Status, source.StatusCode = livetv.SourceNeverRefreshed, ""
		source.LastRefreshAt, source.Held = nil, nil
	}
	source.Revision++
	source.UpdatedAt = s.Now()
	if source.CreatedAt.IsZero() {
		source.CreatedAt = source.UpdatedAt
	}
}

func (s *SourceStore) CreateSource(_ context.Context, kind tv.SourceKind, edit livetv.SourceEdit) (livetv.Source, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if kind != tv.SourceKindTuner && kind != tv.SourceKindPlaylist {
		return livetv.Source{}, &livetv.FieldError{Field: "kind", Detail: "must be tuner or playlist"}
	}
	if len(s.sources) >= livetv.MaxSources {
		return livetv.Source{}, livetv.ErrLimitReached
	}
	if m := edit.NumberMode; m != nil && *m != livetv.NumberModeSource && *m != livetv.NumberModeIgnore && *m != livetv.NumberModeListOrder {
		return livetv.Source{}, &livetv.FieldError{Field: "number_mode", Detail: "must be source, ignore or list_order"}
	}
	if edit.NumberStart != nil && (*edit.NumberStart < livetv.MinNumberStart || *edit.NumberStart > livetv.MaxNumberStart) {
		return livetv.Source{}, &livetv.FieldError{Field: "number_start", Detail: outOfRange}
	}
	if err := newChannelsError(edit); err != nil {
		return livetv.Source{}, err
	}
	source := livetv.Source{Source: tv.Source{ID: s.id("source"), Kind: kind}, StreamLimit: livetv.DefaultStreamLimit,
		NumberMode: livetv.NumberModeSource, NumberStart: livetv.MinNumberStart, RefreshInterval: livetv.DefaultRefreshInterval,
		Status: livetv.SourceNeverRefreshed, NewChannels: livetv.NewChannelsOff, FollowedGroups: []string{},
		RemoveUnlistedAfterDays: livetv.DefaultRemoveUnlistedAfterDays, InferProgramKinds: true}
	s.apply(&source, edit)
	s.sources[source.ID] = source
	return source, nil
}

// newChannelsError is the store's refusal of a new channels setting.
func newChannelsError(edit livetv.SourceEdit) error {
	if m := edit.NewChannels; m != nil && *m != livetv.NewChannelsOff && *m != livetv.NewChannelsOn && *m != livetv.NewChannelsGroups {
		return &livetv.FieldError{Field: "new_channels", Detail: "must be off, on or groups"}
	}
	if d := edit.RemoveUnlistedAfterDays; d != nil && (*d < 0 || *d > livetv.MaxRemoveUnlistedAfterDays) {
		return &livetv.FieldError{Field: "remove_unlisted_after_days", Detail: outOfRange}
	}
	if g := edit.FollowedGroups; g != nil {
		return livetv.FollowedGroupsError(*g)
	}
	return nil
}

func (s *SourceStore) UpdateSource(_ context.Context, id string, revision int64, edit livetv.SourceEdit) (livetv.Source, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	source, ok := s.sources[id]
	switch {
	case !ok:
		return livetv.Source{}, livetv.ErrNotFound
	case source.Revision != revision:
		return livetv.Source{}, livetv.ErrStale
	case edit.NumberStart != nil && (*edit.NumberStart < livetv.MinNumberStart || *edit.NumberStart > livetv.MaxNumberStart):
		return livetv.Source{}, &livetv.FieldError{Field: "number_start", Detail: outOfRange}
	}
	if err := newChannelsError(edit); err != nil {
		return livetv.Source{}, err
	}
	before := source
	s.apply(&source, edit)
	if !source.Enabled || edit.Config != nil || source.RefreshInterval != before.RefreshInterval ||
		source.RemoveUnlistedAfterDays != before.RemoveUnlistedAfterDays || source.ChangesHeavily != before.ChangesHeavily {
		s.stopClock(id)
	}
	s.reckon(&source, s.channels[id])
	// Following a group turns on, once, the channels it has.
	if source.NewChannels == livetv.NewChannelsGroups {
		var had []string
		if before.NewChannels == livetv.NewChannelsGroups {
			had = before.FollowedGroups
		}
		for i, c := range s.channels[id] {
			if !c.Enabled && slices.Contains(source.FollowedGroups, c.SourceGroup) && !slices.Contains(had, c.SourceGroup) {
				s.channels[id][i].Enabled = true
				s.channels[id][i].Revision++
				source.TurnedOn++
			}
		}
		source.EnabledCount, source.PresentEnabledCount = enabledCounts(s.channels[id])
	}
	if source.NumberMode == livetv.NumberModeListOrder && (before.NumberMode != source.NumberMode || before.NumberStart != source.NumberStart) {
		channels := s.channels[id]
		var all []int
		for i := range channels {
			if !channels[i].NumberOverridden {
				all = append(all, i)
			}
		}
		numberInListOrder(channels, source.NumberStart, all, true)
	}
	stored := source
	stored.TurnedOn = 0
	s.sources[id] = stored
	return source, nil
}

// numberInListOrder gives the channels at want, in that order, the numbers
// from start on (from after the highest the source gave, when not again)
// that no administrator set, as the database store does: a whole number is
// digits alone.
func numberInListOrder(channels []livetv.SourceChannel, start int, want []int, again bool) {
	taken := map[int64]bool{}
	first := int64(start)
	for _, c := range channels {
		n, whole := wholeNumber(c.Number)
		switch {
		case !whole:
		case c.NumberOverridden:
			taken[n] = true
		case !again:
			first = max(first, n+1)
		}
	}
	for _, i := range want {
		for taken[first] {
			first++
		}
		channels[i].Number = strconv.FormatInt(first, 10)
		first++
	}
}

// wholeNumber reads a number of digits alone, as many as a channel number
// may hold.
func wholeNumber(number string) (int64, bool) {
	if number == "" || len(number) > tv.MaxChannelNumberLen || strings.Trim(number, "0123456789") != "" {
		return 0, false
	}
	n, err := strconv.ParseInt(number, 10, 64)
	return n, err == nil
}

func (s *SourceStore) DeleteSource(_ context.Context, id string, revision int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	source, ok := s.sources[id]
	switch {
	case !ok:
		return livetv.ErrNotFound
	case source.Revision != revision:
		return livetv.ErrStale
	}
	for _, channel := range s.channels[id] {
		delete(s.locators, channel.ID)
	}
	delete(s.sources, id)
	delete(s.configs, id)
	delete(s.channels, id)
	return nil
}

func (s *SourceStore) Config(_ context.Context, id string) (livetv.SourceConfig, int64, error) {
	return s.config(id, false)
}

func (s *SourceStore) EnabledConfig(_ context.Context, id string) (livetv.SourceConfig, int64, error) {
	return s.config(id, true)
}

func (s *SourceStore) config(id string, requireEnabled bool) (livetv.SourceConfig, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	source, ok := s.sources[id]
	if !ok || !source.ConfigPresent {
		return livetv.SourceConfig{}, 0, livetv.ErrNotFound
	}
	if requireEnabled && !source.Enabled {
		return livetv.SourceConfig{}, 0, livetv.ErrNotAvailable
	}
	return s.configs[id], source.ConfigGeneration, nil
}

func (s *SourceStore) LocatorVersion(ctx context.Context, channelID string) (livetv.Secret, int64, time.Time, error) {
	locator, generation, err := s.Locator(ctx, channelID)
	s.mu.Lock()
	defer s.mu.Unlock()
	return locator, generation, s.moved[channelID], err
}

func (s *SourceStore) Locator(_ context.Context, channelID string) (livetv.Secret, int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	locator, ok := s.locators[channelID]
	if !ok {
		for _, channels := range s.channels {
			if slices.ContainsFunc(channels, func(c livetv.SourceChannel) bool { return c.ID == channelID }) {
				// The channel is there and its address is not: after a restore.
				return livetv.Secret{}, 0, livetv.ErrUpstreamUnavailable
			}
		}
		return livetv.Secret{}, 0, livetv.ErrNotFound
	}
	for sourceID, channels := range s.channels {
		if slices.ContainsFunc(channels, func(c livetv.SourceChannel) bool { return c.ID == channelID }) {
			return locator, s.sources[sourceID].ConfigGeneration, nil
		}
	}
	return livetv.Secret{}, 0, livetv.ErrNotFound
}

// DropLocators forgets every stored address, as a restore does.
func (s *SourceStore) DropLocators() {
	s.mu.Lock()
	defer s.mu.Unlock()
	clear(s.locators)
}

func (s *SourceStore) MissingLocators(context.Context) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for id, source := range s.sources {
		if source.Enabled && slices.ContainsFunc(s.channels[id], func(c livetv.SourceChannel) bool {
			_, stored := s.locators[c.ID]
			return c.Present && !stored
		}) {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return out, nil
}

func (s *SourceStore) ApplyLineup(_ context.Context, sourceID string, generation int64, lineup livetv.Lineup) (livetv.RefreshResult, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	source, ok := s.sources[sourceID]
	switch {
	case !ok:
		return livetv.RefreshResult{}, livetv.ErrNotFound
	case source.ConfigGeneration != generation:
		return livetv.RefreshResult{}, livetv.ErrStale
	}
	result := livetv.RefreshResult{Rejected: lineup.Rejected}
	now := s.Now()
	// The removal clock moves on from a successful refresh while the
	// source is on, by at most the bound of the interval in force when the
	// gap began; else it starts again here, or stays stopped while the
	// source is off. A refresh that moved it counts against the channels
	// already absent.
	clock := s.clocks[sourceID]
	running := source.Enabled && clock.at != nil
	if running {
		clock.count += min(max(now.Sub(*clock.at), 0), gapBound(clock.interval))
		clock.interrupted = 0
		for _, c := range s.channels[sourceID] {
			if !c.Present {
				s.absentSeen[c.ID] = min(s.absentSeen[c.ID]+1, seenToRemove)
			}
		}
	}
	clock.at, clock.interval = nil, source.RefreshInterval
	if source.Enabled {
		clock.at = &now
	}
	s.clocks[sourceID] = clock
	seen := 0
	if running {
		seen = 1
	}
	channels := s.channels[sourceID]
	listed := map[string]bool{}
	var unnumbered []int
	for _, entry := range lineup.Channels {
		if entry.Key == "" || listed[entry.Key] {
			continue
		}
		listed[entry.Key] = true
		at := slices.IndexFunc(channels, func(c livetv.SourceChannel) bool { return c.SourceChannelID == entry.Key })
		if at < 0 {
			on := source.NewChannels == livetv.NewChannelsOn ||
				(source.NewChannels == livetv.NewChannelsGroups && slices.Contains(source.FollowedGroups, entry.Group))
			channels = append(channels, livetv.SourceChannel{Channel: tv.Channel{ID: s.id("channel"), SourceID: sourceID,
				SourceChannelID: entry.Key, Enabled: on}})
			at = len(channels) - 1
			result.Added++
		} else if channels[at].SourceName == entry.Name && channels[at].SourceNumber == entry.Number && channels[at].Present {
			result.Unchanged++
		} else {
			result.Updated++
		}
		c := &channels[at]
		delete(s.absentAt, c.ID)
		delete(s.absentSeen, c.ID)
		c.Present, c.LastSeenAt, c.KeyMethod, c.GuideID = true, &now, entry.KeyMethod, entry.GuideID
		c.SourceName, c.SourceNumber, c.SourceGroup = entry.Name, entry.Number, entry.Group
		// An entry that changed gets a fresh verdict; one that did not
		// keeps a mark made at open.
		changed := !s.locators[c.ID].Equal(entry.Locator) || (entry.VideoCodec != "" && entry.VideoCodec != c.VideoCodec) ||
			(entry.AudioCodec != "" && entry.AudioCodec != c.AudioCodec)
		// The source's own verdict wins over one found at open: it has no
		// age, and must not lapse with the older mark's clock.
		if changed || c.UnsupportedAt == nil || entry.Unsupported != "" {
			c.VideoCodec, c.AudioCodec, c.Unsupported, c.UnsupportedAt = entry.VideoCodec, entry.AudioCodec, entry.Unsupported, nil
		}
		if !c.NameOverridden {
			c.Name = entry.Name
		}
		switch {
		case c.NumberOverridden:
		case source.NumberMode == livetv.NumberModeListOrder:
			if c.Number == "" {
				unnumbered = append(unnumbered, at)
			}
		case source.NumberMode != livetv.NumberModeIgnore:
			c.Number = entry.Number
		}
		if !s.locators[c.ID].Equal(entry.Locator) {
			s.locators[c.ID], s.moved[c.ID] = entry.Locator, now
		}
	}
	numberInListOrder(channels, source.NumberStart, unnumbered, false)
	for i := range channels {
		if !listed[channels[i].SourceChannelID] && channels[i].Present {
			channels[i].Present = false
			s.absentAt[channels[i].ID], s.absentSeen[channels[i].ID] = clock.count, seen
			result.Absent++
		}
	}
	if running {
		window := time.Duration(source.RemoveUnlistedAfterDays) * 24 * time.Hour
		channels = slices.DeleteFunc(channels, func(c livetv.SourceChannel) bool {
			if c.Present || clock.count-s.absentAt[c.ID] < window || (window > 0 && s.absentSeen[c.ID] < seenToRemove) {
				return false
			}
			delete(s.absentAt, c.ID)
			delete(s.absentSeen, c.ID)
			delete(s.locators, c.ID)
			result.Removed++
			return true
		})
	}
	s.reckon(&source, channels)
	s.channels[sourceID] = channels
	source.Status, source.StatusCode, source.LastRefreshAt = livetv.SourceOK, "", &now
	source.ChannelCount, source.PresentCount = len(channels), len(lineup.Channels)
	source.EnabledCount, source.PresentEnabledCount = enabledCounts(channels)
	source.MappedCount, source.UnmappedCount, source.SharedGuideIDCount = 0, 0, 0
	for _, c := range channels {
		switch {
		case c.Guide.Match.Matched():
			source.MappedCount++
		case c.Present && c.Guide.Match == livetv.GuideMatchSharedID:
			source.UnmappedCount++
			source.SharedGuideIDCount++
		case c.Present && (c.Guide.Match == "" || c.Guide.Match == livetv.GuideMatchNone):
			source.UnmappedCount++
		}
	}
	if lineup.Capacity > 0 && source.Kind == tv.SourceKindTuner {
		source.StreamLimit = lineup.Capacity
	}
	s.sources[sourceID] = source
	return result, nil
}

func (s *SourceStore) RecordFailure(_ context.Context, sourceID, code string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	source, ok := s.sources[sourceID]
	if !ok {
		return livetv.ErrNotFound
	}
	now := s.Now()
	source.Status, source.StatusCode, source.LastRefreshAt = livetv.SourceFailed, code, &now
	s.stopClock(sourceID)
	clock := s.clocks[sourceID]
	clock.interrupted++
	s.clocks[sourceID] = clock
	s.reckon(&source, s.channels[sourceID])
	s.sources[sourceID] = source
	return nil
}

func (s *SourceStore) ListSourceChannels(_ context.Context, sourceID string) ([]livetv.SourceChannel, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.sources[sourceID]; !ok {
		return nil, livetv.ErrNotFound
	}
	return slices.Clone(s.channels[sourceID]), nil
}

// ListSourceChannelPage is livetv.SourceAdmin.ListSourceChannelPage, by id.
func (s *SourceStore) ListSourceChannelPage(ctx context.Context, sourceID string, query livetv.SourceChannelQuery) (livetv.SourceChannelPage, error) {
	all, err := s.ListSourceChannels(ctx, sourceID)
	if err != nil {
		return livetv.SourceChannelPage{}, err
	}
	limit := query.Limit
	if limit == 0 {
		limit = livetv.DefaultSourceChannelPage
	}
	if limit < 0 || limit > livetv.MaxSourceChannelPage {
		return livetv.SourceChannelPage{}, &livetv.FieldError{Field: "limit", Detail: outOfRange}
	}
	slices.SortFunc(all, func(a, b livetv.SourceChannel) int { return strings.Compare(a.ID, b.ID) })
	var page livetv.SourceChannelPage
	matching := 0
	for _, c := range all {
		if c.ID <= query.After || query.ChannelID != "" && c.ID != query.ChannelID || !keeps(query.SourceChannelFilter, c) {
			continue
		}
		matching++
		if len(page.Channels) == limit {
			page.More = true
			continue
		}
		page.Channels = append(page.Channels, c)
	}
	if query.After == "" {
		page.Matching = &matching
	}
	return page, nil
}

// keeps reports whether a filter keeps a channel.
func keeps(f livetv.SourceChannelFilter, c livetv.SourceChannel) bool {
	search := strings.ToLower(strings.TrimSpace(f.Search))
	switch {
	case f.Group != nil && c.SourceGroup != *f.Group,
		f.Enabled != nil && c.Enabled != *f.Enabled,
		f.Present != nil && c.Present != *f.Present,
		f.Matched != nil && c.Guide.Match.Matched() != *f.Matched,
		f.Match != "" && cmp.Or(c.Guide.Match, livetv.GuideMatchNone) != f.Match,
		f.Playable != nil && (c.Unsupported == "") != *f.Playable,
		search != "" && !slices.ContainsFunc([]string{c.Name, c.SourceName, c.Number, c.SourceGroup, c.GuideID},
			func(v string) bool { return strings.Contains(strings.ToLower(v), search) }):
		return false
	}
	return true
}

// ListSourceGroups is livetv.SourceAdmin.ListSourceGroups.
func (s *SourceStore) ListSourceGroups(ctx context.Context, sourceID string, query livetv.SourceGroupQuery) (livetv.SourceGroupPage, error) {
	all, err := s.ListSourceChannels(ctx, sourceID)
	if err != nil {
		return livetv.SourceGroupPage{}, err
	}
	limit := query.Limit
	switch {
	case limit == 0:
		limit = livetv.DefaultSourceGroupPage
	case limit < 0 || limit > livetv.MaxSourceGroupPage:
		return livetv.SourceGroupPage{}, &livetv.FieldError{Field: "limit", Detail: outOfRange}
	}
	byName := map[string]*livetv.SourceGroup{}
	for _, c := range all {
		g := byName[c.SourceGroup]
		if g == nil {
			g = &livetv.SourceGroup{Name: c.SourceGroup}
			byName[c.SourceGroup] = g
		}
		g.Channels++
		if c.Present {
			g.Present++
		}
		if c.Enabled {
			g.Enabled++
		}
	}
	var page livetv.SourceGroupPage
	for _, name := range slices.Sorted(maps.Keys(byName)) {
		if query.Names != nil && !slices.Contains(query.Names, name) {
			continue
		}
		if query.After != nil && name <= *query.After {
			continue
		}
		if query.Search != "" && !strings.Contains(strings.ToLower(name), strings.ToLower(query.Search)) {
			continue
		}
		if len(page.Groups) == limit {
			page.More = true
			break
		}
		page.Groups = append(page.Groups, *byName[name])
	}
	return page, nil
}

// outOfRange is the detail of a refused number out of its range.
const outOfRange = "out of range"

// SwitchSourceChannels is livetv.SourceAdmin.SwitchSourceChannels.
func (s *SourceStore) SwitchSourceChannels(_ context.Context, sourceID string, change livetv.ChannelSwitch) (livetv.SwitchResult, error) {
	ways := 0
	for _, given := range []bool{change.All, change.Groups != nil, change.ChannelIDs != nil, change.Filter != nil} {
		if given {
			ways++
		}
	}
	if ways != 1 {
		return livetv.SwitchResult{}, &livetv.FieldError{Field: "all", Detail: "exactly one of all, groups, channel_ids and filter"}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	source, ok := s.sources[sourceID]
	if !ok {
		return livetv.SwitchResult{}, livetv.ErrNotFound
	}
	var result livetv.SwitchResult
	channels := s.channels[sourceID]
	selected := func(c livetv.SourceChannel) bool {
		return change.All || slices.Contains(change.Groups, c.SourceGroup) || slices.Contains(change.ChannelIDs, c.ID) ||
			change.Filter != nil && keeps(*change.Filter, c)
	}
	for _, c := range channels {
		if selected(c) {
			result.Matched++
		}
	}
	if change.Expected != nil && *change.Expected != result.Matched {
		return livetv.SwitchResult{}, tv.ErrSwitchCountChanged
	}
	for i := range channels {
		c := &channels[i]
		if !selected(*c) {
			continue
		}
		if c.Enabled == change.Enabled {
			continue
		}
		c.Enabled = change.Enabled
		c.Revision++
		result.Changed++
		if change.Enabled {
			result.TurnedOn = append(result.TurnedOn, c.ID)
		}
	}
	source.EnabledCount, source.PresentEnabledCount = enabledCounts(channels)
	s.sources[sourceID] = source
	return result, nil
}

func enabledCounts(channels []livetv.SourceChannel) (enabled, presentEnabled int) {
	for _, c := range channels {
		if c.Enabled {
			enabled++
			if c.Present {
				presentEnabled++
			}
		}
	}
	return enabled, presentEnabled
}

// GuideDocument is a parsed guide document.
type GuideDocument struct {
	Channels []livetv.GuideChannel
	Programs []livetv.GuideProgram
}

// GuideStore keeps guide sources, their channels and the lineup's mappings.
// Channels is the lineup matching reads; a test fills it.
type GuideStore struct {
	Channels []livetv.MappableChannel
	// Now is the store's clock; time.Now unless a test sets it.
	Now func() time.Time

	mu      sync.Mutex
	next    int
	sources map[string]livetv.GuideSource
	configs map[string]livetv.GuideSourceConfig
	listed  map[string][]livetv.GuideChannel
}

func NewGuideStore() *GuideStore {
	return &GuideStore{Now: time.Now, sources: map[string]livetv.GuideSource{}, configs: map[string]livetv.GuideSourceConfig{}, listed: map[string][]livetv.GuideChannel{}}
}

func (g *GuideStore) apply(source *livetv.GuideSource, edit livetv.GuideSourceEdit) {
	if edit.Name != nil {
		source.Name = *edit.Name
	}
	if edit.Enabled != nil {
		source.Enabled = *edit.Enabled
	}
	if edit.RefreshInterval != nil {
		source.RefreshInterval = *edit.RefreshInterval
	}
	if edit.Scope != nil {
		source.Scope = *edit.Scope
		g.release(*source)
	}
	if edit.Config != nil {
		g.configs[source.ID] = *edit.Config
		source.ConfigPresent = true
		location := edit.Config.Location
		source.AddressOrigin, source.AddressFile = livetv.AddressOrigin(location.URL), location.File
		source.ConfigGeneration++
	}
	source.Revision++
	source.UpdatedAt = g.Now()
	if source.CreatedAt.IsZero() {
		source.CreatedAt = source.UpdatedAt
	}
}

// release sets the channels a guide source holds automatically outside its
// scope back to none, as an edit of the scope does. The caller holds g.mu.
func (g *GuideStore) release(source livetv.GuideSource) {
	for i := range g.Channels {
		c := &g.Channels[i]
		if c.Current.GuideSourceID == source.ID && c.Current.Match != livetv.GuideMatchOverride && !source.Scope.Serves(c.SourceID) {
			c.Current = livetv.GuideMapping{Match: livetv.GuideMatchNone, Placeholder: c.Current.Placeholder}
		}
	}
}

// forgetLiveSource takes a deleted live source out of every scope.
func (g *GuideStore) forgetLiveSource(id string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	for key, source := range g.sources {
		if i := slices.Index(source.Scope.SourceIDs, id); i >= 0 {
			source.Scope.SourceIDs = slices.Delete(slices.Clone(source.Scope.SourceIDs), i, i+1)
			source.Revision++
			g.sources[key] = source
		}
	}
}

func (g *GuideStore) ListGuideSources(context.Context) ([]livetv.GuideSource, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	out := slices.Collect(maps.Values(g.sources))
	slices.SortFunc(out, func(a, b livetv.GuideSource) int { return strings.Compare(a.ID, b.ID) })
	return out, nil
}

func (g *GuideStore) GetGuideSource(_ context.Context, id string) (livetv.GuideSource, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	source, ok := g.sources[id]
	if !ok {
		return livetv.GuideSource{}, livetv.ErrNotFound
	}
	return source, nil
}

func (g *GuideStore) CreateGuideSource(_ context.Context, edit livetv.GuideSourceEdit) (livetv.GuideSource, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if len(g.sources) >= livetv.MaxGuideSources {
		return livetv.GuideSource{}, livetv.ErrLimitReached
	}
	g.next++
	source := livetv.GuideSource{ID: fmt.Sprintf("guide-%d", g.next), RefreshInterval: livetv.DefaultGuideRefresh, Status: livetv.SourceNeverRefreshed}
	g.apply(&source, edit)
	g.sources[source.ID] = source
	return source, nil
}

func (g *GuideStore) UpdateGuideSource(_ context.Context, id string, revision int64, edit livetv.GuideSourceEdit) (livetv.GuideSource, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	source, ok := g.sources[id]
	switch {
	case !ok:
		return livetv.GuideSource{}, livetv.ErrNotFound
	case source.Revision != revision:
		return livetv.GuideSource{}, livetv.ErrStale
	}
	g.apply(&source, edit)
	g.sources[id] = source
	return source, nil
}

func (g *GuideStore) DeleteGuideSource(_ context.Context, id string, revision int64) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	source, ok := g.sources[id]
	switch {
	case !ok:
		return livetv.ErrNotFound
	case source.Revision != revision:
		return livetv.ErrStale
	}
	delete(g.sources, id)
	delete(g.configs, id)
	delete(g.listed, id)
	for i := range g.Channels {
		if g.Channels[i].Current.GuideSourceID == id {
			g.Channels[i].Current = livetv.GuideMapping{Match: livetv.GuideMatchNone, Placeholder: g.Channels[i].Current.Placeholder}
		}
	}
	return nil
}

func (g *GuideStore) Config(_ context.Context, id string) (livetv.GuideSourceConfig, int64, error) {
	return g.config(id, false)
}

func (g *GuideStore) EnabledConfig(_ context.Context, id string) (livetv.GuideSourceConfig, int64, error) {
	return g.config(id, true)
}

func (g *GuideStore) config(id string, requireEnabled bool) (livetv.GuideSourceConfig, int64, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	source, ok := g.sources[id]
	if !ok || !source.ConfigPresent {
		return livetv.GuideSourceConfig{}, 0, livetv.ErrNotFound
	}
	if requireEnabled && !source.Enabled {
		return livetv.GuideSourceConfig{}, 0, livetv.ErrNotAvailable
	}
	return g.configs[id], source.ConfigGeneration, nil
}

func (g *GuideStore) ReplaceGuideChannels(_ context.Context, id string, generation int64, channels []livetv.GuideChannel) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	source, ok := g.sources[id]
	switch {
	case !ok:
		return livetv.ErrNotFound
	case source.ConfigGeneration != generation:
		return livetv.ErrStale
	}
	g.listed[id] = slices.Clone(channels)
	source.ChannelsGeneration++
	g.sources[id] = source
	return nil
}

func (g *GuideStore) AllGuideChannels(_ context.Context, id string) ([]livetv.GuideChannel, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if _, ok := g.sources[id]; !ok {
		return nil, livetv.ErrNotFound
	}
	return slices.Clone(g.listed[id]), nil
}

// GuideChannelsByKey answers the listed guide channels whose key is key,
// or is key but for case.
func (g *GuideStore) GuideChannelsByKey(ctx context.Context, id, key string) ([]livetv.GuideChannel, error) {
	all, err := g.AllGuideChannels(ctx, id)
	if err != nil {
		return nil, err
	}
	var out []livetv.GuideChannel
	for _, c := range all {
		if strings.EqualFold(c.Key, key) {
			out = append(out, c)
		}
	}
	return out, nil
}

func (g *GuideStore) ListGuideChannels(ctx context.Context, id string, query livetv.GuideChannelQuery) (livetv.GuideChannelPage, error) {
	all, err := g.AllGuideChannels(ctx, id)
	if err != nil {
		return livetv.GuideChannelPage{}, err
	}
	slices.SortFunc(all, func(a, b livetv.GuideChannel) int { return strings.Compare(a.Key, b.Key) })
	search := livetv.NormalizeGuideName(query.Search)
	limit := query.Limit
	if limit <= 0 || limit > livetv.MaxGuideChannelPage {
		limit = livetv.MaxGuideChannelPage
	}
	var page livetv.GuideChannelPage
	for _, channel := range all {
		matches := search == "" || strings.Contains(livetv.NormalizeGuideName(channel.Key), search) ||
			slices.ContainsFunc(channel.DisplayNames, func(name string) bool { return strings.Contains(livetv.NormalizeGuideName(name), search) })
		if !matches || (query.After != "" && channel.Key <= query.After) {
			continue
		}
		if len(page.Channels) == limit {
			page.More = true
			break
		}
		page.Channels = append(page.Channels, channel)
	}
	return page, nil
}

func (g *GuideStore) Mappable(context.Context) ([]livetv.MappableChannel, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	scopes := livetv.GuideScopes{}
	for id, source := range g.sources {
		if source.Scope.Limited {
			scopes[id] = livetv.LimitedGuide{Enabled: source.Enabled, SourceIDs: source.Scope.SourceIDs}
		}
	}
	channels := slices.Clone(g.Channels)
	for i := range channels {
		channels[i].Scopes = scopes
	}
	return channels, nil
}

func (g *GuideStore) SetMappings(_ context.Context, mappings map[string]livetv.GuideMapping) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i := range g.Channels {
		if mapping, ok := mappings[g.Channels[i].ID]; ok && mapping.Match != livetv.GuideMatchOverride && mapping.Match != livetv.GuideMatchOff {
			g.Channels[i].Current = mapping
		}
	}
	return nil
}

func (g *GuideStore) SetOverride(_ context.Context, channelID string, _ int64, mapping livetv.GuideMapping) (tv.Channel, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if mapping.Match == livetv.GuideMatchOverride {
		// As the database store: a guide source that is off is never
		// refreshed, so it takes no pick.
		switch source, ok := g.sources[mapping.GuideSourceID]; {
		case !ok:
			return tv.Channel{}, &livetv.FieldError{Field: "guide_source_id", Detail: "no such guide source"}
		case !source.Enabled:
			return tv.Channel{}, &livetv.FieldError{Field: "guide_source_id", Detail: "this guide source is turned off"}
		}
	}
	for i := range g.Channels {
		if g.Channels[i].ID == channelID {
			current := g.Channels[i].Current
			if mapping.Match == livetv.GuideMatchOverride && !g.sources[mapping.GuideSourceID].Scope.Serves(g.Channels[i].SourceID) &&
				(current.Match != livetv.GuideMatchOverride || current.GuideSourceID != mapping.GuideSourceID) {
				return tv.Channel{}, livetv.ScopeRefusesPick()
			}
			g.Channels[i].Current = mapping
			return tv.Channel{ID: channelID, Name: g.Channels[i].Name}, nil
		}
	}
	return tv.Channel{}, livetv.ErrNotFound
}

func (g *GuideStore) RecordGuideRefresh(_ context.Context, id string, status livetv.SourceStatus, code string, stats livetv.GuideStats) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	source, ok := g.sources[id]
	if !ok {
		return livetv.ErrNotFound
	}
	now := g.Now()
	source.Status, source.StatusCode, source.LastRefreshAt = status, code, &now
	if status == livetv.SourceOK {
		source.ChannelCount, source.ProgramCount, source.PublishedGeneration = stats.Channels, stats.Programs, source.ConfigGeneration
	}
	g.sources[id] = source
	return nil
}

// MarkUnplayable is Playability over the fake's channels.
func (s *SourceStore) MarkUnplayable(_ context.Context, channelID string, mark livetv.Unplayable) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, channels := range s.channels {
		for i := range channels {
			if channels[i].ID != channelID {
				continue
			}
			c := &channels[i]
			c.Unsupported, c.VideoCodec, c.AudioCodec, c.UnsupportedAt = mark.Reason, mark.VideoCodec, mark.AudioCodec, nil
			if !mark.Since.IsZero() {
				since := mark.Since
				c.UnsupportedAt = &since
			}
			return nil
		}
	}
	return livetv.ErrNotFound
}

// MarkUnplayableIf is MarkUnplayable while the channel's address is the one of
// version.
func (s *SourceStore) MarkUnplayableIf(ctx context.Context, channelID string, mark livetv.Unplayable, version time.Time) error {
	if _, _, current, err := s.LocatorVersion(ctx, channelID); err != nil || !current.Equal(version) {
		return err
	}
	return s.MarkUnplayable(ctx, channelID, mark)
}

// ClearUnplayable clears a mark made at open, not the source's own.
func (s *SourceStore) ClearUnplayable(ctx context.Context, channelID, video, audio string, version time.Time) error {
	if _, _, current, err := s.LocatorVersion(ctx, channelID); err != nil || !current.Equal(version) {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, channels := range s.channels {
		for i := range channels {
			if c := &channels[i]; c.ID == channelID && c.UnsupportedAt != nil {
				c.Unsupported, c.UnsupportedAt = "", nil
				c.VideoCodec, c.AudioCodec = cmp.Or(video, c.VideoCodec), cmp.Or(audio, c.AudioCodec)
			}
		}
	}
	return nil
}

// Unplayable is Playability over the fake's channels.
func (s *SourceStore) Unplayable(_ context.Context, channelID string, at time.Time) (livetv.Unplayable, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, channels := range s.channels {
		for _, c := range channels {
			if c.ID != channelID || c.Unsupported == "" {
				continue
			}
			mark := livetv.Unplayable{Reason: c.Unsupported, VideoCodec: c.VideoCodec, AudioCodec: c.AudioCodec}
			if c.UnsupportedAt != nil {
				if mark.Since = *c.UnsupportedAt; at.Sub(mark.Since) > livetv.UnplayableFor {
					return livetv.Unplayable{}, false, nil
				}
			}
			return mark, true, nil
		}
	}
	return livetv.Unplayable{}, false, nil
}
