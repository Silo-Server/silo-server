package tv

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"github.com/jackc/pgx/v5"
)

const (
	// MaxChannelDrafts is how many channels one request creates. A draft
	// with a rule costs a count on a dry run and a build on a write, and a
	// server holds MaxScheduledChannels in all, so a request makes a tenth
	// of them.
	MaxChannelDrafts = 50
	// MaxCollectionProfiles is how many profiles one request grants a
	// collection to.
	MaxCollectionProfiles = 500
)

// ChannelDraft is a channel to create with what it plays and where it is
// listed, in one write.
type ChannelDraft struct {
	Channel Channel
	// AutoNumber gives a channel without a number the first free one from
	// NumberFrom, or the next free one when that is 0 (NumbersInUse.Next).
	AutoNumber bool
	NumberFrom int
	// Rule is the channel's rule as an administrator wrote it. StoredRule is
	// one copied from another channel, already validated; it wins.
	Rule       *RuleEdit
	StoredRule *Rule
	// CollectionIDs are the TV collections that list the channel, each at
	// its end.
	CollectionIDs []string
}

// ChannelDraftResult is what a draft became, or on a dry run would become.
type ChannelDraftResult struct {
	// ChannelWrite is the channel created; zero on a dry run. Its Warnings
	// are set either way.
	ChannelWrite
	// Number is the number the channel has or would get, empty for none.
	Number string
	// Counted reports that the draft has a rule and Movies and Series count
	// the titles it selects now. Set on a dry run only.
	Counted        bool
	Movies, Series int
}

// ChannelRef names a channel.
type ChannelRef struct {
	ID, Name string
}

// ChannelNumbers answers what number a new channel can take.
type ChannelNumbers struct {
	// Next is the next free number (NumbersInUse.Next), empty for none.
	Next string
	// UsedBy are the channels that have the number asked about.
	UsedBy []ChannelRef
}

// maxChannelNumber is the largest whole number a channel's number can be:
// MaxChannelNumberLen nines.
const maxChannelNumber int64 = 9999999999999999

// NumbersInUse are the numbers channels have, and what whole numbers are
// free beside them. A number takes the whole number it starts with: 5.2
// takes 5.
type NumbersInUse struct {
	given map[string]struct{}
	whole map[int64]struct{}
	// scheduled is the largest whole number a scheduled channel has.
	scheduled int64
}

// NumbersInUse reads the numbers channels have, live channels included.
func (r *Repository) NumbersInUse(ctx context.Context) (*NumbersInUse, error) {
	type number struct {
		Number    string
		Scheduled bool
	}
	numbers, err := queryAll(ctx, r.db, pgx.RowToStructByPos[number],
		`SELECT DISTINCT number, source_id = $1 FROM tv_channels WHERE number <> ''`, ScheduledSourceID)
	if err != nil {
		return nil, err
	}
	used := &NumbersInUse{given: map[string]struct{}{}, whole: map[int64]struct{}{}}
	for _, n := range numbers {
		used.add(n.Number, n.Scheduled)
	}
	return used, nil
}

func (u *NumbersInUse) add(number string, scheduled bool) {
	u.Give(number)
	if whole, ok := wholeNumber(number); ok && scheduled {
		u.scheduled = max(u.scheduled, whole)
	}
}

// Give notes that a channel has number.
func (u *NumbersInUse) Give(number string) {
	u.given[number] = struct{}{}
	u.Reserve(number)
}

// Reserve keeps number from being given by Next. Has does not report it.
func (u *NumbersInUse) Reserve(number string) {
	if whole, ok := wholeNumber(number); ok {
		u.whole[whole] = struct{}{}
	}
}

// Has reports whether a channel has exactly this number.
func (u *NumbersInUse) Has(number string) bool {
	_, ok := u.given[number]
	return ok
}

// Next is the first whole number from from that no channel's number starts
// with; for a from of 0, from the one after the scheduled channels' own, so
// that a live lineup numbered in the thousands does not push a server's own
// channels past it. Empty when none is left up to the largest that fits: a
// channel that asked for one is left without.
func (u *NumbersInUse) Next(from int) string {
	next := int64(from)
	if from == 0 {
		next = u.scheduled + 1
	}
	for ; next <= maxChannelNumber; next++ {
		if _, taken := u.whole[next]; !taken {
			return strconv.FormatInt(next, 10)
		}
	}
	return ""
}

// wholeNumber is the whole number a channel's number starts with. More
// digits than a number may have name none.
func wholeNumber(number string) (whole int64, ok bool) {
	digits := strings.TrimSpace(number)
	if end := strings.IndexFunc(digits, func(r rune) bool { return r < '0' || r > '9' }); end >= 0 {
		digits = digits[:end]
	}
	if len(digits) > MaxChannelNumberLen {
		return 0, false
	}
	whole, err := strconv.ParseInt(digits, 10, 64)
	return whole, err == nil
}

// MaxNumberHolders is how many channels that share a number are named.
const MaxNumberHolders = 20

// NumberHolders is the channels that have each of some numbers, oldest
// first: one more than MaxNumberHolders at most, for a caller to leave its
// own channel out (Of).
type NumberHolders map[string][]ChannelRef

// Of lists the channels that have number, oldest first, at most
// MaxNumberHolders, leaving out the channel exceptID names.
func (h NumberHolders) Of(number, exceptID string) []ChannelRef {
	others := slices.DeleteFunc(slices.Clone(h[number]), func(c ChannelRef) bool { return c.ID == exceptID })
	return others[:min(len(others), MaxNumberHolders)]
}

// ChannelsNumbered reads who has each of numbers, in one statement: no index
// serves a number, so one costs a pass over the channels as all of them do.
func (r *Repository) ChannelsNumbered(ctx context.Context, numbers ...string) (NumberHolders, error) {
	asked := make(map[string]struct{}, len(numbers))
	for _, number := range numbers {
		if number != "" {
			asked[number] = struct{}{}
		}
	}
	if len(asked) == 0 {
		return nil, nil //nolint:nilnil // no number, no holders: Of answers none
	}
	type holder struct {
		Number string
		ChannelRef
	}
	rows, err := queryAll(ctx, r.db, func(row pgx.CollectableRow) (holder, error) {
		var h holder
		err := row.Scan(&h.Number, &h.ID, &h.Name)
		return h, err
	}, `
		SELECT number, id, name FROM (
			SELECT number, id, name, row_number() OVER (PARTITION BY number ORDER BY created_at, id) AS place
			FROM tv_channels WHERE number = ANY ($1)
		) held WHERE place <= $2 ORDER BY number, place`, slices.Collect(maps.Keys(asked)), MaxNumberHolders+1)
	if err != nil {
		return nil, err
	}
	holders := make(NumberHolders, len(asked))
	for _, h := range rows {
		holders[h.Number] = append(holders[h.Number], h.ChannelRef)
	}
	return holders, nil
}

// CollectionRoom returns the number of channels each existing collection
// can still accept. A followed group has no stored members and ignores
// membership edits. SetChannelCollections checks capacity under lock.
func (r *Repository) CollectionRoom(ctx context.Context, ids []string) (map[string]int, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	type listing struct {
		ID    string
		Count int
	}
	listings, err := queryAll(ctx, r.db, pgx.RowToStructByPos[listing], `
		SELECT c.id, (SELECT count(*)::int FROM tv_collection_channels cc WHERE cc.collection_id = c.id)
		FROM tv_collections c WHERE c.id = ANY ($1)`, textArray(ids))
	if err != nil {
		return nil, err
	}
	room := make(map[string]int, len(listings))
	for _, list := range listings {
		room[list.ID] = MaxCollectionChannels - list.Count
	}
	return room, nil
}

// LockCollections locks the named collections against a concurrent change of
// their channel lists, in id order, and reports whether every one exists.
// A write that changes several collections' lists takes them all here first,
// so two such writes wait for each other in one order.
func (r *Repository) LockCollections(ctx context.Context, ids []string) (allExist bool, err error) {
	ids = slices.Compact(slices.Sorted(slices.Values(ids)))
	if len(ids) == 0 {
		return true, nil
	}
	locked, err := queryOne(ctx, r.db, pgx.RowTo[int], `
		SELECT count(*)::int FROM (
			SELECT 1 FROM tv_collections WHERE id = ANY ($1) ORDER BY id FOR UPDATE
		) locked`, textArray(ids))
	return locked == len(ids), err
}

// SetChannelCollections makes collectionIDs the whole set of collections
// that list the channel: it leaves the ones not named and joins the others
// at their end. Each collection it changes gets a new revision, as any
// change of a channel list gives; changed lists them in id order. A channel
// that does not exist answers ErrNotFound; a collection named twice or one
// that does not exist answers a *FieldError and changes nothing. A
// collection that follows a source group is left out: its channels are the
// group's.
//
// The channel is locked first and the collections after it, the order a
// collection's own replacement and a channel's delete take them in. The
// channel's lock is one two replacements of its set cannot both hold, so the
// second reads the set the first left; it leaves the channel free for a
// collection that lists it.
func (r *Repository) SetChannelCollections(ctx context.Context, channelID string, collectionIDs []string) (changed []string, err error) {
	wanted := slices.Sorted(slices.Values(collectionIDs))
	if len(slices.Compact(slices.Clone(wanted))) != len(wanted) {
		return nil, &FieldError{Field: fieldCollectionIDs, Detail: "names a collection twice"}
	}
	err = r.inTx(ctx, func(tx *Repository) error {
		if err := tx.LockChannelSet(ctx, channelID); err != nil {
			return err
		}
		current, err := queryAll(ctx, tx.db, pgx.RowTo[string], `
			SELECT collection_id FROM tv_collection_channels WHERE channel_id = $1 ORDER BY collection_id`, channelID)
		if err != nil {
			return err
		}
		if ok, err := tx.LockCollections(ctx, wanted); err != nil {
			return err
		} else if !ok {
			return &FieldError{Field: fieldCollectionIDs, Detail: "names a collection that does not exist"}
		}
		// A collection that has the channel from a group it keeps in sync goes
		// on holding it so, whatever is named here: it is left out of the
		// set, as the channel's reads list it too.
		synced, err := queryAll(ctx, tx.db, pgx.RowTo[string], `
			SELECT collection_id FROM tv_collection_members
			WHERE channel_id = $1 AND collection_id = ANY ($2) AND position = $3`, channelID, textArray(wanted), syncedPosition)
		if err != nil {
			return err
		}
		wanted = slices.DeleteFunc(wanted, func(id string) bool { return slices.Contains(synced, id) })
		// A collection the channel leaves is locked too. It can have been
		// deleted since it was read; then there is nothing to leave.
		if _, err := tx.LockCollections(ctx, current); err != nil {
			return err
		}
		var leave, join []string
		for _, id := range current {
			if !slices.Contains(wanted, id) {
				leave = append(leave, id)
			}
		}
		for _, id := range wanted {
			if !slices.Contains(current, id) {
				join = append(join, id)
			}
		}
		if changed = slices.Sorted(slices.Values(append(slices.Clone(leave), join...))); len(changed) == 0 {
			return nil
		}
		// A collection already as large as a replacement of its list takes
		// is not joined: it would no longer be editable.
		full, err := queryAll(ctx, tx.db, pgx.RowTo[string], `
			SELECT collection_id FROM tv_collection_channels WHERE collection_id = ANY ($1)
			GROUP BY collection_id HAVING count(*) >= $2`, textArray(join), MaxCollectionChannels)
		if err != nil {
			return err
		}
		if len(full) > 0 {
			return &FieldError{Field: fieldCollectionIDs, Detail: fmt.Sprintf("names a collection that already holds %d channels, as many as one holds", MaxCollectionChannels)}
		}
		if err := exec(ctx, tx.db, `
			DELETE FROM tv_collection_channels WHERE channel_id = $1 AND collection_id = ANY ($2)`, channelID, textArray(leave)); err != nil {
			return err
		}
		if err := exec(ctx, tx.db, `
			INSERT INTO tv_collection_channels (collection_id, channel_id, position)
			SELECT c.id, $1, COALESCE((SELECT max(position) + 1 FROM tv_collection_channels WHERE collection_id = c.id), 0)
			FROM unnest($2::text[]) AS c (id)`, channelID, textArray(join)); err != nil {
			return err
		}
		// One that left it out of a group has it as its own now.
		if err := exec(ctx, tx.db, `
			DELETE FROM tv_collection_left_out WHERE channel_id = $1 AND collection_id = ANY ($2)`, channelID, textArray(join)); err != nil {
			return err
		}
		return exec(ctx, tx.db, `
			UPDATE tv_collections SET revision = revision + 1, updated_at = now() WHERE id = ANY ($1)`, textArray(changed))
	})
	if err != nil {
		return nil, err
	}
	return changed, nil
}

// LockScheduledChannels takes the lock every creation of a scheduled channel
// holds until it commits, so what is read after it (the channels there are,
// the numbers they have) stays true for the creation.
func (r *Repository) LockScheduledChannels(ctx context.Context) error {
	_, err := queryOne(ctx, r.db, pgx.RowTo[string], `SELECT id FROM tv_sources WHERE id = $1 FOR UPDATE`, ScheduledSourceID)
	return err
}

// CountScheduledChannels is how many scheduled channels the server holds,
// of the MaxScheduledChannels it may.
func (r *Repository) CountScheduledChannels(ctx context.Context) (int, error) {
	return queryOne(ctx, r.db, pgx.RowTo[int], `SELECT count(*)::int FROM tv_channels WHERE source_id = $1`, ScheduledSourceID)
}

// LockChannelSet locks a channel for a replacement of the set of collections
// that list it, until the transaction ends. A channel that does not exist
// answers ErrNotFound. A caller that also locks collections takes this
// first.
func (r *Repository) LockChannelSet(ctx context.Context, channelID string) error {
	_, err := queryOne(ctx, r.db, pgx.RowTo[int], `SELECT 1 FROM tv_channels WHERE id = $1 FOR NO KEY UPDATE`, channelID)
	return err
}

// CollectionProfiles lists every profile a collection is granted to, by
// account and then profile id, with the names an administrator knows each
// by. A collection that does not exist answers ErrNotFound.
func (r *Repository) CollectionProfiles(ctx context.Context, collectionID string) ([]GrantedProfile, error) {
	if _, err := queryOne(ctx, r.db, pgx.RowTo[int], `SELECT 1 FROM tv_collections WHERE id = $1`, collectionID); err != nil {
		return nil, err
	}
	return queryAll(ctx, r.db, func(row pgx.CollectableRow) (GrantedProfile, error) {
		var p GrantedProfile
		err := row.Scan(&p.UserID, &p.ProfileID, &p.UserName, &p.ProfileName, &p.IsChild)
		return p, err
	}, `
		SELECT g.user_id, g.profile_id, COALESCE(u.username, ''), COALESCE(p.name, ''), COALESCE(p.is_child, false)
		FROM `+grantsTable+` g
		LEFT JOIN users u ON u.id = g.user_id
		LEFT JOIN user_profiles p ON p.user_id = g.user_id AND p.id = g.profile_id
		WHERE g.collection_id = $1
		ORDER BY g.user_id, g.profile_id`, collectionID)
}

// checkGrantedWithinCap refuses a collection-side write that leaves a
// profile it granted the collection to holding more than MaxAllowances: a
// grant is the profile's collection allowance, and the profile's set must
// stay one the access editor can save again.
func checkGrantedWithinCap(ctx context.Context, tx *Repository, granted []ProfileRef) error {
	if len(granted) == 0 {
		return nil
	}
	users := make([]int32, 0, len(granted))
	ids := make([]string, 0, len(granted))
	for _, p := range granted {
		users, ids = append(users, int32(p.UserID)), append(ids, p.ProfileID) //nolint:gosec // read from the store
	}
	over, err := queryOne(ctx, tx.db, pgx.RowTo[bool], `
		SELECT EXISTS (SELECT 1 FROM tv_access_allowances a
			JOIN unnest($1::int[], $2::text[]) AS t (user_id, profile_id) ON t.user_id = a.user_id AND t.profile_id = a.profile_id
			GROUP BY a.user_id, a.profile_id HAVING count(*) > $3)`, users, textArray(ids), MaxAllowances)
	if err != nil {
		return err
	}
	if over {
		return &FieldError{Field: fieldProfiles, Detail: fmt.Sprintf("gives a profile more than %d Live allowances", MaxAllowances)}
	}
	return nil
}

// ReplaceCollectionProfiles makes profiles the whole set of profiles the
// collection is granted to, all or nothing, and returns the profiles whose
// grants it changed: those that lost the collection and those that gained
// it. A grant a profile already holds keeps who gave it and when; a new one
// records grantedByUserID. A collection that does not exist answers
// ErrNotFound; a profile named twice or one that does not exist answers a
// *FieldError.
//
// The collection is locked first, with a lock two replacements of its set
// cannot both hold, so the second reads the set the first left; it leaves
// the collection free for a grant made from a profile's side. The profiles
// are then locked in (account, profile) order, the lock a profile's own
// replacement of its grants takes, so those run one after the other too.
func (r *Repository) ReplaceCollectionProfiles(ctx context.Context, collectionID string, profiles []ProfileRef, grantedByUserID int) (changed []ProfileRef, err error) {
	// The profiles named, as the two arrays a statement takes them in.
	users := make([]int32, 0, len(profiles))
	ids := make([]string, 0, len(profiles))
	seen := make(map[ProfileRef]bool, len(profiles))
	for _, p := range profiles {
		if seen[p] {
			return nil, &FieldError{Field: fieldProfiles, Detail: "names a profile twice"}
		}
		seen[p] = true
		users, ids = append(users, int32(p.UserID)), append(ids, p.ProfileID) //nolint:gosec // an account id fits; one that does not names no profile
	}
	err = r.inTx(ctx, func(tx *Repository) error {
		if _, err := queryOne(ctx, tx.db, pgx.RowTo[int], `SELECT 1 FROM tv_collections WHERE id = $1 FOR NO KEY UPDATE`, collectionID); err != nil {
			return err
		}
		held, err := queryAll(ctx, tx.db, pgx.RowToStructByPos[ProfileRef], `
			SELECT user_id, profile_id FROM `+grantsTable+` g WHERE collection_id = $1`, collectionID)
		if err != nil {
			return err
		}
		// Every profile named or left is locked; one that holds the grant
		// and was deleted since leaves with its rows.
		lockUsers, lockIDs := slices.Clone(users), slices.Clone(ids)
		for _, p := range held {
			if !seen[p] {
				lockUsers, lockIDs = append(lockUsers, int32(p.UserID)), append(lockIDs, p.ProfileID) //nolint:gosec // read from the store
			}
		}
		locked, err := queryAll(ctx, tx.db, pgx.RowToStructByPos[ProfileRef], `
			SELECT p.user_id, p.id FROM user_profiles p
			JOIN unnest($1::int[], $2::text[]) AS t (user_id, profile_id) ON t.user_id = p.user_id AND t.profile_id = p.id
			ORDER BY p.user_id, p.id FOR NO KEY UPDATE OF p`, lockUsers, textArray(lockIDs))
		if err != nil {
			return err
		}
		for _, p := range profiles {
			if !slices.Contains(locked, p) {
				return &FieldError{Field: fieldProfiles, Detail: "names a profile that does not exist"}
			}
		}
		// What changed is what the statements themselves took away and put
		// in, not a comparison with the set read before the profiles were
		// locked: a grant made or revoked from a profile's side while this
		// write waited for that profile is counted as it was found.
		revoked, err := queryAll(ctx, tx.db, pgx.RowToStructByPos[ProfileRef], `
			DELETE FROM tv_access_allowances g
			WHERE g.target = 'collection' AND g.profile_id IS NOT NULL AND g.collection_id = $1 AND NOT EXISTS (
				SELECT 1 FROM unnest($2::int[], $3::text[]) AS t (user_id, profile_id)
				WHERE t.user_id = g.user_id AND t.profile_id = g.profile_id)
			RETURNING g.user_id, g.profile_id`, collectionID, users, textArray(ids))
		if err != nil {
			return err
		}
		granted, err := queryAll(ctx, tx.db, pgx.RowToStructByPos[ProfileRef], `
			INSERT INTO tv_access_allowances (user_id, profile_id, target, collection_id, granted_by_user_id)
			SELECT t.user_id, t.profile_id, 'collection', $1, $4 FROM unnest($2::int[], $3::text[]) AS t (user_id, profile_id)
			ON CONFLICT DO NOTHING
			RETURNING user_id, profile_id`, collectionID, users, textArray(ids), grantedByUserID)
		if err != nil {
			return err
		}
		changed = append(revoked, granted...)
		return checkGrantedWithinCap(ctx, tx, granted)
	})
	if err != nil {
		return nil, err
	}
	slices.SortFunc(changed, func(a, b ProfileRef) int {
		if a.UserID != b.UserID {
			return a.UserID - b.UserID
		}
		return strings.Compare(a.ProfileID, b.ProfileID)
	})
	return changed, nil
}
