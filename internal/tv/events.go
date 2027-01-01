package tv

import (
	"context"
	"log/slog"
	"slices"

	"github.com/Silo-Server/silo-server/internal/access"
	evt "github.com/Silo-Server/silo-server/internal/events"
)

// The events a profile's connection receives on the events socket's tv
// channel. Each carries the profile's lineup revision and nothing else.
const (
	// EventGuideChanged says programs changed on a channel the profile sees,
	// or the channels it sees did.
	EventGuideChanged = "tv.guide_changed"
	// EventCollectionsChanged says the profile's collections, favorites or
	// hidden collections changed.
	EventCollectionsChanged = "tv.collections_changed"
	// EventSessionEnded tells one profile that the server ended one of its
	// live sessions. It is the one event on the tv channel that is a frame
	// and not a cue: it is published already addressed to the profile, and
	// carries SessionEnded.
	EventSessionEnded = "tv.session_ended"
)

// The events an administrator's connection receives on the tv_admin
// channel.
const (
	// EventSourceUpdated says a source or a guide source changed: it was
	// created, edited or deleted, or a refresh of it finished. It carries
	// SourceUpdated.
	EventSourceUpdated = "tv.source_updated"
	// EventCapacityChanged says the streams in use changed: an ingest
	// started or ended, or a viewer joined or left one. Its body is null;
	// the admin stream list has the state.
	EventCapacityChanged = "tv.capacity_changed"
	// EventAdminLineupChanged says a channel or a collection changed while
	// TV channels are turned off. No viewer is told then, since none can
	// read anything; this tells the other servers, whose admin channel
	// lists would otherwise show the lineup as it was until their index's
	// time ran out. Its body is null.
	EventAdminLineupChanged = "tv.admin_lineup_changed"
)

// SessionEnded is the body of tv.session_ended. Reason is the session's end
// reason as the session routes report it (livetv.EndReason).
type SessionEnded struct {
	SessionID string `json:"session_id"`
	Reason    string `json:"reason"`
}

// The kinds SourceUpdated names.
const (
	UpdatedSource      = "source"
	UpdatedGuideSource = "guide_source"
)

// SourceUpdated is the body of tv.source_updated: which source, and nothing
// of its address, its credentials or an error's text. Deleted is true for a
// source that no longer exists.
type SourceUpdated struct {
	Kind    string `json:"kind"`
	ID      string `json:"id"`
	Deleted bool   `json:"deleted,omitempty"`
}

const (
	// MaxCueIDs is how many ids one cue names. A change to more is published
	// as several cues, each naming its share: no cue is ever published
	// without the ids of what changed, because a connection that cannot tell
	// what a cue was about cannot tell whether its profile may hear of it. A
	// change to more of one live source's channels than this names the
	// source instead (SourceChannelsChanged, SourceSchedulesChanged): one
	// cue, which a connection decides against the sources its profile sees.
	MaxCueIDs = 256
	// maxFoldedIDs is how many ids a connection folds before it must act.
	maxFoldedIDs = 4 * MaxCueIDs
)

// Cue is what a server publishes when something about TV channels changed.
// It is the body of an envelope on the tv channel and never reaches a
// client: it names what changed on the server, which most profiles may not
// know. Each connection folds the cues it gets (CueFold) and decides from
// them, against its own profile's projection, whether anything that profile
// sees changed, and sends the profile an event that names nothing.
type Cue struct {
	Personal bool `json:"personal,omitempty"`
	// ChannelIDs are the channels whose schedule changed.
	ChannelIDs []string `json:"channel_ids,omitempty"`
	// Channels are the channels an administrator created, edited or deleted.
	Channels []string `json:"channels,omitempty"`
	// Collections are the collections an administrator created, edited,
	// refilled or deleted.
	Collections []string `json:"collections,omitempty"`
	// Everyone says the change is one every profile may know: TV channels
	// were turned on or off for the server.
	Everyone bool `json:"everyone,omitempty"`
	// Sources are live sources whose channels changed by the hundred at
	// once: a source turned on or off, many of its channels switched, a
	// refresh that changed many. A connection reads its lineup and tells its
	// profile if the profile's revision moved and it saw or sees a channel
	// of one of them.
	Sources []string `json:"sources,omitempty"`
	// ScheduleSources are live sources many of whose channels' schedules
	// changed at once: a profile that sees a channel of one of them is told
	// its guide changed.
	ScheduleSources []string `json:"schedule_sources,omitempty"`
	// Access says who may reach channels changed for profiles the cue does
	// not name: the access mode, or an access group's allowances. A
	// connection reads its lineup and tells its profile only if the
	// profile's revision moved, so a profile that gained or lost nothing is
	// told nothing.
	Access bool `json:"access,omitempty"`
}

// LineupMark is what a connection keeps of its profile's lineup between
// cues: the lineup revision the client was last told, the channels the
// profile sees and the collections whose edits it is told of.
type LineupMark struct {
	ScheduleRevision string
	Revision         string
	Allowed          bool // ProfileCapability.Allowed
	// HasChannel checks a visible id without exposing the shared index.
	HasChannel func(string) bool
	// Collections are the ids of the collections whose edits the profile is
	// told of: those it is offered or allowed and sees a channel of.
	Collections map[string]struct{}
	// Sources are the sources of the channels the profile sees.
	Sources map[string]struct{}
}

// Sees reports whether the profile sees the channel, listed or not.
func (m LineupMark) Sees(channelID string) bool {
	return m.HasChannel != nil && m.HasChannel(channelID)
}

func (m LineupMark) seesAny(ids map[string]struct{}) bool {
	for id := range ids {
		if m.Sees(id) {
			return true
		}
	}
	return false
}

// LineupMark reads the scope's profile's mark.
func (p *Projector) LineupMark(ctx context.Context, scope access.Scope) (LineupMark, error) {
	var mark LineupMark
	err := p.withVerifiedLineup(ctx, scope, func(_ *Repository, l lineup) error {
		// Capture only the index and bitset. A socket can outlive the
		// cache entry and must not retain the channels or search indexes.
		index, seen := l.base.index, l.seenBits
		personal := l.viewer.personal
		mark = LineupMark{Revision: l.revision, ScheduleRevision: l.viewer.scheduleRevision, Allowed: l.allowed(), Collections: l.told, Sources: l.sources,
			HasChannel: func(id string) bool {
				if slices.ContainsFunc(personal, func(c personalListing) bool { return c.ID == id }) {
					return true
				}
				place, ok := index[id]
				return ok && (seen == nil || hasBit(seen, place))
			},
		}
		return nil
	})
	if err != nil {
		return LineupMark{}, err
	}
	return mark, nil
}

// CueFold is the cues one connection has been handed and not yet acted on,
// folded into one: the union of what they named. A connection folds for a
// short while and then reads its profile's lineup once, however many cues
// came (Decide).
type CueFold struct {
	schedule, channels, collections map[string]struct{}
	// sources and scheduleSources are what source cues named.
	sources, scheduleSources map[string]struct{}
	// own is a cue addressed to the connection's own profile; ownGuide is
	// one that changes the channels the profile sees.
	own, ownGuide bool
	everyone      bool
	// access is an Access cue.
	access bool
}

// Add folds one cue in. event is the envelope's event name and addressed
// says the envelope named the connection's own profile.
func (f *CueFold) Add(event string, cue Cue, addressed bool) {
	add := func(set *map[string]struct{}, ids []string) {
		if len(ids) > 0 && *set == nil {
			*set = make(map[string]struct{}, len(ids))
		}
		for _, id := range ids {
			(*set)[id] = struct{}{}
		}
	}
	add(&f.schedule, cue.ChannelIDs)
	add(&f.channels, cue.Channels)
	add(&f.collections, cue.Collections)
	add(&f.sources, cue.Sources)
	add(&f.scheduleSources, cue.ScheduleSources)
	f.everyone = f.everyone || cue.Everyone
	f.access = f.access || cue.Access
	if addressed {
		f.own, f.ownGuide = true, f.ownGuide || event != EventCollectionsChanged
	}
}

// Empty reports a fold no cue was added to.
func (f *CueFold) Empty() bool {
	return !f.own && !f.everyone && !f.access && len(f.schedule)+len(f.channels)+len(f.collections)+len(f.sources)+len(f.scheduleSources) == 0
}

// Full reports a fold that names so much that the connection should act on
// it now instead of folding further.
func (f *CueFold) Full() bool {
	return len(f.schedule)+len(f.channels)+len(f.collections) >= maxFoldedIDs
}

// TakeEveryone reports whether the fold holds the cue every profile may
// know, and takes it out.
func (f *CueFold) TakeEveryone() bool {
	everyone := f.everyone
	f.everyone = false
	return everyone
}

// NeedsRead reports whether the profile's lineup must be read to decide the
// fold. It is false only when all the fold names is rescheduled channels,
// none of which the profile saw: a schedule changes nothing about who sees a
// channel.
func (f *CueFold) NeedsRead(before LineupMark) bool {
	return f.own || f.everyone || f.access || len(f.channels)+len(f.collections)+len(f.sources) > 0 ||
		before.seesAny(f.schedule) || intersects(f.scheduleSources, before.Sources)
}

// Decide says which event, if any, the folded cues amount to for a profile
// whose mark was before and is now now.
//
// The profile is told only of what the cues named and it sees: a rescheduled
// channel it sees; or, when its lineup revision moved, a channel or
// collection that was in its lineup before or is now, or a cue addressed to
// it. A revision that moved for a reason no folded cue names is not this
// fold's to announce: the connection missed that change's own cue, and
// announcing it now would time the news of it by an edit the profile may not
// know of. unexplained reports that case; the connection's own timer covers
// it.
func (f *CueFold) Decide(before, now LineupMark) (event string, send, unexplained bool) {
	moved := before.Revision != now.Revision
	scheduleMoved := before.ScheduleRevision != now.ScheduleRevision
	guide := f.everyone || now.seesAny(f.schedule) || intersects(f.scheduleSources, now.Sources)
	collections := false
	if moved {
		guide = guide || f.ownGuide || f.access ||
			before.seesAny(f.channels) || now.seesAny(f.channels) ||
			intersects(f.sources, before.Sources) || intersects(f.sources, now.Sources)
		collections = f.own ||
			intersects(f.collections, before.Collections) || intersects(f.collections, now.Collections)
	}
	switch {
	// Clients read the capability again on tv.guide_changed alone.
	case guide, collections && before.Allowed != now.Allowed, scheduleMoved && (f.own || collections):
		// Told of the guide, the client reloads its lists too when the
		// revision differs, so this covers a collection change folded in.
		return EventGuideChanged, true, false
	case collections:
		return EventCollectionsChanged, true, false
	}
	// An unrelated cue must not acknowledge a missed personal schedule
	// change. Leave it for the connection's own timer.
	return "", false, moved || scheduleMoved
}

func intersects(named, seen map[string]struct{}) bool {
	if len(named) > len(seen) {
		named, seen = seen, named
	}
	for id := range named {
		if _, ok := seen[id]; ok {
			return true
		}
	}
	return false
}

// EventHub is where cues are published: the realtime hub, which hands them
// to this server's connections and, through the event bus, to every other
// server's.
type EventHub interface {
	PublishJSON(ctx context.Context, channel evt.EventChannel, event string, data any, opts evt.PublishOptions) error
}

// Events publishes TV cues. A nil *Events publishes nothing. While TV
// channels are turned off it publishes only that they were turned on or
// off: no viewer can read anything else then.
type Events struct {
	personalPublished func(int, string)
	hub               EventHub
	enabled           func(ctx context.Context) (bool, error)
	// published, when set, is called before each cue is published, whether
	// TV channels are on or not, with whether it may change a lineup: the
	// projector drops what the cue makes stale, so this server's next read
	// sees the change (OnPublish).
	published func(drop CueDrop)
	// sourceUpdated, when set, is called before administrators are told a
	// source changed (OnSourceUpdated).
	sourceUpdated func()
}

// OnSourceUpdated sets what is called, on the goroutine that publishes it,
// before administrators are told that a source changed: after its refresh,
// its switch, its edit or its deletion. A refresh can add channels that are
// off, or change ones that are, which is no change to any viewer's lineup
// and so no cue on the tv channel; it is a change to the admin channel
// list, whose index is dropped here (AdminChannels.Drop).
func (e *Events) OnSourceUpdated(updated func()) {
	if e != nil {
		e.sourceUpdated = updated
	}
}

// OnPublish sets what is called before each cue on the tv channel is
// published, with what it makes stale in a lineup cache (CueDropOf), on the
// goroutine that publishes it: Projector.Drop. WatchLineupCues passes over the
// hub's echo of this server's cues, schedule cues aside, so every Events of a
// server that publishes others must have it set.
func (e *Events) OnPublish(published func(drop CueDrop)) {
	if e != nil {
		e.published = published
	}
}

// NewEvents publishes to hub. settings says whether TV channels are on.
func NewEvents(hub EventHub, settings *SettingsReader) *Events {
	if hub == nil || settings == nil {
		return nil
	}
	return &Events{hub: hub, enabled: settings.Enabled}
}

// ScheduleChanged says the schedules of channelIDs changed.
func (e *Events) ScheduleChanged(ctx context.Context, channelIDs []string) {
	for ids := range slices.Chunk(channelIDs, MaxCueIDs) {
		e.publish(ctx, EventGuideChanged, Cue{ChannelIDs: ids}, evt.PublishOptions{}, false)
	}
}

// ChannelsChanged says an administrator created, edited or deleted the
// channels channelIDs.
func (e *Events) ChannelsChanged(ctx context.Context, channelIDs ...string) {
	for ids := range slices.Chunk(channelIDs, MaxCueIDs) {
		e.publish(ctx, EventGuideChanged, Cue{Channels: ids}, evt.PublishOptions{}, false)
	}
}

// SourceChannelsChanged says many channels of the sources changed at once,
// in one cue: see Cue.Sources. Callers use it for a change to more than
// MaxCueIDs channels of one source, and for a source turned on or off.
func (e *Events) SourceChannelsChanged(ctx context.Context, sourceIDs ...string) {
	if len(sourceIDs) > 0 {
		e.publish(ctx, EventGuideChanged, Cue{Sources: sourceIDs}, evt.PublishOptions{}, false)
	}
}

// SourceSchedulesChanged says the schedules of many channels of the
// sources changed at once, in one cue: see Cue.ScheduleSources.
func (e *Events) SourceSchedulesChanged(ctx context.Context, sourceIDs ...string) {
	if len(sourceIDs) > 0 {
		e.publish(ctx, EventGuideChanged, Cue{ScheduleSources: sourceIDs}, evt.PublishOptions{}, false)
	}
}

// CollectionsChanged says an administrator created, edited, refilled or
// deleted the collections collectionIDs.
func (e *Events) CollectionsChanged(ctx context.Context, collectionIDs ...string) {
	for ids := range slices.Chunk(collectionIDs, MaxCueIDs) {
		e.publish(ctx, EventCollectionsChanged, Cue{Collections: ids}, evt.PublishOptions{}, false)
	}
}

// ProfileChanged says one profile's own TV state changed: a favorite, a
// hidden collection, or the collections granted to it. Only that profile's
// connections are told.
func (e *Events) ProfileChanged(ctx context.Context, userID int, profileID string) {
	e.publishProfile(ctx, EventCollectionsChanged, userID, profileID)
}

// ProfileAccessChanged says what one profile may see of the lineup changed
// for a reason that is the profile's own and not the lineup's: it became, or
// stopped being, a child profile. Only that profile's connections are told.
func (e *Events) ProfileAccessChanged(ctx context.Context, userID int, profileID string) {
	e.publishProfile(ctx, EventGuideChanged, userID, profileID)
}

func (e *Events) publishProfile(ctx context.Context, event string, userID int, profileID string) {
	if userID <= 0 || profileID == "" {
		return
	}
	e.publish(ctx, event, Cue{}, evt.PublishOptions{UserID: userID, ProfileID: profileID}, false)
}

// AccessChanged says who may reach channels changed for profiles not named:
// the access mode, or an access group's allowances or members. Every
// connection reads its own lineup, and only a profile whose revision moved
// is told.
func (e *Events) AccessChanged(ctx context.Context) {
	e.publish(ctx, EventGuideChanged, Cue{Access: true}, evt.PublishOptions{}, false)
}

// ProfilesAccessChanged says what each of profiles may reach changed: its
// account's allowances, group or role. Only their connections are told.
func (e *Events) ProfilesAccessChanged(ctx context.Context, profiles []ProfileRef) {
	for _, p := range profiles {
		e.ProfileAccessChanged(ctx, p.UserID, p.ProfileID)
	}
}

// AvailabilityChanged says TV channels were turned on or off, or live
// channels came back after an outage.
func (e *Events) AvailabilityChanged(ctx context.Context) {
	e.publish(ctx, EventGuideChanged, Cue{Everyone: true}, evt.PublishOptions{}, true)
}

// SessionEnded tells a profile's connections that the server ended one of
// its live sessions. The session part calls it for every end that is
// not the player's own stop. An end with no profile to tell is not
// published: this event is never sent unaddressed.
func (e *Events) SessionEnded(ctx context.Context, userID int, profileID, sessionID, reason string) {
	if e == nil || userID <= 0 || profileID == "" || sessionID == "" {
		return
	}
	e.send(ctx, evt.ChannelTV, EventSessionEnded, SessionEnded{SessionID: sessionID, Reason: reason},
		evt.PublishOptions{UserID: userID, ProfileID: profileID}, true)
}

// SourceUpdated tells administrators that a source or a guide source
// changed. kind is UpdatedSource or UpdatedGuideSource. The source and guide
// parts call it after the write or the refresh.
func (e *Events) SourceUpdated(ctx context.Context, kind, id string, deleted bool) {
	if e == nil || id == "" {
		return
	}
	e.send(ctx, evt.ChannelTVAdmin, EventSourceUpdated, SourceUpdated{Kind: kind, ID: id, Deleted: deleted},
		evt.PublishOptions{AdminOnly: true}, true)
}

// CapacityChanged tells administrators that the streams in use changed.
// The hub part calls it; it may be called often, and the hub folds
// calls so that it publishes at most one a second.
func (e *Events) CapacityChanged(ctx context.Context) {
	if e == nil {
		return
	}
	e.send(ctx, evt.ChannelTVAdmin, EventCapacityChanged, nil, evt.PublishOptions{AdminOnly: true}, true)
}

func (e *Events) publish(ctx context.Context, event string, cue Cue, opts evt.PublishOptions, whileOff bool) {
	e.send(ctx, evt.ChannelTV, event, cue, opts, whileOff)
}

// dropOf is CueDropOf for a cue before it is encoded.
func dropOf(data any) CueDrop {
	cue, ok := data.(Cue)
	if !ok {
		return DropAll
	}
	return cue.drop()
}

// send publishes one event. whileOff publishes it with TV channels turned
// off too: an end or a change that turning them off caused must still be
// told.
func (e *Events) send(ctx context.Context, channel evt.EventChannel, event string, data any, opts evt.PublishOptions, whileOff bool) {
	if e == nil {
		return
	}
	if cue, ok := data.(Cue); ok && (cue.Personal || event == EventCollectionsChanged && opts.ProfileID != "") && e.personalPublished != nil {
		e.personalPublished(opts.UserID, opts.ProfileID)
		if !cue.Personal {
			liveAnswers.invalidate() // A grant may have gone.
		}
	} else if channel == evt.ChannelTV && e.published != nil && event != EventSessionEnded {
		e.published(dropOf(data))
	}
	// A guide source's change is no change to any channel list.
	if updated, ok := data.(SourceUpdated); ok && channel == evt.ChannelTVAdmin && updated.Kind == UpdatedSource && e.sourceUpdated != nil {
		e.sourceUpdated()
	}
	// The change is stored; telling of it must not end with the request.
	ctx = context.WithoutCancel(ctx)
	if !whileOff {
		if on, err := e.enabled(ctx); err != nil || !on {
			if err != nil {
				slog.WarnContext(ctx, "TV event not published: settings unreadable", "component", "tv", "event", event, "error", err)
			}
			// No viewer is told while TV channels are off. An administrator
			// edits the lineup then, on any server: the others are told
			// that it changed, and nothing of what.
			if channel == evt.ChannelTV && event != EventSessionEnded && dropOf(data) == DropAll {
				if err := e.hub.PublishJSON(ctx, evt.ChannelTVAdmin, EventAdminLineupChanged, nil, evt.PublishOptions{AdminOnly: true, V2Only: true}); err != nil {
					slog.WarnContext(ctx, "TV event not published", "component", "tv", "event", EventAdminLineupChanged, "error", err)
				}
			}
			return
		}
	}
	// Plugins never see a cue: it names channels and collections. Nor the
	// rest: sessions and sources are not theirs.
	opts.V2Only = true
	if err := e.hub.PublishJSON(ctx, channel, event, data, opts); err != nil {
		slog.WarnContext(ctx, "TV event not published", "component", "tv", "event", event, "error", err)
	}
}

// OnPersonalChange keeps private edits out of the shared lineup invalidator.
func (e *Events) OnPersonalChange(p *Projector) { e.personalPublished = p.dropPersonal }

// PersonalChanged addresses only the owning profile. Program changes may
// need a fresh guide even when the lineup itself did not change.
func (e *Events) PersonalChanged(ctx context.Context, userID int, profileID string, ids ...string) {
	if userID <= 0 || profileID == "" {
		return
	}
	e.publish(ctx, EventGuideChanged, Cue{Personal: true, ChannelIDs: ids}, evt.PublishOptions{UserID: userID, ProfileID: profileID, V2Only: true}, false)
}
