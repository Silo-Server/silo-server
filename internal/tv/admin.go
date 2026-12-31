package tv

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/tv/programkind"
)

// Bounds of what an administrator authors. Text lengths count characters and
// stay under what a guide row carries whole (the viewer routes cut longer
// text), so a guide never shows an authored value cut.
const (
	// MaxScheduledChannels is how many scheduled channels a server holds.
	// The viewer's channel list is one unpaged answer and every channel is
	// rebuilt each hour, so the lineup has a ceiling.
	MaxScheduledChannels = 500
	// MaxCollections is how many collections a server holds.
	MaxCollections = 200
	// MaxCollectionChannels is how many channels a collection that does
	// not follow a group holds: as many as a replacement of its list takes
	// (replaceAdminTVCollectionChannels), so the admin can always edit it.
	// A larger group is followed, not copied, and stays followed.
	MaxCollectionChannels = 10000

	MaxChannelNameLen     = 200
	MaxChannelNumberLen   = 16
	MaxChannelCallsignLen = 32
	MaxChannelRatingLen   = 32
	MaxChannelTags        = 20
	MaxChannelTagLen      = 50
	MaxCollectionNameLen  = 200
	// MaxSortOrder bounds a collection's sort order on both sides.
	MaxSortOrder = 1_000_000
	// MaxBulkChannelEdits is how many channels one bulk edit changes.
	MaxBulkChannelEdits = 200
	// DefaultGuideMinSeconds and MaxGuideMinSeconds bound a channel's
	// GuideMinSeconds. The maximum also bounds how far back a guide read
	// looks for the start of a block.
	DefaultGuideMinSeconds = 300
	MaxGuideMinSeconds     = 3600
	// MaxRuleSeed keeps a seed exact in a JSON number.
	MaxRuleSeed int64 = 1<<53 - 1
)

// ErrLimitReached means the server already holds as many channels or
// collections as it allows.
var ErrLimitReached = errors.New("tv: limit reached")

// ErrSwitchRunning means another switch of channels by filter is running,
// on this server or another: one runs at a time.
var ErrSwitchRunning = errors.New("tv: a switch of channels is already running")

// ErrSwitchCountChanged means a switch by filter was asked for a list of
// one length and the filter now keeps another: nothing was switched.
var ErrSwitchCountChanged = errors.New("tv: the filter keeps a different number of channels than the switch was asked for")

// fieldCollectionIDs is the field a write's collection list is refused at.
const fieldCollectionIDs = "collection_ids"

// fieldProfiles is the field a collection's profile list is refused at.
const fieldProfiles = "profiles"

// FieldError says which authored field the store refuses and why. Field is
// the field's name as the admin routes spell it; Detail names no value.
type FieldError struct {
	Field  string
	Detail string
}

func (e *FieldError) Error() string        { return "tv: " + e.Field + " " + e.Detail }
func (e *FieldError) Is(target error) bool { return target == ErrInvalidInput }

// BatchError says which edit of a batch failed. The batch wrote nothing.
type BatchError struct {
	Index int
	Err   error
}

func (e *BatchError) Error() string { return fmt.Sprintf("tv: edit %d: %v", e.Index, e.Err) }
func (e *BatchError) Unwrap() error { return e.Err }

// AdminChannel is a channel with the rule that schedules it, nil when it has
// none yet. The channel's revision covers both: a rule write bumps it. The
// other members are read with the channel and covered by no revision.
type AdminChannel struct {
	Channel
	Rule *Rule
	// HorizonAt is the end of the channel's last stored slot: how far ahead
	// its timeline reaches. Nil when it has no slot.
	HorizonAt *time.Time
	// CollectionIDs are the collections that list the channel, in id order.
	CollectionIDs []string
	// LogoURL is where the channel's logo can be fetched now, empty when it
	// has none. The store leaves it empty, as VisibleChannel.LogoURL.
	LogoURL string
	// OnScreenLogoURL is where the image uploaded to show over the picture
	// can be fetched now, empty when the logo shows; filled in with LogoURL.
	OnScreenLogoURL string
	// SharesNumber reports a channel no switch keeps out of a lineup whose
	// number another such channel has too. Set by AdminChannels.List only.
	SharesNumber bool
	// Live is where a live channel comes from; nil for a scheduled one.
	Live *LiveOrigin
	// SourceLogoURL is where the logo a live channel's source names can be
	// fetched now, whether or not an uploaded logo stands in for it; empty
	// when the source names none or the logo part is not in the build. The
	// store leaves it empty.
	SourceLogoURL string
}

// LiveOrigin is what an administrator sees of a live channel's source: the
// source, whether it is on and how it numbers, and what it last called and
// numbered the channel, beside which of the channel's own name and number
// an administrator set (UpdateChannel). A source gives no callsign or
// color: a live channel has those only as an administrator set them.
type LiveOrigin struct {
	SourceName    string
	SourceEnabled bool
	// NumberMode is the source's livetv.NumberMode, which this package
	// cannot import.
	NumberMode string
	// Name and Number are what the source last said (source_name,
	// source_number).
	Name, Number                     string
	NameOverridden, NumberOverridden bool
}

// ProfileRef names one profile of one account.
type ProfileRef struct {
	UserID    int
	ProfileID string
}

// GrantedProfile is a profile a collection is granted to, with the names an
// administrator knows it by.
type GrantedProfile struct {
	ProfileRef
	// UserName is the owning account's sign-in name, empty when it has none.
	UserName string
	// ProfileName is the profile's display name.
	ProfileName string
	// IsChild reports a child profile, which sees only what it is granted.
	IsChild bool
}

// What an administrator is told of a source group a collection keeps in sync.
const (
	FollowFollowing     = "following"
	FollowGroupMissing  = "group_missing"
	FollowSourceMissing = "source_missing"
)

// AdminCollection is a collection with its channels in position order. The
// collection's revision covers its channel list, and not how many profiles
// it is granted to.
type AdminCollection struct {
	Collection
	// ChannelIDs are the collection's own channels in its order. Those of
	// the groups it keeps in sync are read a page at a time from the source
	// (a large group would make megabytes of ids). Empty in a summary.
	ChannelIDs []string
	// ChannelCount counts every channel the collection holds.
	ChannelCount int
	// SyncedGroups say how each of Groups stands, in its order.
	SyncedGroups []AdminCollectionGroup
	// LeftOut are the channels left out of the groups. Empty in a summary.
	LeftOut []string
	// GrantedProfileCount counts the profiles the collection is granted to
	// (CollectionProfiles).
	GrantedProfileCount int
}

// AdminCollectionGroup is a group a collection keeps in sync. State is
// FollowFollowing, FollowGroupMissing (the source lists no channel in it
// now) or FollowSourceMissing (the source is deleted). Channels counts what
// it gives the collection, LeftOut its channels left out of it.
type AdminCollectionGroup struct {
	CollectionGroup
	State    string `json:"state"`
	Channels int    `json:"channels"`
	LeftOut  int    `json:"left_out"`
}

// CollectionPageKey is the place a page of collections ended.
type CollectionPageKey struct {
	SortOrder int       `json:"s"`
	CreatedAt time.Time `json:"c"`
	ID        string    `json:"i"`
}

// authoredText checks one line of authored text: trimmed, no control
// character, at most limit characters, and not empty unless optional.
func authoredText(field, value string, limit int, optional bool) error {
	switch {
	case value == "" && optional:
		return nil
	case value == "":
		return &FieldError{Field: field, Detail: "must not be empty"}
	case !utf8.ValidString(value) || strings.TrimSpace(value) != value || strings.ContainsFunc(value, unicode.IsControl):
		return &FieldError{Field: field, Detail: "must be trimmed text without control characters"}
	case utf8.RuneCountInString(value) > limit:
		return &FieldError{Field: field, Detail: fmt.Sprintf("must be at most %d characters", limit)}
	}
	return nil
}

// channelNumberForm is a number a viewer can enter on a remote control.
var channelNumberForm = regexp.MustCompile(`^[0-9]+([.-][0-9]+)?$`)

// ValidateChannelNumber checks a number an administrator gives a channel,
// empty for none. ValidateChannel does not: a channel may have other text
// from its source or from before this rule, and keeps it through an edit that
// leaves its number alone.
func ValidateChannelNumber(number string) error {
	if number != "" && !channelNumberForm.MatchString(number) {
		return &FieldError{Field: "number", Detail: "must be a channel number such as 5, 5.1 or 5-2"}
	}
	return nil
}

// ValidateChannel checks the fields an administrator authors on a channel,
// its number only as text (ValidateChannelNumber).
func ValidateChannel(c Channel) error {
	if len(c.Tags) > MaxChannelTags {
		return &FieldError{Field: "tags", Detail: fmt.Sprintf("must have at most %d entries", MaxChannelTags)}
	}
	for i, tag := range c.Tags {
		if err := authoredText("tags", tag, MaxChannelTagLen, false); err != nil {
			return err
		}
		if slices.Contains(c.Tags[:i], tag) {
			return &FieldError{Field: "tags", Detail: "must be distinct"}
		}
	}
	return errors.Join(
		authoredText("name", c.Name, MaxChannelNameLen, false),
		authoredText("number", c.Number, MaxChannelNumberLen, true),
		authoredText("callsign", c.Callsign, MaxChannelCallsignLen, true),
		authoredText("content_rating", c.ContentRating, MaxChannelRatingLen, true),
		validateChannelColor(c.Color),
		validateGuideMinSeconds(c.GuideMinSeconds),
		validateProgramKind(c.ProgramKind),
		validateOnScreenLogo(c.OnScreenLogo),
	)
}

func validateProgramKind(kind programkind.Kind) error {
	if kind == "" || slices.Contains(programkind.Choices, kind) {
		return nil
	}
	return &FieldError{Field: "program_kind", Detail: fmt.Sprintf("must be one of %v", programkind.Choices)}
}

func validateGuideMinSeconds(seconds int) error {
	if seconds < 0 || seconds > MaxGuideMinSeconds {
		return &FieldError{Field: "guide_min_duration_seconds", Detail: fmt.Sprintf("must be between 0 and %d", MaxGuideMinSeconds)}
	}
	return nil
}

// ChannelColors are the colors a channel can carry, in the order an editor
// offers them. A color is a name, not a value: each client draws it from its
// own theme, so one name reads well on a dark and on a light background and
// on a television, and an administrator cannot pick a color that vanishes
// against either. docs/tv-api.md lists the reference value of each for the
// dark theme. A name is never removed or renamed: channels store it.
var ChannelColors = []string{
	"red", "orange", "amber", "green", "teal", "cyan", "blue", "indigo", "purple", "pink", "slate",
}

func validateChannelColor(color string) error {
	if color == "" || slices.Contains(ChannelColors, color) {
		return nil
	}
	return &FieldError{Field: "color", Detail: "must be one of " + strings.Join(ChannelColors, ", ")}
}

// ValidateCollection checks the fields an administrator authors on a
// collection.
func ValidateCollection(c Collection) error {
	if err := authoredText("name", c.Name, MaxCollectionNameLen, false); err != nil {
		return err
	}
	if c.SortOrder < -MaxSortOrder || c.SortOrder > MaxSortOrder {
		return &FieldError{Field: "sort_order", Detail: fmt.Sprintf("must be between %d and %d", -MaxSortOrder, MaxSortOrder)}
	}
	// An administrator makes a collection with at most one group, as follows.
	for _, group := range c.Groups {
		if err := validateGroup(group, "follows.group"); err != nil {
			return err
		}
	}
	switch channelOrder(c.ChannelOrder) {
	case ChannelOrderManual, ChannelOrderNumber, ChannelOrderName:
		return nil
	}
	return &FieldError{Field: "channel_order", Detail: "must be manual, number or name"}
}

// MaxFollowGroupBytes bounds the group text a collection follows, as a
// source's group text is bounded.
const MaxFollowGroupBytes = 1000

// ValidateRule checks a rule's ordering, seed and anchor. Its selector is
// checked by ParseSelector and CheckSelectorReferences.
func ValidateRule(rule Rule) error {
	if !slices.Contains(RuleOrderings, rule.Ordering) {
		return &FieldError{Field: fieldOrdering, Detail: "must be shuffle, shuffle_shows, oldest_first, newest_first, added or collection_order"}
	}
	if rule.Seed < 0 || rule.Seed > MaxRuleSeed {
		return &FieldError{Field: "seed", Detail: fmt.Sprintf("must be between 0 and %d", MaxRuleSeed)}
	}
	if year := rule.AnchorAt.UTC().Year(); year < 1970 || year > 9999 {
		return &FieldError{Field: "anchor_at", Detail: "must be between 1970 and 9999"}
	}
	return nil
}

// CheckContentReferences refuses content that names a library, series or
// library collection the catalog does not have, or a collection a channel
// cannot take titles from, and an ordering the content cannot be played in,
// with a *FieldError naming the member. A rule value is free text and is not
// checked: one no title has selects nothing.
func (r *Repository) CheckContentReferences(ctx context.Context, content Content, ordering RuleOrdering) error {
	if ids := content.LibraryIDs(); len(ids) > 0 {
		known, err := queryAll(ctx, r.db, pgx.RowTo[int], `SELECT id FROM media_folders WHERE id = ANY ($1)`, ids)
		if err != nil {
			return err
		}
		if len(known) != len(ids) {
			return &FieldError{Field: fieldFilterLibraries, Detail: "names a library that does not exist"}
		}
	}
	if ids := content.Sources.SeriesIDs; len(ids) > 0 {
		known, err := queryAll(ctx, r.db, pgx.RowTo[string], `SELECT content_id FROM media_items WHERE content_id = ANY ($1) AND type = 'series'`, ids)
		if err != nil {
			return err
		}
		if len(known) != len(ids) {
			return &FieldError{Field: "sources.series_ids", Detail: "names a series the catalog does not have"}
		}
	}
	type collection struct {
		ID, Type   string
		Definition []byte
	}
	var collections []collection
	if ids := content.Sources.LibraryCollectionIDs; len(ids) > 0 {
		var err error
		collections, err = queryAll(ctx, r.db, pgx.RowToStructByPos[collection], `
			SELECT id, lower(btrim(collection_type)), COALESCE(query_definition::text, '{}')
			FROM library_collections WHERE id = ANY ($1)`, ids)
		if err != nil {
			return err
		}
		if len(collections) != len(ids) {
			return &FieldError{Field: fieldSourceCollections, Detail: "names a library collection that does not exist"}
		}
	}
	for _, c := range collections {
		if c.Type != "smart" {
			continue
		}
		var definition catalog.QueryDefinition
		_ = json.Unmarshal(c.Definition, &definition) // one that does not read is refused at the build
		switch definition = definition.Normalize(); {
		case !slices.Contains([]string{"", ScopeMovies, ScopeEpisodes, ScopeBoth}, definition.MediaScope):
			// Episodes, or audiobooks, books and the like: nothing a
			// channel takes from a collection.
			return &FieldError{Field: fieldSourceCollections, Detail: "names a smart collection of " + definition.MediaScope + " items; a channel takes movies and series from a collection"}
		case definition.IsPersonalized():
			return &FieldError{Field: fieldSourceCollections, Detail: "names a smart collection that is different for each viewer, and a channel plays the same for everyone"}
		}
	}
	if ordering == RuleOrderingCollection {
		if _, ok := content.ListOrderCollection(); !ok {
			return &FieldError{Field: fieldOrdering, Detail: "collection_order needs exactly one library collection as the only source"}
		}
		if collections[0].Type == "smart" {
			return &FieldError{Field: fieldOrdering, Detail: "collection_order needs a collection with an order of its own; a smart collection has none"}
		}
	}
	return nil
}

// CheckSelectorReferences refuses a selector that names a library, series or
// library collection the catalog does not have, with a *FieldError naming the
// selector field. A genre is free text and is not checked: one no title has
// selects nothing.
func (r *Repository) CheckSelectorReferences(ctx context.Context, s Selector) error {
	if len(s.LibraryIDs) > 0 {
		known, err := queryAll(ctx, r.db, pgx.RowTo[int], `SELECT id FROM media_folders WHERE id = ANY ($1)`, s.LibraryIDs)
		if err != nil {
			return err
		}
		if len(known) != len(s.LibraryIDs) {
			return &FieldError{Field: "selector.library_ids", Detail: "names a library that does not exist"}
		}
	}
	for _, ref := range []struct{ field, id, query string }{
		{"selector.series_id", s.SeriesID, `SELECT EXISTS (SELECT 1 FROM media_items WHERE content_id = $1 AND type = 'series')`},
		{"selector.library_collection_id", s.LibraryCollectionID, `SELECT EXISTS (SELECT 1 FROM library_collections WHERE id = $1)`},
	} {
		if ref.id == "" {
			continue
		}
		exists, err := queryOne(ctx, r.db, pgx.RowTo[bool], ref.query, ref.id)
		if err != nil {
			return err
		}
		if !exists {
			return &FieldError{Field: ref.field, Detail: "names nothing in the catalog"}
		}
	}
	return nil
}

// CreateScheduledChannel adds a channel to the built-in scheduled source,
// unless the server already holds MaxScheduledChannels of them
// (ErrLimitReached). A creation holds the source's row until it commits, and
// counts only once it has the row, so the limit holds under concurrent
// requests.
func (r *Repository) CreateScheduledChannel(ctx context.Context, in Channel) (Channel, error) {
	var out Channel
	err := r.inTx(ctx, func(tx *Repository) error {
		// The lock is a statement of its own. A statement sees the rows that
		// were committed when it began, so a count in the statement that
		// waits for the lock would leave out the channel the lock's last
		// holder added.
		if err := tx.LockScheduledChannels(ctx); err != nil {
			return err
		}
		count, err := tx.CountScheduledChannels(ctx)
		if err != nil {
			return err
		}
		if count >= MaxScheduledChannels {
			return ErrLimitReached
		}
		in.SourceID, in.SourceChannelID, in.Present = ScheduledSourceID, "", true
		out, err = tx.CreateChannel(ctx, in)
		return err
	})
	return out, err
}

// CreateCollectionWithinLimit adds a collection unless the server already
// holds MaxCollections (ErrLimitReached).
func (r *Repository) CreateCollectionWithinLimit(ctx context.Context, in Collection) (Collection, error) {
	var out Collection
	err := r.inTx(ctx, func(tx *Repository) error {
		// One creation at a time, so two cannot both see the last free place.
		if err := exec(ctx, tx.db, `SELECT pg_advisory_xact_lock(hashtextextended('tv_collections:create', 0))`); err != nil {
			return err
		}
		count, err := queryOne(ctx, tx.db, pgx.RowTo[int], `SELECT count(*)::int FROM tv_collections`)
		if err != nil {
			return err
		}
		if count >= MaxCollections {
			return ErrLimitReached
		}
		for _, group := range in.Groups {
			if err := tx.checkLiveSource(ctx, group.SourceID, "follows.source_id"); err != nil {
				return err
			}
		}
		out, err = tx.CreateCollection(ctx, in)
		return err
	})
	return out, err
}

// CreateCollectionFromGroupWithinLimit is CreateCollectionWithinLimit for an
// ordinary collection that starts with the switched-on, present channels of
// a live source's group, in the order the collection shows them: a one-off
// copy, which the source's later changes do not touch. It takes the source
// and the group's channels before it makes the collection
// (lockGroupChannels).
func (r *Repository) CreateCollectionFromGroupWithinLimit(ctx context.Context, in Collection, sourceID, group string) (Collection, error) {
	var out Collection
	err := r.inTx(ctx, func(tx *Repository) error {
		channels, found, err := tx.lockGroupChannels(ctx, sourceID, group)
		if err != nil {
			return err
		}
		if !found {
			return &FieldError{Field: "from_group.source_id", Detail: "is not a live source"}
		}
		if len(channels) > MaxCollectionChannels {
			return &FieldError{Field: "from_group", Detail: fmt.Sprintf(
				"the group has more than %d switched-on channels, more than a copy holds: link the collection to it instead", MaxCollectionChannels)}
		}
		if out, err = tx.CreateCollectionWithinLimit(ctx, in); err != nil {
			return err
		}
		return tx.holdInViewerOrder(ctx, out.ID, out.ChannelOrder, nil, channels)
	})
	return out, err
}

// checkLiveSource answers a *FieldError on field unless id is a live source.
func (r *Repository) checkLiveSource(ctx context.Context, id, field string) error {
	live, err := queryOne(ctx, r.db, pgx.RowTo[bool], `
		SELECT EXISTS (SELECT 1 FROM tv_sources WHERE id = $1 AND kind <> 'scheduled')`, id)
	if err != nil {
		return err
	}
	if !live {
		return &FieldError{Field: field, Detail: "is not a live source"}
	}
	return nil
}

// DeleteChannel removes the channel if it still has revision, and with it its
// rule, its slots, its place in every collection and every profile's
// favorite mark for it. Each collection that listed it, or left it out, gets
// a new revision: a collection's revision covers both lists. All or nothing.
func (r *Repository) DeleteChannel(ctx context.Context, id string, revision int64) error {
	return r.inTx(ctx, func(tx *Repository) error {
		// A build of the channel's timeline holds its slots and then needs
		// the channel; the delete holds the channel and then needs its
		// slots. Taking the build's own lock first makes them take turns.
		if err := tx.lockSchedule(ctx, id); err != nil {
			return err
		}
		// The channel, then the collections that list it, in id order: the
		// order a replacement of a collection's channels takes them in, so
		// the two cannot deadlock, nor can two deletes that share
		// collections. Once the channel is held nothing can list it anew, so
		// the collections read next are all there will be.
		_, err := queryOne(ctx, tx.db, pgx.RowTo[string],
			`SELECT id FROM tv_channels WHERE id = $1 AND revision = $2 FOR UPDATE`, id, revision)
		if err = tx.staleOrMissing(ctx, err, channelExists, id); err != nil {
			return err
		}
		if err := exec(ctx, tx.db, `
			WITH listing AS (
				SELECT c.id FROM tv_collections c
				WHERE c.id IN (SELECT collection_id FROM tv_collection_channels WHERE channel_id = $1
					UNION ALL SELECT collection_id FROM tv_collection_left_out WHERE channel_id = $1)
				ORDER BY c.id FOR UPDATE OF c
			)
			UPDATE tv_collections SET revision = revision + 1, updated_at = now()
			WHERE id IN (SELECT id FROM listing)`, id); err != nil {
			return err
		}
		return exec(ctx, tx.db, `DELETE FROM tv_channels WHERE id = $1`, id)
	})
}

// DeleteChannels removes the channels ids that there are, whatever their
// revision, as DeleteChannel removes one, and answers those that had a logo
// of their own. The locks are DeleteChannel's, each kind in id order. Once the
// channels are held, keep says which of them are still to go; gone are those.
// All or nothing.
func (r *Repository) DeleteChannels(ctx context.Context, ids []string, keep func(tx *Repository, held []string) ([]string, error)) (gone, withLogo []string, err error) {
	err = r.inTx(ctx, func(tx *Repository) error {
		if err := exec(ctx, tx.db, `
			SELECT pg_advisory_xact_lock(hashtextextended('tv-schedule:' || id, 0))
			FROM (SELECT unnest($1::text[]) AS id ORDER BY 1) held`, ids); err != nil {
			return err
		}
		if err := exec(ctx, tx.db, `SELECT 1 FROM tv_channels WHERE id = ANY($1) ORDER BY id FOR UPDATE`, ids); err != nil {
			return err
		}
		var err error
		if gone, err = keep(tx, ids); err != nil || len(gone) == 0 {
			return err
		}
		if err := exec(ctx, tx.db, `
			WITH listing AS (
				SELECT c.id FROM tv_collections c
				WHERE c.id IN (SELECT collection_id FROM tv_collection_channels WHERE channel_id = ANY($1)
					UNION ALL SELECT collection_id FROM tv_collection_left_out WHERE channel_id = ANY($1))
				ORDER BY c.id FOR UPDATE OF c
			)
			UPDATE tv_collections SET revision = revision + 1, updated_at = now()
			WHERE id IN (SELECT id FROM listing)`, gone); err != nil {
			return err
		}
		withLogo, err = queryAll(ctx, tx.db, pgx.RowTo[string], `
			WITH gone AS (DELETE FROM tv_channels WHERE id = ANY($1) RETURNING id, artwork_ref, on_screen_logo_ref)
			SELECT id FROM gone WHERE artwork_ref <> '' OR on_screen_logo_ref <> ''`, gone)
		return err
	})
	if err != nil {
		return nil, nil, err
	}
	return gone, withLogo, nil
}

// SetChannelArtwork makes ref the channel's logo, or clears it when ref is
// empty, if the channel still has revision, and bumps the revision: the logo
// is part of what the channel's validator covers.
func (r *Repository) SetChannelArtwork(ctx context.Context, id string, revision int64, ref string) (Channel, error) {
	return r.setChannelImage(ctx, "artwork_ref", id, revision, ref)
}

// SetChannelOnScreenLogo does as SetChannelArtwork for the image shown over
// the picture.
func (r *Repository) SetChannelOnScreenLogo(ctx context.Context, id string, revision int64, ref string) (Channel, error) {
	return r.setChannelImage(ctx, "on_screen_logo_ref", id, revision, ref)
}

func (r *Repository) setChannelImage(ctx context.Context, column, id string, revision int64, ref string) (Channel, error) {
	out, err := queryOne(ctx, r.db, scanChannel, `
		UPDATE tv_channels SET `+column+` = $3, revision = revision + 1, updated_at = now()
		WHERE id = $1 AND revision = $2
		RETURNING `+channelColumns, id, revision, ref)
	return out, r.staleOrMissing(ctx, err, channelExists, id)
}

const channelExists = `SELECT EXISTS (SELECT 1 FROM tv_channels WHERE id = $1)`

// PutRule makes rule the rule of its channel, replacing the one it has, if
// the channel still has channelRevision, and bumps the channel's revision: a
// channel's revision covers its rule, so one validator guards both. The
// rule's own revision counts its writes. All or nothing.
func (r *Repository) PutRule(ctx context.Context, channelRevision int64, rule Rule) (Channel, Rule, error) {
	var (
		channel Channel
		stored  Rule
	)
	err := r.inTx(ctx, func(tx *Repository) error {
		// Serialize the rule replacement with builds, including any
		// still working from the previous rule on another server.
		if err := tx.lockSchedule(ctx, rule.ChannelID); err != nil {
			return err
		}
		var err error
		channel, err = queryOne(ctx, tx.db, scanChannel, `
			UPDATE tv_channels SET revision = revision + 1, updated_at = now()
			WHERE id = $1 AND revision = $2
			RETURNING `+channelColumns, rule.ChannelID, channelRevision)
		if err = tx.staleOrMissing(ctx, err, channelExists, rule.ChannelID); err != nil {
			return err
		}
		// A disabled channel has no program on air to preserve. Discard
		// any earlier draft's timeline even if the next build is delayed.
		if !channel.Enabled {
			if err := exec(ctx, tx.db, `DELETE FROM tv_epg_programs WHERE channel_id = $1 AND origin = 'scheduled'`, channel.ID); err != nil {
				return err
			}
		}
		stored, err = queryOne(ctx, tx.db, scanRule, `
			INSERT INTO tv_virtual_rules (channel_id, selector, ordering, seed, anchor_at)
			VALUES ($1, $2, $3, $4, $5)
			ON CONFLICT (channel_id) DO UPDATE SET selector = EXCLUDED.selector, ordering = EXCLUDED.ordering,
				seed = EXCLUDED.seed, anchor_at = EXCLUDED.anchor_at, revision = tv_virtual_rules.revision + 1,
				built_at = NULL, built_candidates = NULL, continue_from_channel_id = NULL
			RETURNING `+ruleColumns, rule.ChannelID, selectorJSON(rule.Selector), rule.Ordering, rule.Seed, rule.AnchorAt)
		return err
	})
	return channel, stored, err
}

// RuleEdit is what an administrator sets on a channel's rule. A nil Seed or
// AnchorAt keeps the rule's own, and a channel's first rule gets a random
// seed and the time of the write.
type RuleEdit struct {
	// Content is what the channel plays. Nil, the edit is of the shape
	// rules had before, and Selector holds it.
	Content  *Content
	Selector Selector
	Ordering RuleOrdering
	Seed     *int64
	AnchorAt *time.Time
	// ReplaceProgramID, when it is the program on air, ends it for the new
	// rule's first one, and the plays of whoever is watching it, in the name
	// of the administrator ActorID. Any other program plays out.
	ReplaceProgramID string
	ActorID          int
}

// ScheduleWarning is something a write found about a channel's timeline that
// is not an error: the write is stored either way.
type ScheduleWarning string

const (
	// WarningSelectorMatchesNothing means no file in the library matches the
	// selector now, so the channel has nothing on air.
	WarningSelectorMatchesNothing ScheduleWarning = "selector_matches_nothing"
	// WarningScheduleNotBuilt means the channel's timeline was not rebuilt
	// before the write answered: the rebuild failed, ran out of time, or was
	// not started because the server was already rebuilding as many
	// timelines as it does at once. A background run builds it.
	WarningScheduleNotBuilt ScheduleWarning = "schedule_not_built"
	// WarningSelectorTruncated means the selector matches more files than a
	// channel schedules from; the rest are left out.
	WarningSelectorTruncated ScheduleWarning = "selector_truncated"
	// WarningScheduleCapped means the channel's files are so short that its
	// timeline stops at the slot limit, before the window's end. Each later
	// run moves it on.
	WarningScheduleCapped ScheduleWarning = "schedule_capped"
	// WarningOnAirKept means the write asked to replace the program on air
	// and it stays on until it ends: nothing matches the rule to follow it,
	// the timeline was not rebuilt, or the program or the rule is no longer
	// the one the write named.
	WarningOnAirKept ScheduleWarning = "on_air_kept"
)

// ChannelOnAir is what a scheduled channel has on now, nil for nothing, and
// how many are watching it.
type ChannelOnAir struct {
	Program *Program
	Viewers int
}

// ScheduleWarnings are the warnings a finished build gives rise to.
func (r MaterializeResult) ScheduleWarnings() []ScheduleWarning {
	var out []ScheduleWarning
	if r.Candidates == 0 {
		out = append(out, WarningSelectorMatchesNothing)
	}
	if r.Truncated {
		out = append(out, WarningSelectorTruncated)
	}
	if r.Capped {
		out = append(out, WarningScheduleCapped)
	}
	if r.OnAirKept {
		out = append(out, WarningOnAirKept)
	}
	return out
}

// ChannelWrite is a channel after a write, with what the write found about
// its timeline that is not an error.
type ChannelWrite struct {
	AdminChannel
	Warnings []ScheduleWarning
	// NumberInUse reports that the write gave the channel a number another
	// channel has, and NumberUsedBy names those channels. Numbers are
	// labels, not keys, so the write is stored all the same.
	NumberInUse  bool
	NumberUsedBy []ChannelRef
}
