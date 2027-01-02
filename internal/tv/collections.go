package tv

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"math"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/idgen"
)

// ChannelOrder is how a collection orders its channels.
type ChannelOrder string

const (
	// ChannelOrderManual follows the positions ReplaceCollectionChannels wrote.
	ChannelOrderManual ChannelOrder = "manual"
	ChannelOrderNumber ChannelOrder = "number"
	ChannelOrderName   ChannelOrder = "name"
)

// Collection is an administrator's named group of channels, and the unit an
// administrator grants to a profile. Neither Name nor SortOrder is unique.
// Create reads Name, SortOrder, ChannelOrder and DefaultVisible; update
// writes the same four.
type Collection struct {
	ID   string
	Name string
	// SortOrder places the collection among the others; lower comes first.
	SortOrder int
	// ChannelOrder left empty on create is ChannelOrderManual.
	ChannelOrder ChannelOrder
	// DefaultVisible says whether a profile that has made no choice of its
	// own is shown the collection. It grants nothing.
	DefaultVisible bool
	// Groups are the live source groups the collection keeps in sync, in the
	// administrator's order: it also holds each one's switched-on, present
	// channels, as they are at every read (tv_collection_members), except
	// those left out of it.
	Groups    []CollectionGroup
	Revision  int64
	CreatedAt time.Time
	UpdatedAt time.Time
}

// CollectionGroup is a group of a live source that a collection keeps in
// sync. Group is the group's text as the source stores it.
type CollectionGroup struct {
	SourceID string `json:"source_id"`
	Group    string `json:"group"`
}

// Follows reports a collection that keeps a source group in sync.
func (c Collection) Follows() bool { return len(c.Groups) > 0 }

// MaxCollectionGroups bounds the groups one collection keeps in sync.
const MaxCollectionGroups = 100

// ErrCollectionNotLinked refuses to unlink a collection that follows no
// source group.
var ErrCollectionNotLinked = errors.New("tv: the collection follows no source group")

// ErrLinkedGroupTooLarge refuses to unlink a collection that would hold more
// channels of its own than one does (MaxCollectionChannels).
var ErrLinkedGroupTooLarge = fmt.Errorf("tv: the collection holds more than %d switched-on channels, more than it holds as its own, so it stays linked",
	MaxCollectionChannels)

// CollectionFilter narrows ListCollections. The zero value lists none.
type CollectionFilter struct {
	// All lists every collection. Without it only IDs are kept, so a caller
	// that passes on an empty set of granted collections gets none.
	All bool
	// IDs keeps these collections; ignored when All is set.
	IDs []string
}

// CollectionChannel is one channel's place in one collection.
type CollectionChannel struct {
	CollectionID string
	ChannelID    string
	Position     int
	// Waiting is a channel of a playlist group the collection keeps in sync
	// that no administrator has allowed for limited profiles yet.
	Waiting bool
}

// collectionMembersSQL reads tv_collection_members as CollectionChannels.
const collectionMembersSQL = `SELECT m.collection_id, m.channel_id, m.position,
	m.position = 2147483647 AND NOT EXISTS (SELECT FROM tv_collection_allowed a JOIN tv_channels c ON c.id = a.channel_id
		WHERE a.collection_id = m.collection_id AND a.channel_id = m.channel_id AND a.source_group = c.source_group)
	FROM tv_collection_members m`

// collectionGroupsSQL reads a row of tv_collections' groups, for a statement
// that names the table by its own name.
const collectionGroupsSQL = `(SELECT COALESCE(jsonb_agg(jsonb_build_object('source_id', g.source_id, 'group', g.source_group)
	ORDER BY g.position, g.source_id, g.source_group), '[]') FROM tv_collection_groups g WHERE g.collection_id = tv_collections.id)`

const collectionColumns = `id, name, sort_order, channel_order, default_visible, ` + collectionGroupsSQL + `, revision, created_at, updated_at`

func scanCollection(row pgx.CollectableRow) (Collection, error) {
	var c Collection
	err := row.Scan(&c.ID, &c.Name, &c.SortOrder, &c.ChannelOrder, &c.DefaultVisible, &c.Groups,
		&c.Revision, &c.CreatedAt, &c.UpdatedAt)
	return c, err
}

func scanCollectionChannel(row pgx.CollectableRow) (CollectionChannel, error) {
	var c CollectionChannel
	err := row.Scan(&c.CollectionID, &c.ChannelID, &c.Position, &c.Waiting)
	return c, err
}

func (r *Repository) CreateCollection(ctx context.Context, in Collection) (Collection, error) {
	id, err := idgen.NextID()
	if err != nil {
		return Collection{}, err
	}
	out, err := queryOne(ctx, r.db, scanCollection, `
		INSERT INTO tv_collections (id, name, sort_order, channel_order, default_visible)
		VALUES ($1, $2, $3, $4, $5)
		RETURNING `+collectionColumns, id, in.Name, in.SortOrder, channelOrder(in.ChannelOrder), in.DefaultVisible)
	if err != nil || len(in.Groups) == 0 {
		return out, err
	}
	out.Groups = in.Groups
	return out, r.insertCollectionGroups(ctx, id, in.Groups)
}

func (r *Repository) insertCollectionGroups(ctx context.Context, collectionID string, groups []CollectionGroup) error {
	sources, names := make([]string, len(groups)), make([]string, len(groups))
	for i, group := range groups {
		sources[i], names[i] = group.SourceID, group.Group
	}
	return exec(ctx, r.db, `
		INSERT INTO tv_collection_groups (collection_id, source_id, source_group, position)
		SELECT $1, g.source_id, g.source_group, g.place - 1
		FROM unnest($2::text[], $3::text[]) WITH ORDINALITY AS g (source_id, source_group, place)`, collectionID, sources, names)
}

// CollectionContents is everything a collection holds: channels of its own
// in the administrator's order, the groups it keeps in sync, and the
// channels left out of those groups.
type CollectionContents struct {
	ChannelIDs []string
	Groups     []CollectionGroup
	LeftOut    []string
}

// ReplaceCollectionContents makes contents what the collection holds, if it
// still has revision, and bumps the revision. It is all or nothing: a
// channel or a newly named source that does not exist, or one named twice,
// answers a *FieldError. A group the collection keeps already may have lost
// its source. A channel both its own and left out is its own.
func (r *Repository) ReplaceCollectionContents(ctx context.Context, collectionID string, revision int64, contents CollectionContents) (Collection, error) {
	if err := validateContents(contents); err != nil {
		return Collection{}, err
	}
	own := idSet(contents.ChannelIDs)
	leftOut := slices.DeleteFunc(slices.Clone(contents.LeftOut), func(id string) bool { _, ok := own[id]; return ok })
	var out Collection
	err := r.inTx(ctx, func(tx *Repository) error {
		current, err := queryOne(ctx, tx.db, scanCollection, `
			SELECT `+collectionColumns+` FROM tv_collections WHERE id = $1 AND revision = $2`, collectionID, revision)
		if err = tx.staleOrMissing(ctx, err, collectionExists, collectionID); err != nil {
			return err
		}
		for i, group := range contents.Groups {
			if slices.Contains(current.Groups, group) {
				continue
			}
			if err := tx.checkLiveSource(ctx, group.SourceID, fmt.Sprintf("groups[%d].source_id", i)); err != nil {
				return err
			}
			// A name the source does not use now could come to mean anything.
			known, err := queryOne(ctx, tx.db, pgx.RowTo[bool], `
				SELECT EXISTS (SELECT 1 FROM tv_channels WHERE source_id = $1 AND source_group COLLATE "C" = $2)`, group.SourceID, group.Group)
			if err != nil {
				return err
			}
			if !known {
				return &FieldError{Field: fmt.Sprintf("groups[%d].group", i), Detail: "is not a group of the source"}
			}
		}
		// Channels before the collection (see ReplaceCollectionChannels), and
		// both lists at once: in id order over all of them, as a delete of
		// several takes them.
		held, err := queryAll(ctx, tx.db, pgx.RowTo[string], `
			SELECT id FROM tv_channels WHERE id = ANY ($1) ORDER BY id FOR KEY SHARE`, textArray(slices.Concat(contents.ChannelIDs, leftOut)))
		if err != nil {
			return err
		}
		present := idSet(held)
		for field, ids := range map[string][]string{"channel_ids": contents.ChannelIDs, "left_out_channel_ids": leftOut} {
			if slices.ContainsFunc(ids, func(id string) bool { _, ok := present[id]; return !ok }) {
				return &FieldError{Field: field, Detail: "names a channel that does not exist"}
			}
		}
		_, err = queryOne(ctx, tx.db, pgx.RowTo[string], `
			UPDATE tv_collections SET revision = revision + 1, updated_at = now()
			WHERE id = $1 AND revision = $2 RETURNING id`, collectionID, revision)
		if err = tx.staleOrMissing(ctx, err, collectionExists, collectionID); err != nil {
			return err
		}
		for _, table := range []string{"tv_collection_channels", "tv_collection_groups", "tv_collection_left_out"} {
			if err := exec(ctx, tx.db, `DELETE FROM `+table+` WHERE collection_id = $1`, collectionID); err != nil {
				return err
			}
		}
		if err := tx.insertCollectionChannels(ctx, collectionID, contents.ChannelIDs); err != nil {
			return err
		}
		if err := tx.insertCollectionGroups(ctx, collectionID, contents.Groups); err != nil {
			return err
		}
		if err := exec(ctx, tx.db, `
			INSERT INTO tv_collection_left_out (collection_id, channel_id) SELECT $1, unnest($2::text[])`, collectionID, textArray(leftOut)); err != nil {
			return err
		}
		out, err = queryOne(ctx, tx.db, scanCollection, `SELECT `+collectionColumns+` FROM tv_collections WHERE id = $1`, collectionID)
		return err
	})
	if err != nil {
		return Collection{}, err
	}
	return out, nil
}

func validateContents(contents CollectionContents) error {
	for _, list := range []struct {
		field string
		ids   []string
	}{{"channel_ids", contents.ChannelIDs}, {"left_out_channel_ids", contents.LeftOut}} {
		if len(list.ids) > MaxCollectionChannels {
			return &FieldError{Field: list.field, Detail: fmt.Sprintf("must have at most %d entries", MaxCollectionChannels)}
		}
		seen := make(map[string]struct{}, len(list.ids))
		for i, id := range list.ids {
			if _, dup := seen[id]; dup {
				return &FieldError{Field: fmt.Sprintf("%s[%d]", list.field, i), Detail: "is listed twice"}
			}
			seen[id] = struct{}{}
		}
	}
	return validateGroups(contents.Groups)
}

func validateGroups(groups []CollectionGroup) error {
	if len(groups) > MaxCollectionGroups {
		return &FieldError{Field: "groups", Detail: fmt.Sprintf("must have at most %d entries", MaxCollectionGroups)}
	}
	for i, group := range groups {
		if err := validateGroup(group, fmt.Sprintf("groups[%d].group", i)); err != nil {
			return err
		}
		if slices.Contains(groups[:i], group) {
			return &FieldError{Field: fmt.Sprintf("groups[%d]", i), Detail: "is listed twice"}
		}
	}
	return nil
}

func validateGroup(group CollectionGroup, field string) error {
	if group.SourceID == "" || group.Group == "" || len(group.Group) > MaxFollowGroupBytes {
		return &FieldError{Field: field, Detail: fmt.Sprintf("names a group of a live source, at most %d bytes", MaxFollowGroupBytes)}
	}
	return nil
}

func (r *Repository) insertCollectionChannels(ctx context.Context, collectionID string, channelIDs []string) error {
	return exec(ctx, r.db, `
		INSERT INTO tv_collection_channels (collection_id, channel_id, position)
		SELECT $1, t.channel_id, t.ord - 1
		FROM unnest($2::text[]) WITH ORDINALITY AS t (channel_id, ord)`, collectionID, textArray(channelIDs))
}

// UnfollowCollection ends every sync of a collection, if it still has
// revision: the channels it holds now are its own, in the order it shows
// them. A collection that keeps nothing in sync answers
// ErrCollectionNotLinked, one that holds too many ErrLinkedGroupTooLarge. It
// takes the sources, then every channel the collection holds, then the
// collection: the order every writer of a source's channels takes them in.
// With the sources held no group gains a channel meanwhile.
func (r *Repository) UnfollowCollection(ctx context.Context, collectionID string, revision int64) (Collection, error) {
	var out Collection
	err := r.inTx(ctx, func(tx *Repository) error {
		current, err := queryOne(ctx, tx.db, scanCollection, `
			SELECT `+collectionColumns+` FROM tv_collections WHERE id = $1 AND revision = $2`, collectionID, revision)
		if err = tx.staleOrMissing(ctx, err, collectionExists, collectionID); err != nil {
			return err
		}
		if !current.Follows() {
			return ErrCollectionNotLinked
		}
		sources := make([]string, len(current.Groups))
		for i, group := range current.Groups {
			sources[i] = group.SourceID
		}
		if err := exec(ctx, tx.db, `SELECT 1 FROM tv_sources WHERE id = ANY ($1) ORDER BY id FOR SHARE`, sources); err != nil {
			return err
		}
		if err := exec(ctx, tx.db, `
			SELECT 1 FROM tv_channels WHERE id IN (SELECT channel_id FROM tv_collection_members WHERE collection_id = $1)
			ORDER BY id LIMIT $2 FOR KEY SHARE`, collectionID, MaxCollectionChannels+1); err != nil {
			return err
		}
		// Taken now, at the revision read: a write meanwhile is a stale one.
		_, err = queryOne(ctx, tx.db, pgx.RowTo[string], `
			SELECT id FROM tv_collections WHERE id = $1 AND revision = $2 FOR UPDATE`, collectionID, revision)
		if err = tx.staleOrMissing(ctx, err, collectionExists, collectionID); err != nil {
			return err
		}
		own, synced, err := tx.collectionChannels(ctx, collectionID)
		if err != nil {
			return err
		}
		if len(own)+len(synced) > MaxCollectionChannels {
			return ErrLinkedGroupTooLarge
		}
		for _, table := range []string{"tv_collection_channels", "tv_collection_groups", "tv_collection_left_out"} {
			if err := exec(ctx, tx.db, `DELETE FROM `+table+` WHERE collection_id = $1`, collectionID); err != nil {
				return err
			}
		}
		if err := tx.holdInViewerOrder(ctx, collectionID, current.ChannelOrder, own, synced); err != nil {
			return err
		}
		out, err = queryOne(ctx, tx.db, scanCollection, `
			UPDATE tv_collections SET revision = revision + 1, updated_at = now()
			WHERE id = $1
			RETURNING `+collectionColumns, collectionID)
		return err
	})
	if err != nil {
		return Collection{}, err
	}
	return out, nil
}

// syncedPosition is the position tv_collection_members gives a channel that
// comes from a group: after every channel of the collection's own.
const syncedPosition = math.MaxInt32

// collectionChannels is a collection's channels as it holds them now: its
// own in position order, and those its groups give it.
func (r *Repository) collectionChannels(ctx context.Context, collectionID string) (own, synced []Channel, err error) {
	type member struct {
		Channel  Channel
		Position int
	}
	members, err := queryAll(ctx, r.db, func(row pgx.CollectableRow) (member, error) {
		var m member
		err := row.Scan(&m.Channel.ID, &m.Channel.Number, &m.Channel.Name, &m.Position)
		return m, err
	}, `
		SELECT ch.id, ch.number, ch.name, m.position
		FROM tv_collection_members m JOIN tv_channels ch ON ch.id = m.channel_id
		WHERE m.collection_id = $1 ORDER BY m.position, ch.id`, collectionID)
	for _, m := range members {
		if m.Position == syncedPosition {
			synced = append(synced, m.Channel)
		} else {
			own = append(own, m.Channel)
		}
	}
	return own, synced, err
}

// lockGroupChannels takes a live source's row, shared, then the
// switched-on, present channels of one of its groups, in id order, for a
// collection to hold as its own: a refresh, a switch or a delete of the
// source or of one of those channels waits for the caller's transaction, as
// every writer of a source's channels takes them in that order. It reads at
// most MaxCollectionChannels+1 of their id, number and name, enough to know
// the group is too large; found is false when there is no such source.
func (r *Repository) lockGroupChannels(ctx context.Context, sourceID, group string) (channels []Channel, found bool, err error) {
	sources, err := queryAll(ctx, r.db, pgx.RowTo[string], `
		SELECT id FROM tv_sources WHERE id = $1 AND kind <> 'scheduled' FOR SHARE`, sourceID)
	if err != nil || len(sources) == 0 {
		return nil, false, err
	}
	channels, err = queryAll(ctx, r.db, func(row pgx.CollectableRow) (Channel, error) {
		var c Channel
		err := row.Scan(&c.ID, &c.Number, &c.Name)
		return c, err
	}, `
		SELECT id, number, name FROM tv_channels
		WHERE source_id = $1 AND source_group COLLATE "C" = $2 AND enabled AND present
		ORDER BY id LIMIT $3 FOR KEY SHARE`, sourceID, group, MaxCollectionChannels+1)
	return channels, true, err
}

// holdInViewerOrder stores a collection's channels as its own, at the
// positions viewers see them in under order, as a lineup base orders a
// collection: by number or by name; or, in manual order, its own as they
// stand and then the synced ones by number.
func (r *Repository) holdInViewerOrder(ctx context.Context, collectionID string, order ChannelOrder, own, synced []Channel) error {
	byNumber := func(a, b Channel) int { return compareKeys(keyOf(a, 0), keyOf(b, 0)) }
	slices.SortFunc(synced, byNumber)
	channels := slices.Concat(own, synced)
	switch order {
	case ChannelOrderName:
		slices.SortFunc(channels, func(a, b Channel) int { return cmp.Or(compareNames(a, b), cmp.Compare(a.ID, b.ID)) })
	case ChannelOrderNumber:
		slices.SortFunc(channels, byNumber)
	}
	ids := make([]string, len(channels))
	for i := range channels {
		ids[i] = channels[i].ID
	}
	return r.insertCollectionChannels(ctx, collectionID, ids)
}

// ListCollections returns the collections filter keeps, by sort order, then
// oldest first.
func (r *Repository) ListCollections(ctx context.Context, filter CollectionFilter) ([]Collection, error) {
	return queryAll(ctx, r.db, scanCollection, `
		SELECT `+collectionColumns+` FROM tv_collections
		WHERE ($2 OR id = ANY ($1))
		ORDER BY sort_order, created_at, id`, textArray(filter.IDs), filter.All)
}

// UpdateCollection writes in's editable fields if the collection still has
// in.Revision. It does not change the collection's channels.
func (r *Repository) UpdateCollection(ctx context.Context, in Collection) (Collection, error) {
	out, err := queryOne(ctx, r.db, scanCollection, `
		UPDATE tv_collections SET name = $3, sort_order = $4, channel_order = $5, default_visible = $6,
			revision = revision + 1, updated_at = now()
		WHERE id = $1 AND revision = $2
		RETURNING `+collectionColumns, in.ID, in.Revision, in.Name, in.SortOrder, channelOrder(in.ChannelOrder), in.DefaultVisible)
	if err = r.staleOrMissing(ctx, err, collectionExists, in.ID); err != nil {
		return Collection{}, err
	}
	return out, nil
}

// DeleteCollection removes the collection if it still has revision, and with
// it its channel list and every profile's grant and hidden mark for it.
func (r *Repository) DeleteCollection(ctx context.Context, id string, revision int64) error {
	_, err := queryOne(ctx, r.db, pgx.RowTo[string], `
		DELETE FROM tv_collections WHERE id = $1 AND revision = $2 RETURNING id`, id, revision)
	return r.staleOrMissing(ctx, err, collectionExists, id)
}

const collectionExists = `SELECT EXISTS (SELECT 1 FROM tv_collections WHERE id = $1)`

// ListCollectionChannels returns the channels of the given collections, each
// collection's in position order; no collections lists none. Positions only
// order: a deleted channel leaves a gap.
func (r *Repository) ListCollectionChannels(ctx context.Context, collectionIDs []string) ([]CollectionChannel, error) {
	return queryAll(ctx, r.db, scanCollectionChannel, `
		`+collectionMembersSQL+`
		WHERE m.collection_id = ANY ($1)
		ORDER BY m.collection_id, m.position`, textArray(collectionIDs))
}

// ListAllCollectionChannels returns every collection's channels, each
// collection's in position order.
func (r *Repository) ListAllCollectionChannels(ctx context.Context) ([]CollectionChannel, error) {
	return queryAll(ctx, r.db, scanCollectionChannel, `
		`+collectionMembersSQL+`
		ORDER BY m.collection_id, m.position`)
}

// ReplaceCollectionChannels makes channelIDs, in that order, the collection's
// own channel list at positions 0 to len-1, if the collection still has
// revision, and bumps the revision. It is all or nothing: a channel that does
// not exist or is named twice answers ErrInvalidInput and leaves the list and
// the revision as they were.
func (r *Repository) ReplaceCollectionChannels(ctx context.Context, collectionID string, revision int64, channelIDs []string) (Collection, error) {
	seen := make(map[string]struct{}, len(channelIDs))
	for _, id := range channelIDs {
		if _, dup := seen[id]; dup {
			return Collection{}, fmt.Errorf("%w: channel %s is listed twice", ErrInvalidInput, id)
		}
		seen[id] = struct{}{}
	}
	var out Collection
	err := r.inTx(ctx, func(tx *Repository) error {
		// The listed channels are locked against deletion first, in id
		// order, and the collection after them. A channel's delete takes the
		// channel, then the collections that list it, then the channel's
		// membership rows, so the two writes wait for each other in one
		// order only. The insert below would take the same channel locks,
		// but after the collection and the delete of its old rows: the
		// other order, in which each can hold what the other needs.
		ids := slices.Sorted(slices.Values(channelIDs))
		present, err := queryOne(ctx, tx.db, pgx.RowTo[int], `
			SELECT count(*)::int FROM (
				SELECT 1 FROM tv_channels WHERE id = ANY ($1) ORDER BY id FOR KEY SHARE
			) locked`, textArray(ids))
		if err != nil {
			return err
		}
		// The conditional update also locks the row, so two replacements of
		// one collection run one after the other.
		out, err = queryOne(ctx, tx.db, scanCollection, `
			UPDATE tv_collections SET revision = revision + 1, updated_at = now()
			WHERE id = $1 AND revision = $2
			RETURNING `+collectionColumns, collectionID, revision)
		if err = tx.staleOrMissing(ctx, err, collectionExists, collectionID); err != nil {
			return err
		}
		if present != len(ids) {
			return fmt.Errorf("%w: a listed channel does not exist", ErrInvalidInput)
		}
		if err := exec(ctx, tx.db, `DELETE FROM tv_collection_channels WHERE collection_id = $1`, collectionID); err != nil {
			return err
		}
		// A channel that is its own again is not left out any more.
		if err := exec(ctx, tx.db, `
			DELETE FROM tv_collection_left_out WHERE collection_id = $1 AND channel_id = ANY ($2)`, collectionID, textArray(channelIDs)); err != nil {
			return err
		}
		return tx.insertCollectionChannels(ctx, collectionID, channelIDs)
	})
	if err != nil {
		return Collection{}, err
	}
	return out, nil
}

func channelOrder(order ChannelOrder) ChannelOrder {
	if order == "" {
		return ChannelOrderManual
	}
	return order
}
