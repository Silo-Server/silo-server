package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/tv"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// tvDefaultTimezone is the zone a profile reads the guide in until it
// chooses one: the tv.timezone setting's default.
const tvDefaultTimezone = "UTC"

// TVTimezoneSource reads a profile's tv.timezone setting.
type TVTimezoneSource interface {
	TVTimezone(ctx context.Context, userID int, profileID string) (string, error)
}

// TVViewerHandler serves the TV viewer reads and the profile's own writes.
// Everything it answers is one profile's projection of the server's
// channels: it reads and writes nothing but through the projector, which
// decides access.
type TVViewerHandler struct {
	projector *tv.Projector
	timezones TVTimezoneSource
	events    *tv.Events
	// details and episodes describe the catalog items slots play
	// (tv_viewer_summary.go); logoURLs signs channel logos (tv_logo.go).
	details  *catalog.DetailService
	episodes *catalog.EpisodeRepository
	logoURLs artworkurl.Resolver
	// liveLogos gives live channels their source's logo (tv_logo.go), and
	// programImages programs their guide's image.
	liveLogos     func() TVLiveLogos
	programImages func() TVProgramImages
	// groupsShown reports whether viewers are offered the sources' groups;
	// nil offers them.
	groupsShown func(ctx context.Context) (bool, error)
}

// SetGroupsShown installs the setting that offers viewers the sources' groups.
func (h *TVViewerHandler) SetGroupsShown(shown func(ctx context.Context) (bool, error)) {
	h.groupsShown = shown
}

// SetEvents installs where the handler tells a profile's other devices of
// the profile's own writes. Without it nothing is published.
func (h *TVViewerHandler) SetEvents(events *tv.Events) { h.events = events }

// NewTVViewerHandler serves viewer reads from projector. timezones may be
// nil, in which case every profile reads the guide in UTC.
func NewTVViewerHandler(projector *tv.Projector, timezones TVTimezoneSource) *TVViewerHandler {
	return &TVViewerHandler{projector: projector, timezones: timezones}
}

// TVCollections lists the collections the scope's profile is shown and, when
// query asks, those it hid itself, and how many of the channels it lists no
// collection it is shown holds: one read of its lineup.
func (h *TVViewerHandler) TVCollections(ctx context.Context, scope access.Scope, query tv.CollectionQuery) ([]tv.VisibleCollection, string, int, error) {
	collections, revision, uncollected, err := h.projector.VisibleCollectionList(ctx, scope, query)
	return collections, revision, uncollected, tvReadError(ctx, "collections", err)
}

// TVChannelPage answers one page of the channels the scope's profile lists,
// their logos unsigned: the list route signs the page it answers
// (SignTVChannelLogos).
func (h *TVViewerHandler) TVChannelPage(ctx context.Context, scope access.Scope, query tv.ChannelQuery, at tv.ListPosition, limit int) (
	[]tv.VisibleChannel, int, int, tv.PageRevision, error,
) {
	channels, offset, total, revision, err := h.projector.VisibleChannelPage(ctx, scope, query, at, limit)
	return channels, offset, total, revision, tvReadError(ctx, "channels", err)
}

// TVGroups lists the groups of the channels the scope's profile lists, or
// none while the administrator does not show them.
func (h *TVViewerHandler) TVGroups(ctx context.Context, scope access.Scope) ([]tv.VisibleGroup, string, error) {
	groups, revision, err := h.projector.VisibleGroups(ctx, scope)
	if err == nil && h.groupsShown != nil {
		var shown bool
		if shown, err = h.groupsShown(ctx); !shown {
			groups = nil
		}
	}
	return groups, revision, tvReadError(ctx, "groups", err)
}

// SignTVChannelLogos signs the logos of a page of the channel list.
func (h *TVViewerHandler) SignTVChannelLogos(ctx context.Context, channels []tv.VisibleChannel) {
	h.signLogos(ctx, pointersTo(channels)...)
}

// TVChannel reads one channel the scope's profile may see.
func (h *TVViewerHandler) TVChannel(ctx context.Context, scope access.Scope, channelID string) (tv.VisibleChannel, error) {
	channel, err := h.projector.VisibleChannel(ctx, scope, channelID)
	h.signLogos(ctx, &channel)
	return channel, tvReadError(ctx, "channel", err)
}

// TVGuidePage reads one page of the scope's profile's guide.
func (h *TVViewerHandler) TVGuidePage(ctx context.Context, scope access.Scope, query tv.GuideQuery) (tv.GuidePage, error) {
	page, err := h.projector.GuidePage(ctx, scope, query)
	channels := make([]*tv.VisibleChannel, len(page.Rows))
	for i := range page.Rows {
		channels[i] = &page.Rows[i].Channel
	}
	h.signLogos(ctx, channels...)
	var programs []**tv.Program
	for i := range page.Rows {
		for j := range page.Rows[i].Cells {
			programs = append(programs, &page.Rows[i].Cells[j].Program)
		}
	}
	h.signProgramImages(ctx, programs...)
	return page, tvReadError(ctx, "guide", err)
}

// TVOnNow reads one page of what the scope's profile's channels have on air
// at query.At and what follows.
func (h *TVViewerHandler) TVOnNow(ctx context.Context, scope access.Scope, query tv.OnNowQuery) (tv.OnNowPage, error) {
	page, err := h.projector.OnNow(ctx, scope, query)
	channels := make([]*tv.VisibleChannel, len(page.Rows))
	for i := range page.Rows {
		channels[i] = &page.Rows[i].Now.Channel
	}
	h.signLogos(ctx, channels...)
	var programs []**tv.Program
	for i := range page.Rows {
		row := &page.Rows[i]
		programs = append(programs, &row.Now.Program)
		if row.Next != nil {
			programs = append(programs, &row.Next.Program)
		}
		for j := range row.Upcoming {
			programs = append(programs, &row.Upcoming[j].Program)
		}
	}
	h.signProgramImages(ctx, programs...)
	return page, tvReadError(ctx, "on_now", err)
}

// TVProgram reads one program the scope's profile may play.
func (h *TVViewerHandler) TVProgram(ctx context.Context, scope access.Scope, programID string) (tv.VisibleProgram, error) {
	program, err := h.projector.VisibleProgram(ctx, scope, programID)
	if err == nil {
		// signProgramImages signs a copy and points slot at it: the copy is
		// what the read answers.
		slot := &program.Program
		h.signProgramImages(ctx, &slot)
		program.Program = *slot
	}
	return program, tvReadError(ctx, "program", err)
}

// TVTune answers a tune of channelID at at for the scope's profile. It reads
// and starts nothing: the projection decides, as it does for the guide.
func (h *TVViewerHandler) TVTune(ctx context.Context, scope access.Scope, channelID string, at time.Time) (tv.Tune, error) {
	tune, err := h.projector.CanTune(ctx, scope, channelID, at)
	kind, outcome := "unknown", tv.TuneOutcomeError
	switch {
	case errors.Is(err, tv.ErrNotFound):
		outcome = tv.TuneOutcomeNotFound
	case err == nil:
		kind, outcome = string(tune.Mode()), tv.TuneOutcomeUnavailable
		// A live channel names no file: its session is what plays it.
		_, plays := tune.PlayableFile()
		if plays || (tune.Mode() == tv.ModeLive && !tune.Refused) {
			outcome = tv.TuneOutcomeOnAir
		}
	}
	tv.RecordTune(kind, outcome)
	// The channel id is the caller's own input, and a channel outside its
	// projection is logged as it is answered: not found, with nothing else.
	slog.DebugContext(ctx, "TV channel tuned", "component", "tv", "kind", kind, "outcome", outcome)
	return tune, tvReadError(ctx, "tune", err)
}

// TVSetFavorite marks channelID as a favorite of the scope's profile, or
// takes the mark away. The projector decides what the profile may mark.
func (h *TVViewerHandler) TVSetFavorite(ctx context.Context, scope access.Scope, channelID string, favorite bool) error {
	return h.tvWrote(ctx, scope, "favorite", h.projector.SetFavorite(ctx, scope, channelID, favorite))
}

// TVSetCollectionHidden hides collectionID from the scope's profile's own
// lists, or shows it again.
func (h *TVViewerHandler) TVSetCollectionHidden(ctx context.Context, scope access.Scope, collectionID string, hidden bool) error {
	return h.tvWrote(ctx, scope, "hidden_collection", h.projector.SetCollectionHidden(ctx, scope, collectionID, hidden))
}

// TVSetChannelHidden changes the profile's individual mark, independently
// of whether it currently shows server channels.
func (h *TVViewerHandler) TVSetChannelHidden(ctx context.Context, scope access.Scope, channelID string, hidden bool, expected *bool, mark string) (string, error) {
	saved, err := h.projector.SetChannelHidden(ctx, scope, channelID, hidden, expected, mark)
	return saved, h.tvWrote(ctx, scope, "hidden_channel", err)
}

// TVSetServerChannelsShown changes the profile's server channel switch.
func (h *TVViewerHandler) TVSetServerChannelsShown(ctx context.Context, scope access.Scope, show bool, expected *bool) error {
	return h.tvWrote(ctx, scope, "server_channels", h.projector.SetServerChannelsShown(ctx, scope, show, expected))
}

// tvWrote tells the writing profile's connections of an accepted write, and
// no one else's: the mark is that profile's alone. A write that changed
// nothing still cues them, and they send nothing, because the profile's
// lineup revision did not move.
func (h *TVViewerHandler) tvWrote(ctx context.Context, scope access.Scope, write string, err error) error {
	if err == nil {
		h.events.ProfileChanged(ctx, scope.UserID, scope.ProfileID)
	}
	return tvWriteError(ctx, write, err)
}

// tvWriteError logs unexpected failures. A stale preference or a target
// outside the profile's projection is an ordinary refusal.
func tvWriteError(ctx context.Context, write string, err error) error {
	if err != nil && !errors.Is(err, tv.ErrNotFound) && !errors.Is(err, tv.ErrStaleRevision) {
		slog.ErrorContext(ctx, "TV viewer write failed", "component", "tv", "write", write, "error", err)
	}
	return err
}

// TVTimezone is the IANA time zone the scope's profile reads the guide in.
// It only says how a client renders instants, so a setting that cannot be
// read, or names a zone the server no longer has, answers the default
// instead of failing the guide.
func (h *TVViewerHandler) TVTimezone(ctx context.Context, scope access.Scope) string {
	if h.timezones == nil || scope.ProfileID == "" {
		return tvDefaultTimezone
	}
	zone, err := h.timezones.TVTimezone(ctx, scope.UserID, scope.ProfileID)
	if err != nil {
		slog.WarnContext(ctx, "TV time zone setting unreadable", "component", "tv", "error", err)
		return tvDefaultTimezone
	}
	if !settingscontract.ValidTimeZone(zone) {
		return tvDefaultTimezone
	}
	return zone
}

// tvReadError logs a viewer read that failed for a reason other than its
// target being outside the profile's projection, which is an answer. A read
// the client gave up on (canceled, its request canceled too) is logged at
// debug; any other failure, also one as the client left, is an error.
func tvReadError(ctx context.Context, read string, err error) error {
	switch {
	case err == nil || errors.Is(err, tv.ErrNotFound):
	case errors.Is(err, context.Canceled) && errors.Is(ctx.Err(), context.Canceled):
		slog.DebugContext(ctx, "TV viewer read canceled by the client", "component", "tv", "read", read, "error", err)
	default:
		slog.ErrorContext(ctx, "TV viewer read failed", "component", "tv", "read", read, "error", err)
	}
	return err
}

// TVTimezone resolves the profile's tv.timezone setting: its stored value,
// the contract default when it has none.
func (h *SettingValuesHandler) TVTimezone(ctx context.Context, userID int, profileID string) (string, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return "", err
	}
	resolved, err := h.resolver.Resolve(ctx, store, settingsresolve.Context{ProfileID: profileID},
		[]string{settingskeys.TvTimezone}, nil)
	if err != nil {
		return "", err
	}
	for _, value := range resolved {
		if value.Key != settingskeys.TvTimezone {
			continue
		}
		var zone string
		if err := json.Unmarshal(value.Value, &zone); err != nil {
			return "", err
		}
		return zone, nil
	}
	return tvDefaultTimezone, nil
}

// TVLiveBufferDefault is the administrator's default of
// tv.live_buffer_seconds, or the contract's where none is set.
func (h *SettingValuesHandler) TVLiveBufferDefault(ctx context.Context) int {
	resolved, err := h.resolver.Resolve(ctx, noStoredSettings{}, settingsresolve.Context{}, []string{settingskeys.TvLiveBufferSeconds}, nil)
	var seconds int
	if err != nil || len(resolved) == 0 || json.Unmarshal(resolved[0].Value, &seconds) != nil {
		return 0
	}
	return seconds
}

// noStoredSettings resolves to the defaults alone.
type noStoredSettings struct{}

func (noStoredSettings) ListSettingValuesForResolution(context.Context, userstore.SettingResolutionQuery) ([]userstore.SettingValue, error) {
	return nil, nil
}

// TVLiveBuffer resolves the profile's tv.live_buffer_seconds on a device.
func (h *SettingValuesHandler) TVLiveBuffer(ctx context.Context, userID int, profileID, deviceID string) (time.Duration, error) {
	store, err := h.storeProvider.ForUser(ctx, userID)
	if err != nil {
		return 0, err
	}
	resolved, err := h.resolver.Resolve(ctx, store, settingsresolve.Context{ProfileID: profileID, DeviceID: deviceID},
		[]string{settingskeys.TvLiveBufferSeconds}, nil)
	if err != nil || len(resolved) == 0 {
		return 0, err
	}
	var seconds int
	if err := json.Unmarshal(resolved[0].Value, &seconds); err != nil {
		return 0, err
	}
	return time.Duration(seconds) * time.Second, nil
}

// TVProgramImages signs the URLs of the images guides name for programs
// (*channellogo.Service of ProgramImageKind).
type TVProgramImages interface {
	URLs(ctx context.Context, programIDs []string) map[string]string
}

// SetProgramImages installs the program image service. Without it no
// program has an image URL.
func (h *TVViewerHandler) SetProgramImages(images func() TVProgramImages) { h.programImages = images }

// signProgramImages sets ImageURL on each program that names an image, in
// one read. A program is given a copy of its own before it is changed: a
// cell's program may be shared with what the projection keeps.
func (h *TVViewerHandler) signProgramImages(ctx context.Context, programs ...**tv.Program) {
	if h.programImages == nil {
		return
	}
	images := h.programImages()
	if images == nil {
		return
	}
	var ids []string
	for _, p := range programs {
		if *p != nil && (*p).HasImage {
			ids = append(ids, (*p).ID)
		}
	}
	if len(ids) == 0 {
		return
	}
	urls := images.URLs(ctx, ids)
	for _, p := range programs {
		if *p == nil {
			continue
		}
		if url, ok := urls[(*p).ID]; ok {
			signed := **p
			signed.ImageURL = url
			*p = &signed
		}
	}
}
