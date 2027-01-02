package tv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"maps"
	"slices"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// AccessNames name what an access state has only ids for.
type AccessNames struct {
	Channels    map[string]Channel
	Collections map[string]string
	Sources     map[string]string
	Groups      map[int64]string
	Accounts    map[int]string
	Profiles    map[liveaccess.ProfileKey]string
}

// AccessState is who has which channels on this server, and what everyone is
// called.
type AccessState struct {
	liveaccess.State
	Names AccessNames
}

// PlaceAfter is the place in Channels after where c, a channel that may be
// gone, comes in lineup order.
func (s *AccessState) PlaceAfter(c Channel) int {
	key := keyOf(c, 0)
	place, found := slices.BinarySearchFunc(s.Channels, key, func(have liveaccess.Channel, key channelKey) int {
		return compareKeys(keyOf(s.Names.Channels[have.ID], 0), key)
	})
	if found {
		place++
	}
	return place
}

// AccessFacts are what decides access beside the tables.
type AccessFacts struct {
	// LiveOffered says that tuner and playlist channels can be watched now.
	LiveOffered bool
	// AllowUnrated is the server's setting for titles without a rating.
	AllowUnrated bool
}

// storedTarget is a row of tv_access_targets with its subject.
type storedTarget struct {
	GroupID                                           int64
	UserID                                            int
	ProfileID, Kind, SourceID, Group, Coll, ChannelID string
	Strict                                            bool
}

func (t storedTarget) target() liveaccess.Target {
	return liveaccess.Target{Kind: liveaccess.TargetKind(t.Kind), SourceID: t.SourceID, Group: t.Group, CollectionID: t.Coll, ChannelID: t.ChannelID}
}

const targetMembersSQL = `t.target, COALESCE(t.source_id, ''), COALESCE(t.source_group, ''), COALESCE(t.collection_id, ''), COALESCE(t.channel_id, ''), t.strict`

// LoadAccessState reads everything that decides access, a fixed number of
// statements however many profiles and channels there are. The caller reads it
// in a snapshot or under LockLiveAccess: a state of two moments decides nothing.
func (r *Repository) LoadAccessState(ctx context.Context, facts AccessFacts) (*AccessState, error) {
	s := &AccessState{
		State: liveaccess.State{Groups: map[int64]liveaccess.Setting{}, Accounts: map[int]liveaccess.Account{}, Profiles: map[liveaccess.ProfileKey]liveaccess.Profile{}},
		Names: AccessNames{Channels: map[string]Channel{}, Collections: map[string]string{}, Sources: map[string]string{},
			Groups: map[int64]string{}, Accounts: map[int]string{}, Profiles: map[liveaccess.ProfileKey]string{}},
	}
	for _, load := range []func(context.Context, *AccessState, AccessFacts) error{r.loadAccessChannels, r.loadAccessCollections, r.loadAccessSubjects} {
		if err := load(ctx, s, facts); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// AccessReader reads a database of one moment: a transaction's, or a
// connection's to one nobody writes.
type AccessReader interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

type readingOnly struct{ AccessReader }

var errOnlyRead = errors.New("tv: this database is only read")

func (readingOnly) Exec(context.Context, string, ...any) (pgconn.CommandTag, error) {
	return pgconn.CommandTag{}, errOnlyRead
}

func (readingOnly) Begin(context.Context) (pgx.Tx, error) { return nil, errOnlyRead }

// ReadAccessState is LoadAccessState of any database that has settings.
func ReadAccessState(ctx context.Context, db AccessReader, facts AccessFacts) (*AccessState, error) {
	return (&Repository{db: readingOnly{db}}).LoadAccessState(ctx, facts)
}

// AccessSnapshot is LoadAccessState in a snapshot of its own.
func (r *Repository) AccessSnapshot(ctx context.Context, facts AccessFacts) (*AccessState, error) {
	var out *AccessState
	err := r.snapshot(ctx, func(tx *Repository) (err error) {
		out, err = tx.LoadAccessState(ctx, facts)
		return err
	})
	return out, err
}

func (r *Repository) loadAccessChannels(ctx context.Context, s *AccessState, facts AccessFacts) error {
	type row struct {
		ID, SourceID, Number, Name, Group, Rating string
		On                                        bool
	}
	rows, err := queryAll(ctx, r.db, pgx.RowToStructByPos[row], `
		SELECT c.id, c.source_id, c.number, c.name, c.source_group, c.content_rating, c.enabled AND c.present AND s.enabled
		FROM tv_channels c JOIN tv_sources s ON s.id = c.source_id`)
	if err != nil {
		return err
	}
	keys := make([]channelKey, len(rows))
	for i, c := range rows {
		keys[i] = keyOf(Channel{ID: c.ID, Number: c.Number, Name: c.Name}, i)
	}
	slices.SortFunc(keys, compareKeys)
	for _, key := range keys {
		c := rows[key.index]
		virtual := c.SourceID == ScheduledSourceID
		if virtual {
			c.Group = ""
		}
		s.Channels = append(s.Channels, liveaccess.Channel{ID: c.ID, SourceID: c.SourceID, Group: c.Group, Rating: c.Rating,
			Virtual: virtual, Off: !c.On || !virtual && !facts.LiveOffered})
		s.Names.Channels[c.ID] = Channel{ID: c.ID, SourceID: c.SourceID, Number: c.Number, Name: c.Name, ContentRating: c.Rating}
	}
	sources, err := queryAll(ctx, r.db, pgx.RowTo[[2]string], `SELECT ARRAY[id, name] FROM tv_sources`)
	for _, source := range sources {
		s.Names.Sources[source[0]] = source[1]
	}
	return err
}

// loadAccessCollections reads collections as they are stored, not through
// tv_collection_members, which leaves out the channels that are off.
func (r *Repository) loadAccessCollections(ctx context.Context, s *AccessState, _ AccessFacts) error {
	type row struct {
		ID, Name              string
		Groups                []CollectionGroup
		Own, LeftOut, Allowed []string
	}
	rows, err := queryAll(ctx, r.db, pgx.RowToStructByPos[row], `
		SELECT id, name, `+collectionGroupsSQL+`,
			ARRAY(SELECT x.channel_id FROM tv_collection_channels x WHERE x.collection_id = tv_collections.id ORDER BY x.position),
			ARRAY(SELECT x.channel_id FROM tv_collection_left_out x WHERE x.collection_id = tv_collections.id),
			ARRAY(SELECT x.channel_id FROM tv_collection_allowed x JOIN tv_channels c ON c.id = x.channel_id
				WHERE x.collection_id = tv_collections.id AND c.source_group COLLATE "C" = x.source_group)
		FROM tv_collections ORDER BY sort_order, created_at, id`)
	if err != nil {
		return err
	}
	for _, c := range rows {
		collection := liveaccess.Collection{ID: c.ID, Own: c.Own, LeftOut: c.LeftOut, Allowed: c.Allowed}
		for _, group := range c.Groups {
			collection.Follows = append(collection.Follows, liveaccess.SourceGroup{SourceID: group.SourceID, Group: group.Group})
		}
		s.Collections = append(s.Collections, collection)
		s.Names.Collections[c.ID] = c.Name
	}
	return nil
}

func (r *Repository) loadAccessSubjects(ctx context.Context, s *AccessState, facts AccessFacts) error {
	targets, err := queryAll(ctx, r.db, pgx.RowToStructByPos[storedTarget], `
		SELECT COALESCE(t.access_group_id, 0), COALESCE(t.user_id, 0), COALESCE(t.profile_id, ''), `+targetMembersSQL+` FROM tv_access_targets t`)
	if err != nil {
		return err
	}
	held := map[AccessSubject][]storedTarget{}
	for _, t := range targets {
		subject := AccessSubject{Kind: AccessSubjectProfile, UserID: t.UserID, ProfileID: t.ProfileID}
		switch {
		case t.GroupID != 0:
			subject = AccessSubject{Kind: AccessSubjectGroup, GroupID: t.GroupID}
		case t.ProfileID == "":
			subject.Kind = AccessSubjectUser
		}
		held[subject] = append(held[subject], t)
	}
	setting := func(mode string, subject AccessSubject) liveaccess.Setting {
		out := liveaccess.Setting{Mode: liveaccess.Mode(mode)}
		for _, t := range held[subject] {
			out.Targets = append(out.Targets, t.target())
		}
		slices.SortFunc(out.Targets, liveaccess.CompareTargets)
		return out
	}
	type group struct {
		ID         int64
		Name, Mode string
	}
	groups, err := queryAll(ctx, r.db, pgx.RowToStructByPos[group], `SELECT id, name, live_access FROM access_groups`)
	if err != nil {
		return err
	}
	for _, g := range groups {
		s.Groups[g.ID] = setting(g.Mode, AccessSubject{Kind: AccessSubjectGroup, GroupID: g.ID})
		s.Names.Groups[g.ID] = g.Name
	}
	type account struct {
		ID      int
		Name    string
		Admin   bool
		GroupID int64
		Mode    *string
	}
	accounts, err := queryAll(ctx, r.db, pgx.RowToStructByPos[account], `
		SELECT id, COALESCE(username, ''), role IS NOT DISTINCT FROM 'admin', COALESCE(access_group_id, 0), live_access FROM users`)
	if err != nil {
		return err
	}
	for _, a := range accounts {
		out := liveaccess.Account{Admin: a.Admin, GroupID: a.GroupID}
		if a.Mode != nil {
			out.Own = new(setting(*a.Mode, AccessSubject{Kind: AccessSubjectUser, UserID: a.ID}))
		}
		s.Accounts[a.ID], s.Names.Accounts[a.ID] = out, a.Name
	}
	type profile struct {
		UserID   int
		ID, Name string
		Child    bool
		Ceiling  string
		Advisory int
		Require  bool
	}
	profiles, err := queryAll(ctx, r.db, pgx.RowToStructByPos[profile], `
		SELECT user_id, id, name, is_child, COALESCE(max_content_rating, ''), COALESCE(max_advisory_age, 0), require_advisory_age FROM user_profiles`)
	if err != nil {
		return err
	}
	for _, p := range profiles {
		limits := access.MaturityLimits{MaxContentRating: p.Ceiling, MaxAdvisoryAge: p.Advisory, RequireAdvisoryAge: p.Require, AllowUnratedContent: facts.AllowUnrated}
		out := liveaccess.Profile{Child: p.Child, Limited: liveaccess.IsLimited(p.Child, limits)}
		limits.MaxContentRating = liveaccess.Ceiling(p.Child, p.Ceiling, "")
		out.Limits = limits
		for _, t := range held[AccessSubject{Kind: AccessSubjectProfile, UserID: p.UserID, ProfileID: p.ID}] {
			out.Targets = append(out.Targets, liveaccess.ProfileTarget{Target: t.target(), Strict: t.Strict})
		}
		slices.SortFunc(out.Targets, func(a, b liveaccess.ProfileTarget) int { return liveaccess.CompareTargets(a.Target, b.Target) })
		key := liveaccess.ProfileKey{UserID: p.UserID, ProfileID: p.ID}
		s.Profiles[key], s.Names.Profiles[key] = out, p.Name
	}
	return nil
}

// AccessReview is what a change does to who has which channels, for an
// administrator to read before it is saved.
type AccessReview struct {
	// Token stands for exactly this result. A save that carries it goes
	// through only while it would still do the same.
	Token     string
	Changes   []liveaccess.ProfileChange
	Approvals []liveaccess.Approval
	Names     AccessNames `json:"-"`
}

// Needed reports a change that has to be reviewed.
func (v *AccessReview) Needed() bool {
	return len(v.Approvals) > 0 || slices.ContainsFunc(v.Changes, liveaccess.ProfileChange.ChangesAccess)
}

// AccessReviewError refuses a write until it was reviewed: it changes who has
// which channels, and carried no token, or that of another result.
type AccessReviewError struct{ Review *AccessReview }

func (e *AccessReviewError) Error() string { return "tv: the change to live access has to be reviewed" }

// LockLiveAccess makes reviewed writes run one after the other. It is the
// first lock such a write's transaction takes, before any account's, group's or
// channel's, so two cannot wait for each other. Reviewed takes it too, which
// then changes nothing.
func (r *Repository) LockLiveAccess(ctx context.Context) error {
	return exec(ctx, r.db, `SELECT pg_advisory_xact_lock(hashtextextended('tv.live_access', 0))`)
}

// Reviewed runs write, which an administrator asked for, in r's transaction,
// and compares who has which channels before and after it. A write that
// changes nobody's access passes. Any other passes only with the token of
// exactly that result, and otherwise fails with an *AccessReviewError, for the
// caller to roll back. So a review is always of the write itself, never of a
// model of it. preview fails so whatever the result.
//
// What an administrator answers by saving, channels that no longer wait for
// limited profiles, is stored here (liveaccess.Approve).
//
// A refresh or a household's edit of a profile can commit meanwhile. It counts
// as if it came right after the save: neither needs an administrator, and an
// answer stored for a channel the refresh moves is void (storeAllowed).
func (r *Repository) Reviewed(ctx context.Context, facts AccessFacts, token string, preview bool, write func() error) error {
	if _, pool := r.db.(*pgxpool.Pool); pool {
		return errors.New("tv: a reviewed write needs a transaction")
	}
	if err := r.LockLiveAccess(ctx); err != nil {
		return err
	}
	before, err := r.LoadAccessState(ctx, facts)
	if err != nil {
		return err
	}
	if err := write(); err != nil {
		return err
	}
	after, err := r.LoadAccessState(ctx, facts)
	if err != nil {
		return err
	}
	stored := after.Collections
	if err := judgeAccess(ctx, before, after, token, preview); err != nil {
		return err
	}
	return r.storeAllowed(ctx, stored, &after.State)
}

// ReviewedSourceDelete is Reviewed for a write that deletes a source and does
// nothing else. What that does is worked out before it runs, because a large
// playlist takes long to delete and a review would do it only to undo it.
func (r *Repository) ReviewedSourceDelete(ctx context.Context, facts AccessFacts, token string, preview bool, sourceID string, write func() error) error {
	if err := r.LockLiveAccess(ctx); err != nil {
		return err
	}
	before, err := r.LoadAccessState(ctx, facts)
	if err != nil {
		return err
	}
	if err := judgeAccess(ctx, before, before.withoutSource(sourceID), token, preview); err != nil {
		return err
	}
	return write()
}

// withoutSource is s without a source's channels, and the targets that go
// with them.
func (s *AccessState) withoutSource(sourceID string) *AccessState {
	out := *s
	gone := map[string]struct{}{}
	out.Channels = nil
	for _, c := range s.Channels {
		if c.SourceID == sourceID {
			gone[c.ID] = struct{}{}
		} else {
			out.Channels = append(out.Channels, c)
		}
	}
	goes := func(t liveaccess.Target) bool {
		_, channel := gone[t.ChannelID]
		return channel || t.SourceID == sourceID
	}
	setting := func(in liveaccess.Setting) liveaccess.Setting {
		in.Targets = slices.DeleteFunc(slices.Clone(in.Targets), goes)
		return in
	}
	out.Groups, out.Accounts, out.Profiles = maps.Clone(s.Groups), maps.Clone(s.Accounts), maps.Clone(s.Profiles)
	for id, g := range out.Groups {
		out.Groups[id] = setting(g)
	}
	for id, a := range out.Accounts {
		if a.Own != nil {
			a.Own = new(setting(*a.Own))
			out.Accounts[id] = a
		}
	}
	for key, p := range out.Profiles {
		p.Targets = slices.DeleteFunc(slices.Clone(p.Targets), func(t liveaccess.ProfileTarget) bool { return goes(t.Target) })
		out.Profiles[key] = p
	}
	return &out
}

// judgeAccess completes after (liveaccess.Approve) and refuses the change from
// before to it unless nobody's access changes or token is its review's.
func judgeAccess(ctx context.Context, before, after *AccessState, token string, preview bool) error {
	review := &AccessReview{Approvals: liveaccess.Approve(&before.State, &after.State)}
	review.Changes = liveaccess.Diff(&before.State, &after.State)
	// Marshal cannot fail: these hold strings, numbers and booleans.
	data, _ := json.Marshal(struct {
		Review  *AccessReview
		Allowed [][3]string
		Request string
	}{review, newlyAllowed(&before.State, &after.State), ReviewedRequest(ctx)})
	review.Token = reviewToken(data)
	if !preview && (!review.Needed() || token == review.Token) {
		return nil
	}
	review.Names = mergeNames(before.Names, after.Names)
	return RefuseAccessReview(ctx, review)
}

// newlyAllowed are the channels a change allows in a collection, each with the
// playlist group it is in. An answer is for that group: a channel a refresh
// moved since the review makes it another one.
func newlyAllowed(before, after *liveaccess.State) [][3]string {
	was := make(map[string][]string, len(before.Collections))
	for _, c := range before.Collections {
		was[c.ID] = c.Allowed
	}
	groupOf := make(map[string]string, len(after.Channels))
	for _, c := range after.Channels {
		groupOf[c.ID] = c.Group
	}
	var out [][3]string
	for _, c := range after.Collections {
		old := idSet(was[c.ID])
		for _, id := range c.Allowed {
			if _, ok := old[id]; !ok {
				out = append(out, [3]string{c.ID, id, groupOf[id]})
			}
		}
	}
	slices.SortFunc(out, func(a, b [3]string) int { return slices.Compare(a[:], b[:]) })
	return out
}

// RefuseAccessReview is the error that refuses a write with its review, which
// ctx's holder keeps.
func RefuseAccessReview(ctx context.Context, review *AccessReview) error {
	if holder, ok := ctx.Value(accessReviewKey{}).(*AccessReviewHolder); ok {
		holder.review.Store(review)
	}
	return &AccessReviewError{Review: review}
}

type accessReviewKey struct{}

// AccessReviewHolder keeps the review that refused a write, for a caller the
// error may not reach as it was.
type AccessReviewHolder struct {
	// Request names the write: a review's token saves the same one only.
	Request string

	review atomic.Pointer[AccessReview]
}

// ReviewedRequest is what names the write that ctx's holder is for.
func ReviewedRequest(ctx context.Context) string {
	if holder, ok := ctx.Value(accessReviewKey{}).(*AccessReviewHolder); ok {
		return holder.Request
	}
	return ""
}

// Review is the review that refused the write, or nil.
func (h *AccessReviewHolder) Review() *AccessReview { return h.review.Load() }

// HoldAccessReview is ctx for a write whose refusal holder keeps.
func HoldAccessReview(ctx context.Context, holder *AccessReviewHolder) context.Context {
	return context.WithValue(ctx, accessReviewKey{}, holder)
}

// reviewToken is the token of a review's content.
func reviewToken(data []byte) string {
	sum := sha256.Sum256(data)
	return "lar1-" + hex.EncodeToString(sum[:16])
}

// mergeNames are the names of both states: a change can delete what its
// review has to name.
func mergeNames(before, after AccessNames) AccessNames {
	maps.Copy(before.Channels, after.Channels)
	maps.Copy(before.Collections, after.Collections)
	maps.Copy(before.Sources, after.Sources)
	maps.Copy(before.Groups, after.Groups)
	maps.Copy(before.Accounts, after.Accounts)
	maps.Copy(before.Profiles, after.Profiles)
	return before
}

func sameIDs(a, b []string) bool {
	return slices.Equal(slices.Sorted(slices.Values(a)), slices.Sorted(slices.Values(b)))
}

// holdChannelGroups keeps the channels in the groups they are in until the
// transaction ends: a refresh takes its source's row before it moves any.
func (r *Repository) holdChannelGroups(ctx context.Context, channelIDs []string) error {
	return exec(ctx, r.db, `
		SELECT 1 FROM tv_sources WHERE id IN (SELECT source_id FROM tv_channels WHERE id = ANY ($1)) ORDER BY id FOR SHARE`, textArray(channelIDs))
}

// storeAllowed writes the answers that differ from those stored, each with the
// group the channel was in when it was reviewed. One a refresh moved since is
// left to wait.
func (r *Repository) storeAllowed(ctx context.Context, stored []liveaccess.Collection, wanted *liveaccess.State) error {
	groupOf := make(map[string]string, len(wanted.Channels))
	for _, c := range wanted.Channels {
		groupOf[c.ID] = c.Group
	}
	var collections, channels, groups []string
	var changed []string
	for i, c := range wanted.Collections {
		if sameIDs(stored[i].Allowed, c.Allowed) {
			continue
		}
		changed = append(changed, c.ID)
		for _, id := range c.Allowed {
			collections, channels, groups = append(collections, c.ID), append(channels, id), append(groups, groupOf[id])
		}
	}
	if len(changed) == 0 {
		return nil
	}
	if err := r.holdChannelGroups(ctx, channels); err != nil {
		return err
	}
	return exec(ctx, r.db, `
		WITH wanted AS (SELECT * FROM unnest($2::text[], $3::text[], $4::text[]) AS w (collection_id, channel_id, source_group)),
		gone AS (
			DELETE FROM tv_collection_allowed a WHERE a.collection_id = ANY ($1)
				AND (a.collection_id, a.channel_id) NOT IN (SELECT collection_id, channel_id FROM wanted)
		)
		INSERT INTO tv_collection_allowed (collection_id, channel_id, source_group)
		SELECT w.collection_id, w.channel_id, w.source_group FROM wanted w
		JOIN tv_channels c ON c.id = w.channel_id AND c.source_group COLLATE "C" = w.source_group
		ON CONFLICT (collection_id, channel_id) DO UPDATE SET source_group = EXCLUDED.source_group`,
		changed, textArray(collections), textArray(channels), textArray(groups))
}
