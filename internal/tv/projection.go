package tv

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"hash"
	"io"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// tuneLookahead is how far ahead of a tune CanTune reads the timeline. It
// bounds Tune.Until.
const tuneLookahead = time.Hour

// Projector answers what one profile sees of the server's channels. Every
// viewer read goes through it: there is no read of "the server's lineup" for
// a viewer, only of a profile's projection of it. Each call reads one
// database snapshot, so the channels, the grants and the slots it decides on
// are those of one moment.
type Projector struct {
	repo *Repository
	// clock is the instant a read takes as now, for what is on air
	// (withNow); time.Now unless a test sets it.
	clock func() time.Time
	// lastNow is the last snapshot of what is on air read for a shared
	// base, from which a new base reads its first (onAirAt). guideCues
	// counts the TV cues: a snapshot keeps the count its last whole read
	// began at, so a cue since is due against every snapshot, each read
	// whole on its own.
	lastNow   atomic.Pointer[nowSnapshot]
	guideCues atomic.Uint64
	// upcoming holds the titles of what is coming up on every channel, for
	// searches (upcomingAt). The cache counts it.
	upcoming upcomingHolder
	// admin reads the admin channel list from its own index of the lineup
	// (AdminChannels), dropped by the cues that drop the bases.
	admin *AdminChannels
	// cache, when set (EnableLineupCache), serves the reads that list and
	// page; nil reads every lineup from the database.
	cache *lineupCache
	// budget tells the cache its budget (SetLineupCacheBudget).
	budget atomic.Pointer[func() int]
}

func NewProjector(repo *Repository) *Projector {
	return &Projector{repo: repo, clock: time.Now, admin: NewAdminChannels(repo)}
}

// AdminChannels reads the admin channel list. Its index of the lineup is
// dropped by every cue that drops the bases (Drop) and kept between reads
// once the lineup cache is on (EnableLineupCache).
func (p *Projector) AdminChannels() *AdminChannels { return p.admin }

// now is the instant a read takes as now.
func (p *Projector) now() time.Time {
	if p.clock != nil {
		return p.clock()
	}
	return time.Now()
}

// VisibleChannel is a channel as one profile sees it.
type VisibleChannel struct {
	Personal, Hidden, ServerHidden bool
	Channel
	// Favorite says the profile marked the channel.
	Favorite bool
	// Listed is false for a channel the profile took out of its own lists by
	// hiding every collection that shows it, and for a live one its limits
	// allow nothing on (hasSomethingOn). Such a channel is left out of
	// VisibleChannels, and the profile can still read and tune it by id.
	Listed bool
	// LogoURL is where the channel's logo can be fetched now, empty when it
	// has none. The projection leaves it empty: it is a short-lived signed
	// URL, which whoever serves the read fills in.
	LogoURL string
	// OnScreenLogoURL is where the image a scheduled channel shows over its
	// picture can be fetched now: one uploaded for that, else the logo;
	// filled in with LogoURL.
	OnScreenLogoURL string
	// LogoTone is the plate a live source's logo is drawn on, as the server
	// judged it when it rendered the logo ("light" or "dark"), empty when it
	// was not judged; filled in with LogoURL.
	LogoTone string
	// Match says what a search found the channel by: nil on a list that
	// searched nothing.
	Match *SearchMatch
}

// SearchMatch is what a search found a channel by: its name, call sign or
// number, unless Program or Upcoming says otherwise.
type SearchMatch struct {
	// Program is true for a channel found by the title of the program it
	// has on air, and Upcoming for one found by neither, but by the title of
	// a program that starts within UpcomingWindow.
	Program, Upcoming bool
	// The program found, with Program or Upcoming: one the profile may see.
	ProgramID, ProgramTitle string
	StartAt, EndAt          time.Time
}

// VisibleCollection is a collection as one profile sees it.
type VisibleCollection struct {
	Collection
	// ChannelIDs are the collection's channels the profile sees, in the
	// collection's order. It is never empty.
	ChannelIDs []string
	// Hidden says the profile hid the collection from its own lists. Only
	// CollectionQuery.IncludeHidden returns such a collection.
	Hidden bool
}

// CollectionQuery narrows VisibleCollections. The zero value keeps the
// collections the profile is shown.
type CollectionQuery struct {
	IncludePersonal bool
	// IncludeHidden also returns the collections the profile hid itself and
	// would be shown again if it took the mark back, each marked Hidden, so a
	// client can offer to show them again. A hidden collection that is no
	// longer offered to the profile (no longer visible by default, its grant
	// taken back, or holding no channel the profile sees) is never returned:
	// the mark is the profile's, the collection is not.
	IncludeHidden bool
}

// ChannelQuery narrows VisibleChannels. The zero value keeps every listed
// channel.
type ChannelQuery struct {
	IncludePersonal, PersonalOnly, Manage, HiddenOnly bool
	// CollectionID keeps one collection's channels, in that collection's
	// order. A collection the profile does not see answers ErrNotFound.
	CollectionID string
	// FavoritesOnly keeps the profile's favorites.
	FavoritesOnly bool
	// Mode keeps the scheduled channels or the live ones; empty keeps both.
	Mode Mode
	// Group keeps the channels of one group, as VisibleGroups names it,
	// read as ViewerGroup reads it. A name that is no group of the
	// profile's keeps none.
	Group string
	// Uncollected keeps the listed channels that no collection the profile
	// is shown holds, in lineup order. It cannot be sent with CollectionID.
	Uncollected bool
	// Search keeps the channels whose name, call sign or number answers
	// it, ranked (see channelSearch.rank): every word of it in the name or
	// call sign, or at the start of the number, compared as searchFold
	// folds them. Text with no words narrows nothing; more than
	// MaxSearchWords words, or more than MaxSearchRunes characters, is
	// ErrInvalidInput.
	Search string
	// Kind keeps the channels whose program on air now is of this kind, as
	// Program.Kind says; "" keeps every one.
	Kind programkind.Kind
}

// GuideCell is one stretch of a channel's timeline: a slot the profile may
// play, or time with nothing it can play.
type GuideCell struct {
	// StartAt and EndAt bound the cell, not the slot: the projection cuts
	// every cell to the window and to the end of the cell before it, so a
	// row's cells never overlap and a caller lays them out as they are.
	StartAt time.Time
	EndAt   time.Time
	// Program is the slot; nil for unavailable time. Its own StartAt and
	// EndAt are the slot's and can lie outside the cell: a slot that began
	// before the window keeps its real start.
	Program *Program
	// MediaItemID is the catalog item a scheduled slot plays, the episode or
	// the movie, as VisibleProgram names it for the same slot. It comes from
	// the file check that admitted the slot, so it is set only with Program.
	MediaItemID string
	// fileDuration comes from the same access check as MediaItemID. A
	// tune uses it if a slot outlasts its file.
	fileDuration time.Duration
	// Block is set, and Program nil, for a run of short programs the guide
	// shows as one entry.
	Block *GuideBlock
	// Unavailable is set exactly when Program and Block are nil.
	Unavailable UnavailableReason
}

// GuideRow is one channel's cells. They tile the window: in time order, the
// first starting at the window's start, each starting where the one before
// ends, the last ending at the window's end.
type GuideRow struct {
	Channel VisibleChannel
	Cells   []GuideCell
}

// Guide is a window of a profile's guide.
type Guide struct {
	LineupRevision string
	Rows           []GuideRow
}

// Tune is what a profile gets on a channel at one moment.
type Tune struct {
	LineupRevision string
	Channel        VisibleChannel
	// Program is the slot on air and Position how far into its file the
	// channel is, always short of the file's end; Program is nil when there
	// is nothing the profile can play.
	Program  *Program
	Position time.Duration
	// MediaItemID is the catalog item the slot on air plays, the episode or
	// the movie, as VisibleProgram names it for the same slot. It comes from
	// the file check that admitted the slot, so it is set only with Program,
	// and only for a scheduled channel's slot.
	MediaItemID string
	// Unavailable is set exactly when Program is nil.
	Unavailable UnavailableReason
	// Refused is a live channel of which the profile may not watch what is
	// on now: no session starts on it. False for time a channel merely shows
	// nothing for, in which a session plays.
	Refused bool
	// Until is when unavailable time ends, at most tuneLookahead away. It is
	// the end of the guide's cell at the tuned moment, so for a slot on air
	// that outlasts the lookahead it is not the slot's end: that is
	// Program.EndAt.
	Until time.Time
}

// Mode is how the tuned channel plays.
func (t Tune) Mode() Mode {
	if t.Channel.SourceID == ScheduledSourceID {
		return ModeScheduled
	}
	return ModeLive
}

// PlayableFile is the library file a tune answers with: the file of the slot
// on air, when the profile may play that slot and the slot is a scheduled
// channel's. ok is false for unavailable time and for a slot that plays no
// library file, and then there is no file to name.
func (t Tune) PlayableFile() (fileID int, ok bool) {
	if t.Program == nil || t.Program.Origin != ProgramOriginScheduled || t.Program.FileID == nil {
		return 0, false
	}
	return *t.Program.FileID, true
}

// ProfileCapability is the part of the TV capability that depends on the
// profile.
type ProfileCapability struct {
	CanCreate, ServerHidden bool
	// Allowed says the profile may use TV channels at all. A child profile,
	// and in AccessRestricted a profile that is not an administrator's, may
	// only while it sees at least one channel: one with no grant or no
	// allowance, or whose channels are all disabled, removed or above its
	// rating ceiling, may not. Neither may a profile the account does not
	// have.
	Allowed bool
	// TimeshiftWindowSeconds is how far behind live this profile may seek on
	// a live channel: the server's window, or 0 for a child profile and a
	// profile with any maturity limit.
	TimeshiftWindowSeconds int
}

// ProfileCapability reports what capability means for the scope's profile.
func (p *Projector) ProfileCapability(ctx context.Context, scope access.Scope, capability Capability) (ProfileCapability, error) {
	var out ProfileCapability
	viewed := false
	read := p.repo.ratingsFor(ctx, scope.MaturityLimits)
	err := p.repo.snapshot(ctx, func(tx *Repository) error {
		v, ok, err := tx.loadViewer(ctx, scope)
		if err != nil || !ok {
			return err
		}
		switch {
		case v.isChild:
			l, err := tx.lineupFor(ctx, v, liveChannelsOffered(ctx), read)
			if err != nil || l.seenLen() == 0 {
				return err
			}
		case !v.canCreate && v.limitedByAccess():
			// Asked of the profile's lineup once this snapshot ends: it is
			// a view of the shared base, read as its lists read it.
			viewed = true
		}
		out.Allowed = true
		out.CanCreate, out.ServerHidden = v.canCreate, v.serverHidden
		if v.timeshiftAllowed() {
			out.TimeshiftWindowSeconds = capability.TimeshiftWindowSeconds
		}
		return nil
	})
	if err != nil {
		return ProfileCapability{}, err
	}
	if viewed {
		l, err := p.cachedLineup(ctx, scope)
		if err != nil {
			return ProfileCapability{}, err
		}
		if l.seenLen() == 0 {
			return ProfileCapability{}, nil
		}
	}
	return out, nil
}

// VisibleChannels returns the channels the profile lists, in lineup order or
// the order of query's collection, and the profile's lineup revision. The
// slice may be the cached lineup's own: the caller copies what it changes.
// Only tests call it: the routes page the list (VisibleChannelPage).
func (p *Projector) VisibleChannels(ctx context.Context, scope access.Scope, query ChannelQuery) (channels []VisibleChannel, lineupRevision string, err error) {
	l, err := p.queryLineup(ctx, scope, query)
	if err != nil {
		return nil, "", err
	}
	if l, err = p.withNow(ctx, l, query, p.now()); err != nil {
		return nil, "", err
	}
	channels, err = l.listed(query)
	if err != nil {
		return nil, "", err
	}
	return channels, l.revision, nil
}

// VisibleChannel returns one channel the profile may see, listed or not, or
// ErrNotFound: a channel outside the projection is the same as one that does
// not exist.
func (p *Projector) VisibleChannel(ctx context.Context, scope access.Scope, channelID string) (VisibleChannel, error) {
	if strings.HasPrefix(channelID, PersonalChannelPrefix) {
		var out VisibleChannel
		err := p.withVerifiedLineup(ctx, scope, func(_ *Repository, l lineup) error {
			var err error
			out, err = l.channel(channelID)
			return err
		})
		return out, err
	}
	l, err := p.cachedLineup(ctx, scope)
	if err != nil {
		return VisibleChannel{}, err
	}
	return l.channel(channelID)
}

// VisibleCollections returns the collections the profile sees, in the
// administrator's order, and the profile's lineup revision.
func (p *Projector) VisibleCollections(ctx context.Context, scope access.Scope, query CollectionQuery) (collections []VisibleCollection, lineupRevision string, err error) {
	l, err := p.cachedLineup(ctx, scope)
	if err != nil {
		return nil, "", err
	}
	collections, revision := l.visibleCollections(query)
	return collections, revision, nil
}

// visibleCollections answers the lineup's collections as query asks. A copy:
// the lineup may be cached. The collections' channel ids are shared and must
// not be changed.
func (l lineup) visibleCollections(query CollectionQuery) ([]VisibleCollection, string) {
	if query.IncludeHidden {
		return slices.Clone(l.offered), l.revision
	}
	return slices.Clone(l.collections), l.revision
}

// GuideWindow returns the guide of [from, to) for those of channelIDs the
// profile may see, in the order given. A channel outside the projection has
// no row, and no channel ids give no rows: a caller pages VisibleChannels and
// passes a page. Each row's cells tile the window (see GuideCell). Only tests
// call it: the guide's routes read GuidePage.
//
// Time a slot the profile may not play takes is unavailable time, merged with
// the unavailable time around it. It carries nothing of the slot: no id,
// title, rating, genre or file. The time is still there to read. Two or more
// hidden slots in a row are one stretch, so neither how many they are nor how
// long each is shows; how long the run is in total does, and so does the
// length of a single hidden slot between two shown ones. Hiding the length
// too needs a schedule per profile.
func (p *Projector) GuideWindow(ctx context.Context, scope access.Scope, channelIDs []string, from, to time.Time) (Guide, error) {
	if !from.Before(to) {
		return Guide{}, fmt.Errorf("%w: the guide window ends before it starts", ErrInvalidInput)
	}
	var guide Guide
	read := p.withLineup
	if slices.ContainsFunc(channelIDs, func(id string) bool { return strings.HasPrefix(id, PersonalChannelPrefix) }) {
		read = p.withVerifiedLineup
	}
	err := read(ctx, scope, func(tx *Repository, l lineup) (err error) {
		guide.LineupRevision = l.revision
		guide.Rows, _, err = tx.guideRows(ctx, l, l.pick(channelIDs), guideRead{from: from, to: to, limit: allOfList})
		return err
	})
	if err != nil {
		return Guide{}, err
	}
	return guide, nil
}

// GuideQuery asks for one page of a profile's guide: the channels query
// lists, from the Offset-th on, at most Limit of them, over [From, To).
type GuideQuery struct {
	ChannelQuery
	// ChannelID, when set, asks for one channel's row instead of the listed
	// channels: a channel the profile may see, listed or not, as
	// VisibleChannel reads it. A channel outside the projection answers
	// ErrNotFound. The ChannelQuery is not applied to it.
	ChannelID string
	// ListPosition says where the page opens; with ChannelID it is not
	// read but for Offset.
	ListPosition
	Limit int
	From  time.Time
	To    time.Time
}

// GuidePage is one page of a profile's guide.
type GuidePage struct {
	Guide
	Search SearchState
	// Channels is how many channels the query lists in all, so a caller
	// knows whether a page follows this one.
	Channels int
	// Offset is where in the list the page starts: the query's ListPosition
	// resolved.
	Offset int
}

// GuidePage returns the guide of query's window for one page of the channels
// VisibleChannels lists for the same ChannelQuery, in that order, or of the
// one channel query.ChannelID names. The page is cut from the lineup, so it
// never holds a row for a channel the list it was cut from did not have;
// with the lineup cache on, the lineup may predate the rows' snapshot by a
// change whose cue has not yet arrived (Projector.withLineup). An offset past the end gives no rows. Rows are as
// GuideWindow lays them out.
//
// A ChannelID outside the projection is decided as VisibleChannel decides it:
// from the lineup alone, before any slot is read, so the answer for a
// withheld channel costs what the answer for one that never existed does.
func (p *Projector) GuidePage(ctx context.Context, scope access.Scope, query GuideQuery) (GuidePage, error) {
	if !query.From.Before(query.To) {
		return GuidePage{}, fmt.Errorf("%w: the guide window ends before it starts", ErrInvalidInput)
	}
	if query.Offset < 0 || query.Limit < 0 {
		return GuidePage{}, fmt.Errorf("%w: the guide page starts or ends before the first channel", ErrInvalidInput)
	}
	var page GuidePage
	err := p.withListLineup(ctx, scope, listQuery(query.ChannelQuery, query.ChannelID), p.now(), func(tx *Repository, l lineup) (err error) {
		var channels []VisibleChannel
		if query.ChannelID != "" {
			channel, err := l.channel(query.ChannelID)
			if err != nil {
				return err
			}
			channels, page.Channels = pageOf([]VisibleChannel{channel}, query.Offset, query.Limit), 1
			page.Offset = min(max(query.Offset, 0), 1)
		} else if channels, page.Offset, page.Channels, err = l.listedPage(query.ChannelQuery, query.ListPosition, query.Limit, &page.Search); err != nil {
			return err
		}
		// It may be a slice of the lineup's list, which may be cached: only read.
		page.LineupRevision = l.revision
		var skipped int
		page.Rows, skipped, err = tx.guideRows(ctx, l, channels, guideRead{
			from: query.From, to: query.To, limit: MaxGuideCells, position: query.ListPosition,
		})
		page.Offset += skipped
		return err
	})
	if err != nil {
		return GuidePage{}, err
	}
	return page, nil
}

// VisibleProgram is a slot the profile may play.
type VisibleProgram struct {
	Program
	// MediaItemID is the catalog item a scheduled slot plays, the episode or
	// the movie; empty for a slot of any other origin. The catalog's own
	// routes describe the item for the profile.
	MediaItemID string
	// Channel is the channel the slot is on.
	Channel Channel
}

// VisibleProgram returns one slot the guide would show the profile, or
// ErrNotFound: a slot on a channel outside the projection, and a slot the
// profile may not play, are the same as a slot that does not exist.
//
// The three cost the same too. The lineup, the slot and the file check are
// read in that order whatever each one finds, so how long the answer takes
// does not tell a slot that exists and is withheld from one that never was.
func (p *Projector) VisibleProgram(ctx context.Context, scope access.Scope, programID string) (VisibleProgram, error) {
	// PostgreSQL refuses text it cannot store and ends the snapshot.
	programID = storableID(programID)
	var out VisibleProgram
	err := p.directLineup(ctx, scope, programID, func(tx *Repository, l lineup) error {
		var slot Program
		var slotErr error
		if strings.HasPrefix(programID, PersonalProgramPrefix) {
			slot, slotErr = queryOne(ctx, tx.db, scanProgramDetail, `SELECT `+programColumns+`,credits,language FROM tv_personal_programs
   WHERE id=$1 AND channel_id IN (SELECT id FROM tv_personal_channels WHERE user_id=$2 AND profile_id=$3)`, programID, scope.UserID, scope.ProfileID)
		} else {
			slot, slotErr = tx.GetProgram(ctx, programID)
		}
		if errors.Is(slotErr, ErrNotFound) && strings.HasPrefix(programID, noListingPrefix) {
			slot, slotErr = tx.getNoListing(ctx, programID, p.now())
		}
		if slotErr != nil && !errors.Is(slotErr, ErrNotFound) {
			return slotErr
		}
		// No file has id 0: a slot without a file asks about that one, so
		// the check still runs.
		fileID := 0
		if slotErr == nil && slot.Origin == ProgramOriginScheduled && slot.FileID != nil {
			fileID = *slot.FileID
		}
		playable, err := tx.playableFileIDs(ctx, l.viewer.filter, []int{fileID})
		if err != nil {
			return err
		}
		if slotErr != nil {
			return ErrNotFound
		}
		channel, err := l.channel(slot.ChannelID)
		if err != nil {
			return err
		}
		if slot.Origin == ProgramOriginPlaceholder {
			if !channel.hasNoListings() {
				return ErrNotFound
			}
			slot.Title = channel.Name
		}
		_, granted := l.granted[channel.ID]
		if !l.viewer.admitsSlot(channel.Channel, granted, slot, playable) {
			return ErrNotFound
		}
		out = VisibleProgram{Program: slot, MediaItemID: playable[fileID].Item, Channel: channel.Channel}
		return nil
	})
	if err != nil {
		return VisibleProgram{}, err
	}
	return out, nil
}

// CanTune answers a tune of channelID at at: the slot on air if the profile
// may play it, and otherwise unavailable time. It is the guide's own answer
// for that moment (the first cell of a window starting at at), so a slot the
// guide shows can be tuned and one it does not show cannot. A channel outside
// the projection answers ErrNotFound. Until is the guide's boundary too, so
// it tells of a hidden slot what the guide tells and no more.
//
// One answer differs from the guide's. A slot whose file is now shorter than
// the slot is on air only up to the file's end; from there to the slot's end
// a tune answers unavailable time, where the guide still shows the slot. The
// file's length comes from the file check the guide's rows already make, so
// the tune reads nothing more for it. A file with no known length plays to
// its slot's end.
func (p *Projector) CanTune(ctx context.Context, scope access.Scope, channelID string, at time.Time) (Tune, error) {
	var tune Tune
	err := p.withVerifiedLineup(ctx, scope, func(tx *Repository, l lineup) error {
		channel, err := l.channel(channelID)
		if err != nil {
			return err
		}
		rows, _, err := tx.guideRows(ctx, l, []VisibleChannel{channel}, guideRead{from: at, to: at.Add(tuneLookahead), limit: 1, tune: true})
		if err != nil {
			return err
		}
		tune = tuneOf(l.revision, channel, rows[0].Cells[0], at)
		if tune.Program == nil && channel.isLive() {
			tune.Refused, err = tx.refusesNow(ctx, l, channel.Channel, at)
		}
		return err
	})
	if err != nil {
		return Tune{}, err
	}
	return tune, nil
}

// tuneOf is the tune answer for at, given the guide's cell at that moment and
// what the file check read of the window's files. CanTune and OnNow both
// answer through it, so what a channel's card shows as on air is what a tune
// of the channel plays.
func tuneOf(revision string, channel VisibleChannel, cell GuideCell, at time.Time) Tune {
	tune := Tune{LineupRevision: revision, Channel: channel, Unavailable: cell.Unavailable, Until: cell.EndAt}
	if cell.Program == nil {
		return tune
	}
	position := cell.Program.Slot().PositionAt(at)
	if fileID := cell.Program.FileID; cell.Program.Origin == ProgramOriginScheduled && fileID != nil {
		// The slot outlasts its file: the file was replaced by a shorter
		// one after the slot started, and a started slot keeps its
		// length. There is nothing at this position to play. A file whose
		// length the catalog does not have (a probe that failed, or read
		// none) is taken to be as long as its slot: the guide shows the
		// slot, and playback start decides what the file can do.
		if length := cell.fileDuration; length > 0 && position >= length {
			tune.Unavailable = UnavailableNoProgram
			return tune
		}
	}
	tune.Program, tune.Position, tune.MediaItemID = cell.Program, position, cell.MediaItemID
	return tune
}

// lineup reads the scope's lineup in one snapshot, everything from the
// database: what the reads that decide access and the reads with no cache
// use.
func (p *Projector) lineup(ctx context.Context, scope access.Scope) (lineup, error) {
	var l lineup
	read := p.repo.ratingsFor(ctx, scope.MaturityLimits)
	err := p.repo.snapshot(ctx, func(tx *Repository) (err error) {
		l, err = tx.loadLineup(ctx, scope, read)
		return err
	})
	return l, err
}

// viewLineup releases the profile's connection before waiting for a
// shared base. A grant or allowance must never meet memberships from
// another generation, even if a cue was lost between replicas. If the
// generation moved, read both in one snapshot as for a child.
func (p *Projector) viewLineup(ctx context.Context, scope access.Scope, offered bool) (lineup, error) {
	var l lineup
	var v viewer
	own := false
	read := p.repo.ratingsFor(ctx, scope.MaturityLimits)
	load := func(tx *Repository) error {
		var ok bool
		var err error
		if v, ok, err = tx.loadViewer(ctx, scope); err != nil || !ok {
			l = buildView(viewer{}, newLineupBase(nil, nil, nil, false), nil)
			return err
		}
		if own || !v.sharesBase() {
			base, err := tx.readBase(ctx, v, true, offered)
			if err != nil {
				return err
			}
			rated, err := v.rated(read)
			if err != nil {
				return err
			}
			l = buildView(v, base, rated)
		}
		return nil
	}
	if err := p.repo.snapshot(ctx, load); err != nil || l.base != nil {
		return l, err
	}
	rated, err := v.rated(read)
	if err != nil {
		return lineup{}, err
	}
	base, err := p.sharedBase(ctx, offered)
	if err != nil {
		return lineup{}, err
	}
	if base.generation != v.generation && (len(v.granted) > 0 || v.reach != nil) {
		own = true
		err = p.repo.snapshot(ctx, load)
		return l, err
	}
	return buildView(v, base, rated), nil
}

// snapshot runs fn against one snapshot of the database, so the reads a
// decision is made of cannot straddle a write: a grant revoked while a
// collection is refilled never shows a channel that was not granted. A
// Repository already in a transaction reads in that transaction.
func (r *Repository) snapshot(ctx context.Context, fn func(tx *Repository) error) error {
	pool, ok := r.db.(*pgxpool.Pool)
	if !ok {
		return fn(r)
	}
	tx, err := pool.BeginTx(ctx, pgx.TxOptions{IsoLevel: pgx.RepeatableRead, AccessMode: pgx.ReadOnly})
	if err != nil {
		return fmt.Errorf("tv: %w", err)
	}
	// After a commit this is a no-op.
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err := fn(r.WithTx(tx)); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return storeError(err)
	}
	return nil
}

// lineup is one profile's projection of the server's channels: a view of a
// base (see lineupBase).
//
// A profile's hidden collections are a choice about its own lists, not
// access. Hiding a collection takes the collection out of collections, and
// takes a channel out of the listed channels only when no collection the
// profile still shows holds it and it is not a favorite. The channel is still
// seen, unlisted, so a favorite, a remembered last channel or a link still
// opens and tunes it.
//
// A lineup may be cached and read by many requests at once: what it hands
// out is read, never changed.
type lineup struct {
	personalMatches []VisibleChannel
	base            *lineupBase
	viewer          viewer
	revision        string
	// sources are the sources with at least one channel the profile sees.
	sources map[string]struct{}
	// setBytes is what the profile's sets (favorites, hidden, granted) and
	// the view's own (granted channels, hideable) hold, counted once.
	setBytes int
	// seen are the base channels the profile may see, as places in lineup
	// order; nil when it sees every one. seenBits is the same as a bitset.
	seen     []int32
	seenBits []uint64
	// idleBits is a bitset of the channels the profile may see and may watch
	// nothing on, which are not in seen: they are read by id alone. Nil when
	// there is none.
	idleBits []uint64
	// listedPlaces are the seen channels the profile lists, as places in
	// lineup order: what a list with no filter holds. Nil when it lists every base
	// channel; the same slice as seen when it lists every channel it sees.
	// listedBits and unlistedBits are bitsets of the listed channels and of
	// those seen and not listed, nil when there are none of the latter.
	listedPlaces []int32
	listedBits   []uint64
	unlistedBits []uint64
	// favorites are the listed favorites, as places in lineup order.
	favorites []int32
	// collections are the collections the profile is shown, in the
	// administrator's order, each with at least one channel it sees.
	collections []VisibleCollection
	// offered are collections and, among them in the same order, the
	// collections the profile hid itself and would otherwise be shown.
	offered []VisibleCollection
	// granted are the channels of the collections granted to the profile.
	granted map[string]struct{}
	// hideable are the ids of offered: the collections the profile may hide,
	// those it is shown and those it would be shown had it not hidden them.
	hideable map[string]struct{}
	// groups are the profile's groups, worked out on first use and shared
	// by every copy of the lineup.
	groups *lineupGroups
	// outside are the listed channels in no collection the profile is
	// shown, worked out on first use and shared by every copy (uncollected).
	outside *lineupUncollected
	// now is what the read's search finds by program, for this read alone
	// (Projector.withNow); nil for a read that searches nothing, and on the
	// cached lineup.
	now *nowMatches
	// kind marks the places whose program on air is of the kind the read asks
	// for (Projector.withKind); nil as now is.
	kind *kindMatches
}

// channel returns a channel of the lineup, or ErrNotFound.
func (l lineup) channel(id string) (VisibleChannel, error) {
	for _, c := range l.viewer.personal {
		if c.ID == id {
			return c.channel(), nil
		}
	}
	if l.base != nil {
		if place, ok := l.base.index[id]; ok && (l.sees(place) || l.idleBits != nil && hasBit(l.idleBits, place)) {
			return l.visible(place), nil
		}
	}
	return VisibleChannel{}, ErrNotFound
}

// listed returns the channels the profile lists that query keeps, in the
// order listedWindow gives them: a copy, which the caller may keep. A
// collection the profile is not shown answers ErrNotFound.
func (l lineup) listed(query ChannelQuery) ([]VisibleChannel, error) {
	page, _, _, err := l.listedWindow(query, ListPosition{}, allOfList)
	return page, err
}

// pick returns those of ids that are channels of the lineup, each once, in
// the order of ids.
func (l lineup) pick(ids []string) []VisibleChannel {
	picked := make([]VisibleChannel, 0, len(ids))
	seen := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		if _, twice := seen[id]; twice {
			continue
		}
		if channel, err := l.channel(id); err == nil {
			seen[id] = struct{}{}
			picked = append(picked, channel)
		}
	}
	return picked
}

// loadLineup reads the scope's profile and projects the server's channels
// for it, everything in r's one snapshot. A profile that fails rule 1 gets an
// empty lineup.
//
// A child profile's reads name the granted collections and their channels,
// and the store lists nothing for an empty set, so a child without a grant
// reads no channel at all rather than every channel filtered afterwards.
//
// This is where a channel or collection owned by a profile would enter: the
// base's reads would also return the rows owned by this profile, and
// buildView would treat an owned channel as granted to its owner.
func (r *Repository) loadLineup(ctx context.Context, scope access.Scope, read ratings) (lineup, error) {
	v, ok, err := r.loadViewer(ctx, scope)
	if err != nil {
		return lineup{}, err
	}
	if !ok {
		return buildView(viewer{}, newLineupBase(nil, nil, nil, false), nil), nil
	}
	return r.lineupFor(ctx, v, liveChannelsOffered(ctx), read)
}

// lineupFor projects the server's channels for a viewer loadViewer returned,
// on a base read in r's snapshot, with live channels when offered.
func (r *Repository) lineupFor(ctx context.Context, v viewer, offered bool, read ratings) (lineup, error) {
	rated, err := v.rated(read)
	if err != nil {
		return lineup{}, err
	}
	base, err := r.readBase(ctx, v, !v.sharesBase(), offered)
	if err != nil {
		return lineup{}, err
	}
	return buildView(v, base, rated), nil
}

// revisionHash writes values into a hash, each with its length, so that a
// sequence of values has one encoding.
type revisionHash struct {
	hash.Hash
	scratch [binary.MaxVarintLen64]byte
}

func (h *revisionHash) int(v int) {
	n := binary.PutVarint(h.scratch[:], int64(v))
	_, _ = h.Write(h.scratch[:n]) // a hash's Write never fails
}

func (h *revisionHash) bytes(b []byte) {
	h.int(len(b))
	_, _ = h.Write(b)
}

func (h *revisionHash) str(values ...string) {
	for _, v := range values {
		h.int(len(v))
		_, _ = io.WriteString(h, v)
	}
}

func (h *revisionHash) bool(values ...bool) {
	for _, v := range values {
		h.scratch[0] = 0
		if v {
			h.scratch[0] = 1
		}
		_, _ = h.Write(h.scratch[:1])
	}
}

// cells tiles [from, to) with one channel's slots for the lineup's profile,
// each a cell of its own, and names the catalog item of each scheduled slot
// it admits.
func (l lineup) cells(channel VisibleChannel, slots []Program, from, to time.Time, playable map[int]playableFile) []GuideCell {
	_, granted := l.granted[channel.ID]
	admitted := make([]*Program, 0, len(slots))
	for i := range slots {
		if l.viewer.admitsSlot(channel.Channel, granted, slots[i], playable) {
			admitted = append(admitted, &slots[i])
		}
	}
	cells := tileGuide(guideEntries(admitted, 0), from, to)
	for i := range cells {
		if slot := cells[i].Program; slot != nil && slot.Origin == ProgramOriginScheduled && slot.FileID != nil {
			file := playable[*slot.FileID]
			cells[i].MediaItemID, cells[i].fileDuration = file.Item, file.Duration
		}
	}
	return cells
}

func compareNames(a, b Channel) int {
	return cmp.Or(cmp.Compare(strings.ToLower(a.Name), strings.ToLower(b.Name)), cmp.Compare(a.Name, b.Name))
}

// channelNumber reads "5", "5.1" or "5-2" as a major and a minor number.
func channelNumber(number string) (major, minor int, ok bool) {
	head, tail, split := strings.Cut(strings.TrimSpace(number), ".")
	if !split {
		head, tail, split = strings.Cut(head, "-")
	}
	major, err := strconv.Atoi(head)
	if err != nil {
		return 0, 0, false
	}
	if split {
		if minor, err = strconv.Atoi(tail); err != nil {
			return 0, 0, false
		}
	}
	return major, minor, true
}
