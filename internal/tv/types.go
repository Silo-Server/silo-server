// Package tv holds TV channels: the sources channels come from, the channels,
// their program timelines, and the rules that generate a scheduled channel's
// timeline from the library (docs/architecture/tv-channels.md). It must not
// import internal/livetv.
package tv

import (
	"encoding/json"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// ScheduledSourceID is the id of the built-in source every scheduled channel
// belongs to. The add_tv_channels migration inserts it.
const ScheduledSourceID = "scheduled"

// SourceKind says where a source's channels come from.
type SourceKind string

const (
	SourceKindScheduled SourceKind = "scheduled"
	SourceKindTuner     SourceKind = "tuner"
	SourceKindPlaylist  SourceKind = "playlist"
)

// ProgramOrigin says what wrote a program.
type ProgramOrigin string

const (
	// ProgramOriginScheduled is a slot of a scheduled channel; it has a FileID.
	ProgramOriginScheduled ProgramOrigin = "scheduled"
	ProgramOriginXMLTV     ProgramOrigin = "xmltv"
	// ProgramOriginPlaceholder is time of a live channel with no listing:
	// a slot a read makes (Channel.noListing), never one it stored.
	ProgramOriginPlaceholder ProgramOrigin = "placeholder"
)

// RuleOrdering is the order a scheduled channel plays its files in.
type RuleOrdering string

// RuleOrderings are every ordering, in the order an editor offers them.
var RuleOrderings = []RuleOrdering{RuleOrderingShuffle, RuleOrderingShuffleShows, RuleOrderingOldest, RuleOrderingNewest,
	RuleOrderingAdded, RuleOrderingCollection}

// ParseRuleOrdering reads an ordering by name. "aired" is the name
// oldest_first had before.
func ParseRuleOrdering(name string) (RuleOrdering, bool) {
	if name == "aired" {
		return RuleOrderingOldest, true
	}
	return RuleOrdering(name), slices.Contains(RuleOrderings, RuleOrdering(name))
}

const (
	// RuleOrderingShuffle shuffles every file: one fixed order per seed.
	RuleOrderingShuffle RuleOrdering = "shuffle"
	// RuleOrderingShuffleShows shuffles movies and series and keeps each
	// series' episodes in order: see shuffleShows.
	RuleOrderingShuffleShows RuleOrdering = "shuffle_shows"
	// RuleOrderingOldest plays the oldest release or air date first, and
	// RuleOrderingNewest the newest.
	RuleOrderingOldest RuleOrdering = "oldest_first"
	RuleOrderingNewest RuleOrdering = "newest_first"
	// RuleOrderingAdded plays the newest file in the library first.
	RuleOrderingAdded RuleOrdering = "added"
	// RuleOrderingCollection plays a channel's one library collection in
	// that collection's own order, a series in it episode by episode.
	RuleOrderingCollection RuleOrdering = "collection_order"
)

// Source is where channels come from. Create reads Kind, Name and Enabled;
// update writes Name and Enabled.
type Source struct {
	ID        string
	Kind      SourceKind
	Name      string
	Enabled   bool
	Revision  int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// Channel is one row a viewer can tune. Its identity is ID: Number is a
// display string that need not be unique, and callers must not key anything
// by it. Create reads every field but ID, Revision and the timestamps; update
// writes every field create reads except SourceID and SourceChannelID.
type Channel struct {
	ID       string
	SourceID string
	// SourceChannelID is the source's own key for the channel, unique within
	// the source. Left empty on create, it is set to the channel's ID, which
	// is what a scheduled channel uses.
	SourceChannelID string
	Number          string
	Name            string
	Callsign        string
	Enabled         bool
	// Present is false once the source stops listing the channel.
	Present       bool
	Tags          []string
	ContentRating string
	// ArtworkRef is the storage key of the channel's logo, the original of
	// an image an administrator uploaded; empty when it has none. Only the
	// logo write sets it.
	ArtworkRef string
	// Color is one of ChannelColors, or empty when the channel has none.
	Color string
	// OnScreenLogo is how the logo shows over a scheduled channel's picture;
	// nil when it was never set, which is off, and on every live channel.
	OnScreenLogo *OnScreenLogo
	// OnScreenLogoRef is the storage key of the original of an image uploaded
	// to show over the picture in place of the logo; empty when the logo
	// shows. Only its own write sets it: create and update leave it.
	OnScreenLogoRef string
	// GuideMinSeconds is the shortest program the channel's guide row shows by
	// itself: a run of consecutive programs each shorter reads as one block
	// (see guideEntries). 0 turns that off, and is what a channel created
	// through the store without a value has; the admin routes default to
	// DefaultGuideMinSeconds, as the column does.
	GuideMinSeconds int
	// ProgramKind is the kind an administrator set for every program on the
	// channel: one of programkind.Choices, or empty to have it worked out.
	ProgramKind programkind.Kind
	// KindsStatedOnly is a channel of a source an administrator set to infer
	// no kinds (livetv.Source.InferProgramKinds). Read with the channel; no
	// channel write here sets it.
	KindsStatedOnly bool
	// GuideBlank is a live channel an administrator set to show nothing
	// where its guide has no listing (placeholder_seconds 0). Read with the
	// channel; no channel write here sets it.
	GuideBlank bool
	// Unsupported is the unix time until which the server holds that nobody
	// can play the live channel's stream (UnplayableAt): 0 when it may play,
	// math.MaxInt64 when its source says so. Read as GuideBlank is.
	Unsupported int64
	// Group is the group a live source puts the channel in, as ViewerGroup
	// shows it; empty when it is in none, and always for a scheduled
	// channel. A refresh writes it; no channel write here does.
	Group string
	// SourceGroup is the group's text as the source stores it: what a
	// collection linked to a group and an allowance of a group match, byte
	// for byte. Empty when Group is.
	SourceGroup string
	Revision    int64
	CreatedAt   time.Time
	UpdatedAt   time.Time
}

// ChannelFilter narrows ListChannels. The zero value lists every channel.
type ChannelFilter struct {
	// SourceID keeps the channels of one source.
	SourceID string
	// All lists channels whatever their id. Without it only IDs are kept, so
	// a caller that passes on an empty set of allowed channels gets none.
	All bool
	// IDs keeps these channels; ignored when All is set.
	IDs []string
	// EnabledOnly drops channels that are disabled or no longer present.
	EnabledOnly bool
}

// Program is one slot on a channel's timeline. Create reads every field but
// ID; update writes every field but ID and ChannelID.
type Program struct {
	ID             string
	ChannelID      string
	StartAt        time.Time
	EndAt          time.Time
	Title          string
	Subtitle       string
	Description    string
	SeasonNumber   *int
	EpisodeNumber  *int
	Categories     []string
	IconArtworkRef string
	Rating         string
	IsLive         bool
	IsNew          bool
	// What a live channel's guide says beyond titles: the year (0 for
	// none), first airing and repeat, a star rating ("7.5/10"), and
	// whether it names an image (served by the program image route, never
	// by address). Credits, Language, Date and HasPoster are read by
	// GetProgram alone.
	Year                        int
	IsPremiere, PreviouslyShown bool
	StarRating                  string
	HasImage                    bool
	// InferredKind is what a guide refresh inferred a live channel's
	// program is; Kind weighs it against what is known when it is read.
	InferredKind programkind.Kind
	// ImageURL is the signed URL of the image, set by the viewer reads
	// that answer the program (never stored, never the guide's address).
	ImageURL string
	// HasPoster is whether the guide names a poster, and PosterURL its
	// signed URL, as ImageURL is for the wide image.
	HasPoster bool
	PosterURL string
	Credits   []Credit
	Language  string
	// Date is the full date the guide gives, YYYY-MM-DD, "" for none.
	Date   string
	Origin ProgramOrigin
	// FileID is the media file a scheduled slot plays. Deleting the file
	// deletes the slot.
	FileID *int
	// Turn is a scheduled slot's place in its rule's rotation. Only a
	// schedule build reads it.
	Turn Turn
}

// Kind is what the program is on channel, "" when nothing says, and whether
// that was inferred rather than stated by the library or the guide.
func (p Program) Kind(channel Channel) (kind programkind.Kind, inferred bool) {
	if p.Origin == ProgramOriginPlaceholder {
		return "", false
	}
	return programkind.Resolve(programkind.Facts{
		Chosen: channel.ProgramKind, StatedOnly: channel.KindsStatedOnly,
		Scheduled: p.Origin == ProgramOriginScheduled, Numbered: p.SeasonNumber != nil || p.EpisodeNumber != nil,
		Categories: p.Categories, Inferred: p.InferredKind, Group: channel.Group, Channel: channel.Name,
	})
}

// Credit is one person a guide or the library credits on a program: a role
// (director, actor, writer, adapter, producer, composer, editor, presenter,
// commentator, guest), a name, and who an actor plays, when known.
type Credit struct {
	Role      string `json:"role"`
	Name      string `json:"name"`
	Character string `json:"character,omitempty"`
}

// ProgramFilter narrows ListPrograms to slots that overlap [From, To). A zero
// From or To leaves that side open.
type ProgramFilter struct {
	// AllChannels lists slots whatever their channel. Without it only
	// ChannelIDs are kept, so an empty set of allowed channels lists none.
	AllChannels bool
	// ChannelIDs keeps these channels' slots; ignored when AllChannels is set.
	ChannelIDs []string
	From       time.Time
	To         time.Time
}

// Rule generates a scheduled channel's timeline. Selector is the catalog
// selector as stored; the schedule generator owns its shape. Create reads
// ChannelID, Selector, Ordering, Seed and AnchorAt; update writes the last
// four.
type Rule struct {
	ChannelID string
	Selector  json.RawMessage
	Ordering  RuleOrdering
	Seed      int64
	AnchorAt  time.Time
	Revision  int64
	// ContinueFromChannelID names the original whose retained slots the
	// first build of an unedited copy can use. A copy of a pending copy
	// points directly at the channel with the timeline.
	ContinueFromChannelID string
	// BuiltAt is when the channel's timeline was last built from this rule,
	// and BuiltCandidates how many files the selector matched then. Both are
	// nil until the rule's first build and after the rule is replaced. Only
	// a build writes them.
	BuiltAt         *time.Time
	BuiltCandidates *int
}
