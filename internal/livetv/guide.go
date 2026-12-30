package livetv

import (
	"context"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"
)

// Bounds of guide data.
const (
	MaxGuideSources         = 10
	MaxGuideCompressedBytes = 64 << 20
	MaxGuideExpandedBytes   = 512 << 20
	MaxGuideParseTime       = 5 * time.Minute
	MaxGuideDepth           = 32
	MaxGuideChannels        = 50000
	MaxGuidePrograms        = 1000000
	MaxGuideTokenBytes      = 64 << 10
	// MaxProgramsPerChannelDay is how many programs a channel publishes for
	// any 24 hours.
	MaxProgramsPerChannelDay = 500
	// GuidePast and GuideFuture bound what is published and kept.
	GuidePast   = 48 * time.Hour
	GuideFuture = 14 * 24 * time.Hour
	// GuidePruneInterval is how often old guide rows are deleted, guide
	// sources or none.
	GuidePruneInterval = 6 * time.Hour
	// DefaultGuideRefresh is how often a guide source is read again.
	DefaultGuideRefresh = 12 * time.Hour
)

// GuideSource is a guide document an operator supplies: an XMLTV file the
// server fetches or reads from its import directory.
type GuideSource struct {
	ID            string
	Name          string
	Enabled       bool
	Scope         GuideScope
	ConfigPresent bool
	// AddressOrigin and AddressFile are as Source has them.
	AddressOrigin    string
	AddressFile      string
	ConfigGeneration int64
	// PublishedGeneration is the config generation whose programs are in
	// the timeline now.
	PublishedGeneration int64
	RefreshInterval     time.Duration
	Status              SourceStatus
	StatusCode          string
	// Held is what the last refresh's document held when it was held
	// (Status SourceHeld), nil otherwise; ChannelCount and ProgramCount
	// are still the applied document's.
	Held *HeldRefresh
	// LastRefreshAt is the last refresh, whatever came of it.
	LastRefreshAt *time.Time
	RefreshHealth
	GuideEarly
	// ChannelsLost and ChannelsGained are the last applied refresh's
	// PublishResult.Lost and Gained, nil when none was counted.
	ChannelsLost, ChannelsGained *int
	// ChannelsGeneration counts the channel lists the source's refreshes
	// stored (ReplaceGuideChannels): 0 for none yet. It only grows.
	ChannelsGeneration int64
	ChannelCount       int
	ProgramCount       int
	Revision           int64
	CreatedAt          time.Time
	UpdatedAt          time.Time
}

// GuideScope says which live sources a guide source gives listings to: every
// one, or, when Limited, those of SourceIDs alone. A limited scope with none
// left, its live sources deleted, serves nothing.
type GuideScope struct {
	Limited bool
	// SourceIDs are in id order, and empty unless Limited.
	SourceIDs []string
}

// Serves reports whether the guide source may match channels of a live source.
func (s GuideScope) Serves(liveSourceID string) bool {
	return !s.Limited || slices.Contains(s.SourceIDs, liveSourceID)
}

// Checked is the scope as it is stored, its live sources in id order, or a
// *FieldError for one that cannot be. Whether the live sources exist is the
// store's to say, with UnknownScopeSource.
func (s GuideScope) Checked() (GuideScope, error) {
	refuse := func(detail string) (GuideScope, error) {
		return GuideScope{}, &FieldError{Field: "source_ids", Detail: detail}
	}
	ids := slices.Sorted(slices.Values(s.SourceIDs))
	switch {
	case !s.Limited && len(ids) > 0:
		return refuse("a guide source for every live source names none")
	case s.Limited && len(ids) == 0:
		return refuse("a limited guide source names at least one live source")
	case len(slices.Compact(slices.Clone(ids))) < len(ids):
		return refuse("a live source is named twice")
	case slices.ContainsFunc(ids, func(id string) bool { return !utf8.ValidString(id) || strings.ContainsRune(id, 0) }):
		return GuideScope{}, UnknownScopeSource()
	}
	return GuideScope{Limited: s.Limited, SourceIDs: ids}, nil
}

// UnknownScopeSource refuses a scope that names something other than a live
// source, the scheduled channels' source included.
func UnknownScopeSource() error {
	return &FieldError{Field: "source_ids", Detail: "no such live source"}
}

// ScopeRefusesPick refuses an administrator's pick of a guide source whose
// scope leaves the channel's live source out.
func ScopeRefusesPick() error {
	return &FieldError{Field: "guide_source_id", Detail: "this guide source is limited to other live sources"}
}

// GuideSourceConfig is where a guide document is read from; stored
// encrypted in tv_epg_sources.config_ciphertext.
type GuideSourceConfig struct {
	Location     Location
	Headers      map[string]Secret
	AllowPrivate bool
}

// GuideSourceEdit creates or changes a guide source; nil keeps.
type GuideSourceEdit struct {
	Name            *string
	Enabled         *bool
	Config          *GuideSourceConfig
	RefreshInterval *time.Duration
	// Scope replaces the scope whole.
	Scope *GuideScope
}

// GuideChannel is a channel as a guide document lists it.
type GuideChannel struct {
	// Key is the document's id for the channel.
	Key          string
	DisplayNames []string
	Icon         Secret
	// Declarations counts the <channel> elements that declared the id, and
	// Declared holds the first name of each, in order, at most
	// MaxDeclaredNames of them (Declarations counts on past it). A guide
	// gives one channel's several names (a call sign, a number, a brand) in
	// one element; one that declares an id again and again, one name
	// each, may be stamping it onto unrelated channels (readDeclarations).
	// Both are a refresh's, and stored with the channel
	// (GuideStore.AllGuideChannels answers them); zero elsewhere.
	Declarations int
	Declared     []string
	// NoPrograms reports a channel the document lists and gives no program
	// at all, as a refresh found it. Matching passes it over: a channel
	// mapped to it would show no listings, and could not be matched
	// by another guide source meanwhile. Unknown (false) elsewhere.
	NoPrograms bool
	// NothingAhead reports a channel no program of which ends after the
	// refresh, as the refresh found it. It is matched as any other, and
	// what a channel mapped to it has is kept (GuideKeepRefreshes). Unknown
	// (false) elsewhere.
	NothingAhead bool
	// New reports a channel the document applied before this one did not
	// list: a missing id is taken to be renamed to it, where one listed all
	// along is another channel of the same name. Unknown (false) elsewhere.
	New bool
}

// GuideProgram is one program of a guide document, times in UTC.
type GuideProgram struct {
	ChannelKey    string
	StartAt       time.Time
	EndAt         time.Time
	Title         string
	Subtitle      string
	Description   string
	Categories    []string
	SeasonNumber  *int
	EpisodeNumber *int
	Rating        string
	IsLive, IsNew bool
	Icon          Secret
	// Year is the year the guide dates the program (its <date>), 0 when it
	// gives none or one out of MinGuideYear to MaxGuideYear.
	Year int
	// IsPremiere and PreviouslyShown are the guide's <premiere> and
	// <previously-shown>.
	IsPremiere, PreviouslyShown bool
	// StarRating is the first <star-rating> value, as the guide writes it
	// ("7.5/10").
	StarRating string
	// Credits are the first MaxGuideCredits people the guide credits, in
	// its order.
	Credits []GuideCredit
	// Language is the guide's <language> for the program.
	Language string
	// ExternalIDs are the ids other systems give the program, from the
	// guide's <episode-num> elements of systems other than xmltv_ns and
	// onscreen ("dd_progid", "imdb.com"), at most MaxGuideExternalIDs, by
	// system. They are for matching, not for viewers.
	ExternalIDs []GuideExternalID
}

// GuideCredit is one person a guide credits on a program.
type GuideCredit struct {
	// Role is the credit's element: director, actor, writer, adapter,
	// producer, composer, editor, presenter, commentator or guest.
	Role string
	Name string
}

// GuideExternalID is one id another system gives a program.
type GuideExternalID struct {
	System, ID string
}

// Bounds of the text a guide gives a program, so that a guide of a million
// programs stays a bounded amount of data, and a rating fits its index:
// longer values are cut on a whole character.
const (
	MaxGuideTitleRunes       = 500 // a title or a subtitle
	MaxGuideDescriptionRunes = 5000
	MaxGuideCategoryRunes    = 100
	MaxGuideRatingRunes      = 32
)

// Bounds of the program fields a guide gives beyond its titles, cut in the
// same way; characters that do not show (controls, format characters) are
// dropped.
const (
	MinGuideYear        = 1870
	MaxGuideYear        = 2100
	MaxGuideCredits     = 10
	MaxGuideCreditRunes = 120
	MaxGuideStarRating  = 16
	// MaxGuideIconBytes bounds a program image's address, as long as any
	// a server could fetch.
	MaxGuideIconBytes     = 2048
	MaxGuideLanguageRunes = 32
	MaxGuideExternalIDs   = 8
	MaxGuideIDSystemBytes = 64
	MaxGuideIDBytes       = 128
)

// GuideSink receives a document's channels and programs as they are parsed.
// An error from the sink stops the parse.
type GuideSink interface {
	Channel(GuideChannel) error
	Program(GuideProgram) error
}

// GuideStats counts what a parse read and left out.
type GuideStats struct {
	Channels, Programs int
	// Skipped counts programs left out: no channel, no or unreadable times,
	// an end not after its start.
	Skipped int
}

// MaxDeclaredNames bounds the declarations' names a guide channel keeps.
const MaxDeclaredNames = 64

// GuideMatch says how a channel got its guide channel.
type GuideMatch string

const (
	// GuideMatchOverride: an administrator chose it. Never changed by a
	// refresh.
	GuideMatchOverride GuideMatch = "override"
	// GuideMatchID: the channel's guide id is the guide channel's key.
	GuideMatchID GuideMatch = "guide_id"
	// GuideMatchName: exactly one guide channel has the channel's name,
	// compared without case, spacing or punctuation.
	GuideMatchName GuideMatch = "name"
	// GuideMatchNone: nothing matched. The channel has no listings.
	GuideMatchNone GuideMatch = "none"
	// GuideMatchSharedID: the channel's guide id names a guide channel, but
	// that id is used for unrelated channels: other channels of its source
	// share it and the channel's name does not resemble the guide
	// channel's, or the guide channel's own names are those of unrelated
	// channels (MatchGuide, rule 3). It is unmatched in every respect: no
	// programs. The
	// mapping keeps the guide source and key the id named, for an
	// administrator to see and map by hand.
	GuideMatchSharedID GuideMatch = "shared_id"
	// GuideMatchOff: an administrator said the channel has no guide.
	GuideMatchOff GuideMatch = "off"
)

// Matched reports whether the match gives the channel a guide channel's
// programs: override, guide_id or name. Any other value, now or later, is
// unmatched.
func (m GuideMatch) Matched() bool {
	return m == GuideMatchOverride || m == GuideMatchID || m == GuideMatchName
}

// GuideMapping is a channel's place in guide data.
type GuideMapping struct {
	// GuideSourceID and ChannelKey name the guide channel; both empty when
	// Match is none or off. For shared_id they name the guide channel the
	// id would have matched. A channel has at most one guide source.
	GuideSourceID string
	ChannelKey    string
	Match         GuideMatch
	// Placeholder is 0 for a channel whose guide row is empty where it has no
	// guide data. Any other value shows that time as one slot with no
	// listing; its length once was the slots', and is kept as stored.
	// In a GuideAdmin.SetChannelGuide request a negative value keeps the
	// channel's own.
	Placeholder time.Duration
	// Missing is MatchGuide's answer alone, never stored with the mapping:
	// the document has nothing for the guide channel, and the channel keeps
	// the listings it has for a while (GuideKeepRefreshes).
	Missing bool
}

// MappableChannel is what matching reads of a lineup channel. Every live
// channel is matched, turned on or not, so an administrator sees each one's
// mapping before turning it on; only a channel that is turned on (Enabled)
// has programs published, so that a guide refresh costs
// what viewers can see and not the size of the sources.
type MappableChannel struct {
	ID string
	// SourceID is the channel's live source: a guide id is shared among the
	// channels of one source. Absent is a channel its source has not listed
	// for SharedIDAbsentFor, which no longer counts towards a shared id; a
	// channel absent for less still counts, so a list that drops and brings
	// back a channel does not make another flap.
	SourceID string
	Absent   bool
	GuideID  string
	Name     string
	Enabled  bool
	Current  GuideMapping
	// LastMiss is a channel whose guide channel has been missing for so
	// long that one more refresh without it ends what it keeps
	// (GuideMissesOver); or whose guide has been given another address, of
	// which nothing is kept.
	LastMiss bool
	// GivenUp is a channel whose guide's applied refreshes have missed its
	// guide channel for so long already (GuideMissesOver, at the last of
	// them), where LastMiss looks one refresh ahead: another guide source may
	// have the channel now, even one that had to leave it to the guide it has.
	// Time alone does not get there: a guide that fails gives nothing up.
	GivenUp bool
	// Kept is a channel whose guide only keeps its listings, by guide id or
	// name: the guide's last refresh did not have it. Another guide that has
	// its guide id may take it.
	Kept bool
	// TakenFrom is the guide source another took the channel from in that
	// way, which has it back once it lists it again.
	TakenFrom string
	// Scopes are the limited guide sources, one map for the whole lineup,
	// read with it. Nil when every guide source serves every live source.
	Scopes GuideScopes
}

// GuideScopes are the guide sources limited to some live sources, by id. One
// that is not in it serves every live source.
type GuideScopes map[string]LimitedGuide

// LimitedGuide is a guide source limited to some live sources.
type LimitedGuide struct {
	Enabled   bool
	SourceIDs []string
}

func (s GuideScopes) serves(guideSourceID, liveSourceID string) bool {
	limited, ok := s[guideSourceID]
	return !ok || slices.Contains(limited.SourceIDs, liveSourceID)
}

// First reports whether a guide source goes before those that serve every
// live source: it is on, and limited to live sources that include this one.
func (s GuideScopes) First(guideSourceID, liveSourceID string) bool {
	return s[guideSourceID].Enabled && s.serves(guideSourceID, liveSourceID)
}

// off reports a limited guide source that is turned off.
func (s GuideScopes) off(guideSourceID string) bool {
	limited, ok := s[guideSourceID]
	return ok && !limited.Enabled
}

// OpenTo reports whether a refresh of a guide source may match the channel
// by its guide id, and by its name (rules 1 and 2 of MatchGuide).
func (c MappableChannel) OpenTo(guideSourceID string) (byID, byName bool) {
	switch current := c.Current; {
	case current.Match == GuideMatchOverride, current.Match == GuideMatchOff, !c.Scopes.serves(guideSourceID, c.SourceID), c.reserved(guideSourceID):
		return false, false
	case current.GuideSourceID == "", current.GuideSourceID == guideSourceID, current.Match == GuideMatchSharedID:
		return true, true
	case c.Scopes.off(guideSourceID):
		// Refreshed by hand: what it took, the next refresh of a guide source
		// that is on would take back.
		return false, false
	case c.TakenFrom == guideSourceID, c.Scopes.off(current.GuideSourceID):
		return true, true
	case c.Scopes.First(guideSourceID, c.SourceID) && !c.limited(current.GuideSourceID):
		return true, true
	}
	return c.Kept, false
}

func (c MappableChannel) limited(guideSourceID string) bool {
	_, ok := c.Scopes[guideSourceID]
	return ok
}

// reserved reports a channel that a guide source limited to its live source
// holds against one that serves every live source, until the holder's
// refreshes have missed its guide channel for so long that it is given up.
func (c MappableChannel) reserved(guideSourceID string) bool {
	return (c.Current.Match == GuideMatchID || c.Current.Match == GuideMatchName) && !c.GivenUp &&
		!c.limited(guideSourceID) && c.Scopes.First(c.Current.GuideSourceID, c.SourceID)
}

// SharedIDAbsentFor is how long a channel its source no longer lists still
// counts towards a guide id shared by the channels of the source.
const SharedIDAbsentFor = 7 * 24 * time.Hour

// MatchGuide maps channels to the channels of one guide source. It is the
// one rule for a guide row with a missing or unmatched id, and it is the
// same in a refresh and in the admin mapping preview:
//
//  1. A channel whose mapping is an override or off keeps it, whatever the
//     document says, an override whose guide channel is gone or whose guide
//     source does not serve the channel's live source included. No other
//     channel is matched outside the guide source's scope (Scopes), and one
//     it holds there goes back to none at once.
//  2. A channel mapped to another guide source keeps that mapping, unless
//     that source only keeps what the channel had (Kept) and this one lists
//     its guide id with programs ahead. Its name is not enough: that is
//     another country's channel more often than not. A channel taken so goes
//     back to the source it was taken from once that lists it again with
//     programs ahead (TakenFrom), so one short document moves nothing for
//     good.
//     A guide source that is on and limited to the channel's live source
//     goes before one that serves every live source (GuideScopes.First). It
//     takes the channel from that one by guide id or by name, if it has
//     programs ahead; by name too, since the result must not depend on which
//     was refreshed first. That one does not take it back, even while it is
//     Kept: a gap in the right guide must not bring back the wrong one. It
//     may once the limited one's applied refreshes have missed the guide
//     channel for as long as listings are kept (GivenUp), not when one more
//     miss would do (LastMiss). Two limited guide sources, or two that serve
//     every live source, are equals.
//     Turning a limited guide source off undoes that: any other that serves
//     the channel's live source takes what it holds, by guide id or by name,
//     if it has programs ahead. While it is off, a refresh of it takes no
//     channel another guide source has matched. Turned on, it goes before
//     those that serve every live source again.
//  3. Otherwise the channel's guide id, if a guide channel has exactly that
//     key, or the same key without regard to case when exactly one does.
//     Several channels may share one guide channel: each gets its programs,
//     except where two or more channels of one live source reach the same
//     guide channel by id. Then only the channels whose names resemble the
//     guide channel keep it (guide_shared.go); the rest are shared_id,
//     unmatched, and are not matched by name either. Channels of other
//     sources, overrides, off and channels their source has not listed for
//     SharedIDAbsentFor (Absent) do not count towards the two. A channel
//     that rule 2 reserves for a limited guide source does: it is judged
//     with the others and keeps its own mapping, or the neighbor it leaves
//     would be alone on the id and trusted. An Absent
//     channel left shared_id by an earlier refresh stays so while it is
//     absent: it is not given the id back for lack of the others.
//     A guide channel whose id the guide declared again and again for
//     different channels (readDeclarations) is no evidence for any of them:
//     no channel keeps it, by id or by name, alone on the id, absent or
//     not, but the largest group of two or more copies of one channel that
//     resembles most of its declarations (keepAmbiguous). On one the guide
//     declared several times for one channel and a few others (strays), a
//     channel that resembles only strays' names loses the id, alone or not;
//     the others keep it as the guide holds them together. The several
//     names of one declaration are one channel's aliases; two or more
//     channels that keep an id declared once must be copies of one channel
//     (keepCopies). A channel shared_id on another guide source may be
//     matched here, and stays as it was otherwise.
//     Both sides are bounded the same way before they are compared: a guide
//     channel's key is BoundKey of its id (the guide parser's duty), and
//     the lineup's guide id is passed through BoundKey here, so an id
//     longer than MaxKeyBytes still matches its guide channel, by the
//     digest both became. Such an id has no match without regard to case.
//  4. Otherwise the channel's name, if exactly one guide channel has a
//     display name that normalizes to it and no guide id matched. A name
//     two guide channels share matches nothing: a wrong guide is worse than
//     none.
//  5. Otherwise none; but a channel this source mapped before, whose guide
//     channel is missing from the document, keeps its mapping for a while
//     (guideIndex.keeps), marked Missing. A missing guide id is kept before
//     rule 4: a guide channel of the same name that the guide listed all
//     along is another country's more often than not. One it lists for the
//     first time (New) is the id renamed, and is matched. A channel left
//     shared_id is kept before rule 4 too: it would be matched by name and
//     refused again when the guide channel is back.
//
// A mapping to a guide channel the document has nothing for is marked
// Missing whichever rule gave it, an override included.
//
// A guide channel the document gives no program at all (NoPrograms) takes
// no new channel, by id or by name: it has nothing to show. A channel
// mapped to it before keeps its mapping while it is dark, so a guide that
// is empty for a day flaps nothing.
//
// Guide channels no lineup channel maps to are not an error and publish
// nothing.
func MatchGuide(guideSourceID string, channels []MappableChannel, guide []GuideChannel) map[string]GuideMapping {
	x := newGuideIndex(guide)
	out := make(map[string]GuideMapping, len(channels))
	// The channels each guide channel was reached by id from, by source.
	type shareKey struct{ source, key string }
	byID := map[shareKey][]int{}
	// elsewhere are the channels of another guide source that this one may
	// match (OpenTo): they stay as they were if it does not.
	var elsewhere []int
	for i, c := range channels {
		if c.Current.GuideSourceID == guideSourceID && c.Current.Match != GuideMatchOverride && !c.Scopes.serves(guideSourceID, c.SourceID) {
			out[c.ID] = GuideMapping{Match: GuideMatchNone, Placeholder: c.Current.Placeholder}
			continue
		}
		if key := x.reach(c.GuideID); key != "" && !c.Absent && c.reserved(guideSourceID) {
			k := shareKey{c.SourceID, key}
			byID[k] = append(byID[k], i)
		}
		mapping := x.match(guideSourceID, c)
		if x.weaker(mapping, c.Current) && x.keeps(guideSourceID, c) {
			// Judged when its guide channel was last listed: there is
			// nothing to judge it by now.
			mapping = c.Current
			mapping.Missing = true
			out[c.ID] = mapping
			continue
		}
		mapping.Missing = x.missing(guideSourceID, mapping)
		if byID, _ := c.OpenTo(guideSourceID); byID && c.Current.GuideSourceID != "" && c.Current.GuideSourceID != guideSourceID {
			elsewhere = append(elsewhere, i)
		}
		switch {
		case mapping.Match != GuideMatchID || mapping.GuideSourceID != guideSourceID:
		case !c.Absent:
			k := shareKey{c.SourceID, mapping.ChannelKey}
			byID[k] = append(byID[k], i)
		case x.ambiguous[mapping.ChannelKey]:
			mapping.Match, mapping.Missing = GuideMatchSharedID, false
		case c.Current.Match == GuideMatchSharedID && c.Current.GuideSourceID == guideSourceID && c.Current.ChannelKey == mapping.ChannelKey:
			mapping = c.Current
		}
		out[c.ID] = mapping
	}
	for k, members := range byID {
		if x.trusted(k.key, len(members)) {
			continue
		}
		names := make([]string, len(members))
		for j, i := range members {
			names[j] = channels[i].Name
		}
		for j, kept := range x.keepOnID(k.key, names) {
			if id := channels[members[j]].ID; !kept && out[id].GuideSourceID == guideSourceID {
				m := out[id]
				m.Match, m.Missing = GuideMatchSharedID, false
				out[id] = m
			}
		}
	}
	for _, i := range elsewhere {
		if c, m := channels[i], out[channels[i].ID]; !m.Match.Matched() || m.Missing && c.Current.Match.Matched() {
			out[c.ID] = c.Current
		}
	}
	return out
}

// guideIndex is a guide source's guide channels as MatchGuide looks them
// up: by key, by key without case, and by name.
type guideIndex struct {
	byKey            map[string]string
	byFolded, byName map[string][]string
	guide            map[string]GuideChannel
	// declared are what the declarations of the guide channels declared
	// more than once say (readDeclarations); ambiguous those declared again
	// and again for different channels; empty those the document gives no
	// program, which take no new channel.
	declared         map[string]declarations
	ambiguous, empty map[string]bool
}

func newGuideIndex(guide []GuideChannel) guideIndex {
	x := guideIndex{byKey: make(map[string]string, len(guide)), byFolded: map[string][]string{}, byName: map[string][]string{},
		guide: make(map[string]GuideChannel, len(guide)), declared: map[string]declarations{}, ambiguous: map[string]bool{}, empty: map[string]bool{}}
	for _, g := range guide {
		x.guide[g.Key] = g
		x.byKey[g.Key] = g.Key
		folded := strings.ToLower(g.Key)
		x.byFolded[folded] = append(x.byFolded[folded], g.Key)
		if g.NoPrograms {
			x.empty[g.Key] = true
		}
		if d := readDeclarations(g); d.several {
			x.declared[g.Key] = d
			if d.ambiguous {
				// No channel is matched to it by name: its names are other
				// channels'.
				x.ambiguous[g.Key] = true
				continue
			}
		}
		seen := map[string]bool{}
		for _, name := range g.DisplayNames {
			if n := NormalizeGuideName(name); n != "" && !seen[n] {
				seen[n] = true
				x.byName[n] = append(x.byName[n], g.Key)
			}
		}
	}
	return x
}

// reach is the key of the guide channel a guide id names, "" for none.
func (x guideIndex) reach(guideID string) string {
	id := BoundKey(strings.TrimSpace(guideID))
	if id == "" || x.byKey[id] != "" {
		return id
	}
	if folded := x.byFolded[strings.ToLower(id)]; len(folded) == 1 {
		return folded[0]
	}
	return ""
}

// match is a channel's mapping by rules 1 to 4, before the shared-id rule.
func (x guideIndex) match(guideSourceID string, c MappableChannel) GuideMapping {
	mapping := c.Current
	byID, byName := c.OpenTo(guideSourceID)
	if !byID {
		return mapping
	}
	mapping.GuideSourceID, mapping.ChannelKey, mapping.Match = "", "", GuideMatchNone
	name := NormalizeGuideName(c.Name)
	switch key := x.reach(c.GuideID); {
	case key != "":
		mapping.GuideSourceID, mapping.ChannelKey, mapping.Match = guideSourceID, key, GuideMatchID
	case byName && name != "" && len(x.byName[name]) == 1:
		mapping.GuideSourceID, mapping.ChannelKey, mapping.Match = guideSourceID, x.byName[name][0], GuideMatchName
	}
	if mapping.Match.Matched() && x.empty[mapping.ChannelKey] &&
		(c.Current.GuideSourceID != guideSourceID || c.Current.ChannelKey != mapping.ChannelKey || !c.Current.Match.Matched()) {
		// A guide channel with nothing to show takes no new channel; one
		// mapped to it before keeps it while it is empty.
		mapping.GuideSourceID, mapping.ChannelKey, mapping.Match = "", "", GuideMatchNone
	}
	return mapping
}

// trusted reports n channels of one source that keep the guide channel
// they reached by id with no question asked: one alone, on an id that is
// neither ambiguous nor partly stamped.
func (x guideIndex) trusted(key string, n int) bool {
	return n < minSharedGroup && !x.ambiguous[key] && len(x.declared[key].strays) == 0
}

// keepOnID answers which of the channels of one source that reached a
// guide channel by id (by name) keep it, nil when all of them do.
//
// The id's own channel and its copies keep it by any of the rules or by
// keepOwn, which reads the id.
func (x guideIndex) keepOnID(key string, names []string) []bool {
	kept := x.keepByNames(key, names)
	if kept == nil {
		return nil
	}
	for i, own := range keepOwn(names, x.guide[key]) {
		kept[i] = kept[i] || own
	}
	return kept
}

// keepByNames is keepOnID by what the names say of one another alone.
func (x guideIndex) keepByNames(key string, names []string) []bool {
	g, d := x.guide[key], x.declared[key]
	switch {
	case x.ambiguous[key]:
		return keepAmbiguous(names, g)
	case x.trusted(key, len(names)):
		return nil
	case len(names) < minSharedGroup:
		// A channel alone on the id is trusted, but the strays' own.
		offered, stray := guideOffers(g, d)
		return []bool{!judge(parseName(names[0]), offered, stray).strayOnly}
	case d.several:
		// The guide holds the family together, so feeds the names tell
		// apart ("LGA 01", "LGA 02" of one event) keep it.
		keep, _ := keepShared(names, g, d)
		return keep
	default:
		return keepCopies(keepShared(names, g, d))
	}
}

// NormalizeGuideName is a name as matching compares it: letters and digits
// only, lower case.
func NormalizeGuideName(name string) string {
	var buf [64]byte
	b := buf[:0]
	for _, r := range name {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b = utf8.AppendRune(b, unicode.ToLower(r))
		}
	}
	return string(b)
}

// GuideChannelQuery asks for a page of a guide document's channels.
type GuideChannelQuery struct {
	// Search keeps channels whose key or one of whose display names holds
	// it, compared as NormalizeGuideName compares; empty keeps all.
	Search string
	// After is the key of the last channel of the page before; empty starts
	// at the first.
	After string
	// Limit is at most MaxGuideChannelPage.
	Limit int
}

// MaxGuideChannelPage is the most guide channels one page lists.
const MaxGuideChannelPage = 200

// GuideChannelPage is one page of a guide document's channels.
type GuideChannelPage struct {
	Channels []GuideChannel
	// More reports that channels follow the last one listed.
	More bool
}

// PublishResult is what a publication wrote.
type PublishResult struct {
	Channels, Programs int
	// Capped counts programs left out by MaxProgramsPerChannelDay.
	Capped int
	// Kept counts the channels left as they were, their guide channel
	// missing (GuideKeepRefreshes) or not read. Lost counts the channels
	// that had listings ahead before the publication and got none from it,
	// the kept ones included; Gained those that got some and had none.
	Kept, Lost, Gained int
}

// GuideStore is what the live core reads of the stored guide sources
// (tv_epg_sources): how to reach one, for the images it names.
type GuideStore interface {
	// EnabledConfig reads enabled state, credentials and generation together.
	EnabledConfig(ctx context.Context, id string) (GuideSourceConfig, int64, error)
}

// GuidePublisher writes programs into tv_epg_programs, the one timeline the
// guide, On Now and tune already read.
//
// Publish makes, for each channel mapped to the guide source, the programs
// between now-GuidePast and now+GuideFuture what the document says.
// A transaction locks a bounded batch of channels. It writes only if the guide
// source still has generation and the channel still has the mapping the
// programs were collected for. If a batch fails, earlier batches
// stay published and later channels keep their schedules.
// Rows carry origin xmltv, the guide source's id and the generation.
// Overlapping programs are cut so a channel's slots never overlap.
// Publishing leaves scheduled channels alone.
//
// A program keeps its id across publications until its row ends before
// now-GuidePast, when Prune, or a publication that needs its time, may
// delete it: a row is matched by
// (channel, start), which is unique, and updated in place; only a program
// the document no longer has is deleted and only a new one inserted. So an
// id a client holds (a session's current program, a guide cell) stays
// readable after a refresh that changed nothing about that program.
//
// A stretch of a live channel with no program is no row: a read makes one
// slot of it (internal/tv, Channel.noListing), so a channel shows something
// on air whether or not a guide knows it, and nothing has to run to keep it
// so. A profile whose access depends on what is on air is then decided by
// the channel alone.
type GuidePublisher interface {
	Publish(ctx context.Context, guideSourceID string, generation int64, programs func(yield func(GuideProgram) bool)) (PublishResult, error)
	// Prune deletes live channels' programs that ended before now-GuidePast.
	Prune(ctx context.Context, now time.Time) (int, error)
}

// GuideRefresher is one guide source's refresh end to end: read the
// document through the source's guarded transport or from the import
// directory, parse, record its channels, match, publish and
// record the outcome. It is what the scheduled task and the
// admin sync route run.
type GuideRefresher interface {
	// Refresh reads a guide source and publishes it; force publishes it
	// past the shrink gate (ShouldHoldGuide), for this read only.
	Refresh(ctx context.Context, guideSourceID string, force bool) (PublishResult, error)
}
