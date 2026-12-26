package tv

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5"
)

// Allowances: who reaches which channels while
// tv.access_mode is AccessRestricted (access rule 3). A profile's collection
// allowances are also its grants (rule 4), in either mode.

// AccessSubjectKind is what an allowance is given to.
type AccessSubjectKind string

const (
	AccessSubjectGroup   AccessSubjectKind = "group"
	AccessSubjectUser    AccessSubjectKind = "user"
	AccessSubjectProfile AccessSubjectKind = "profile"
)

// AccessSubject names an access group (GroupID), an account (UserID) or one
// profile of an account (UserID and ProfileID).
type AccessSubject struct {
	Kind      AccessSubjectKind
	GroupID   int64
	UserID    int
	ProfileID string
}

// AccessTargetKind is what an allowance reaches.
type AccessTargetKind string

const (
	AccessTargetAll         AccessTargetKind = "all"
	AccessTargetSource      AccessTargetKind = "source"
	AccessTargetSourceGroup AccessTargetKind = "source_group"
	AccessTargetCollection  AccessTargetKind = "collection"
)

// AccessTarget is every channel, a live source's channels, one group of a
// live source (Group, the text as the source stores it), or a collection's
// channels. Only the members its kind takes are set.
type AccessTarget struct {
	Kind         AccessTargetKind
	SourceID     string
	Group        string
	CollectionID string
}

// MaxAllowances bounds the allowances one subject holds.
const MaxAllowances = 200

// MaxAllowanceGroupBytes bounds a group target's text, as a linked
// collection's.
const MaxAllowanceGroupBytes = MaxFollowGroupBytes

// Allowance is one of a subject's allowances as an administrator reads it.
type Allowance struct {
	Target AccessTarget
	// SourceName and CollectionName name the target's source or collection.
	SourceName     string
	CollectionName string
	// Channels are the enabled channels the target holds now, before any
	// rating: 0 for a group its source no longer lists.
	Channels int
	// GrantedByUserID is the account that gave it; nil once that account
	// is gone.
	GrantedByUserID *int
	GrantedAt       time.Time
}

// AllowanceError is a target an allowance write refuses: Index is its place
// in the write.
type AllowanceError struct {
	Index  int
	Detail string
}

func (e *AllowanceError) Error() string {
	return fmt.Sprintf("tv: allowance %d: %s", e.Index, e.Detail)
}

func (e *AllowanceError) Is(target error) bool { return target == ErrInvalidInput }

// compareTargets is the order allowances are read in: by kind (every
// channel, sources, groups, collections), then source, group and collection.
func compareTargets(a, b AccessTarget) int {
	return cmp.Or(cmp.Compare(targetRank(a.Kind), targetRank(b.Kind)), cmp.Compare(a.SourceID, b.SourceID),
		cmp.Compare(a.Group, b.Group), cmp.Compare(a.CollectionID, b.CollectionID))
}

func targetRank(kind AccessTargetKind) int {
	switch kind {
	case AccessTargetAll:
		return 0
	case AccessTargetSource:
		return 1
	case AccessTargetSourceGroup:
		return 2
	}
	return 3
}

// reachOf reads loadViewer's allowances: a JSON array of [target, source,
// group, collection]. An allowance of every channel is no limit (nil).
func reachOf(raw []byte) (*reach, error) {
	var rows [][4]*string
	if err := json.Unmarshal(raw, &rows); err != nil {
		return nil, fmt.Errorf("tv: read allowances: %w", err)
	}
	r := &reach{sources: map[string]struct{}{}, groups: map[sourceGroup]struct{}{}, collections: map[string]struct{}{}}
	text := func(s *string) string {
		if s == nil {
			return ""
		}
		return *s
	}
	for _, row := range rows {
		switch AccessTargetKind(text(row[0])) {
		case AccessTargetAll:
			return nil, nil
		case AccessTargetSource:
			r.sources[text(row[1])] = struct{}{}
		case AccessTargetSourceGroup:
			r.groups[sourceGroup{text(row[1]), text(row[2])}] = struct{}{}
		case AccessTargetCollection:
			r.collections[text(row[3])] = struct{}{}
		default:
			// A target this server does not know reaches nothing.
		}
	}
	return r, nil
}

// subjectSQL is the WHERE clause of a subject's own rows, from $1 (group),
// $2 (user) and $3 (profile).
const subjectSQL = `COALESCE(a.access_group_id, 0) = $1 AND COALESCE(a.user_id, 0) = $2 AND COALESCE(a.profile_id, '') = $3`

func (s AccessSubject) args() []any {
	switch s.Kind {
	case AccessSubjectGroup:
		return []any{s.GroupID, 0, ""}
	case AccessSubjectUser:
		return []any{int64(0), s.UserID, ""}
	}
	return []any{int64(0), s.UserID, s.ProfileID}
}

// allowedChannelsSQL is the set used by allowance counts and reach,
// before profile rules or the server's live switch apply.
const allowedChannelsSQL = `
	SELECT ch.id, ch.source_id, ch.source_group COLLATE "C" AS source_group
	FROM tv_channels ch JOIN tv_sources src ON src.id = ch.source_id
	WHERE ch.enabled AND ch.present AND src.enabled`

// Keep each count's predicate specific to its target. PostgreSQL can then
// look up a group in the channel index, or start from a collection's members.
const allowanceDetailsSQL = `
	COALESCE((SELECT s.name FROM tv_sources s WHERE s.id = a.source_id), ''),
	COALESCE((SELECT c.name FROM tv_collections c WHERE c.id = a.collection_id), ''),
	CASE a.target
		WHEN 'all' THEN (SELECT count(*) FROM available)
		WHEN 'source' THEN (SELECT count(*) FROM available WHERE source_id = a.source_id)
		WHEN 'source_group' THEN (SELECT count(*) FROM available WHERE source_id = a.source_id AND source_group = a.source_group)
		ELSE (SELECT count(DISTINCT ch.id) FROM tv_collection_members m JOIN available ch ON ch.id = m.channel_id WHERE m.collection_id = a.collection_id)
	END`

func (r *Repository) listAllowances(ctx context.Context, subject AccessSubject, details bool) ([]Allowance, error) {
	// The write guard needs only targets, issuers and timestamps.
	columns := `'', '', 0`
	if details {
		columns = allowanceDetailsSQL
	}
	out, err := queryAll(ctx, r.db, func(row pgx.CollectableRow) (Allowance, error) {
		var a Allowance
		var kind string
		err := row.Scan(&kind, &a.Target.SourceID, &a.Target.Group, &a.Target.CollectionID, &a.SourceName, &a.CollectionName,
			&a.Channels, &a.GrantedByUserID, &a.GrantedAt)
		a.Target.Kind = AccessTargetKind(kind)
		return a, err
	}, `
		WITH available AS NOT MATERIALIZED (`+allowedChannelsSQL+`)
		SELECT a.target, COALESCE(a.source_id, ''), COALESCE(a.source_group, ''), COALESCE(a.collection_id, ''),
			`+columns+`, a.granted_by_user_id, a.granted_at
		FROM tv_access_allowances a WHERE `+subjectSQL, subject.args()...)
	if err != nil {
		return nil, err
	}
	slices.SortFunc(out, func(a, b Allowance) int { return compareTargets(a.Target, b.Target) })
	return out, nil
}

// lockSubject returns ErrNotFound for a missing subject. Otherwise it
// locks the subject's row so two writes of one subject's
// allowances run one after the other. NO KEY UPDATE leaves the row free for
// rows that reference it.
func (r *Repository) lockSubject(ctx context.Context, subject AccessSubject) error {
	var query string
	var args []any
	switch subject.Kind {
	case AccessSubjectGroup:
		query, args = `SELECT 1 FROM access_groups WHERE id = $1`, []any{subject.GroupID}
	case AccessSubjectUser:
		query, args = `SELECT 1 FROM users WHERE id = $1`, []any{subject.UserID}
	case AccessSubjectProfile:
		query, args = `SELECT 1 FROM user_profiles WHERE user_id = $1 AND id = $2`, []any{subject.UserID, subject.ProfileID}
	default:
		return ErrNotFound
	}
	_, err := queryOne(ctx, r.db, pgx.RowTo[int], query+` FOR NO KEY UPDATE`, args...)
	return err
}

// ReplaceAllowanceSetIf replaces a subject's allowances in one transaction.
// The guard sees targets, issuers and timestamps under the subject lock.
// Only the returned current set includes target names and channel counts.
func (r *Repository) ReplaceAllowanceSetIf(ctx context.Context, subject AccessSubject, targets []AccessTarget, grantedByUserID int,
	guard func(current []Allowance) error) (before, after AllowanceSet, err error) {
	if len(targets) > MaxAllowances {
		return AllowanceSet{}, AllowanceSet{}, &AllowanceError{Index: MaxAllowances, Detail: fmt.Sprintf("at most %d allowances", MaxAllowances)}
	}
	err = r.inTx(ctx, func(tx *Repository) error {
		if err := tx.lockSubject(ctx, subject); err != nil {
			return err
		}
		held, err := tx.listAllowances(ctx, subject, false)
		if err != nil {
			return err
		}
		// A deleted target makes the old version stale, so check the
		// guard before validating what the administrator sent.
		if guard != nil {
			if err := guard(held); err != nil {
				return err
			}
		}
		if err := tx.checkTargets(ctx, targets); err != nil {
			return err
		}
		if err := tx.writeAllowances(ctx, subject, targets, grantedByUserID); err != nil {
			return err
		}
		after, err = tx.allowanceSet(ctx, subject)
		before = after
		before.Allowances = held
		return err
	})
	if err != nil {
		return AllowanceSet{}, AllowanceSet{}, err
	}
	return before, after, nil
}

// writeAllowances applies both differences at once. Matching rows keep
// their issuer, grant time and identity, even on a full replacement.
func (r *Repository) writeAllowances(ctx context.Context, subject AccessSubject, targets []AccessTarget, grantedByUserID int) error {
	var kinds, sources, groups, collections []string
	for _, t := range targets {
		kinds = append(kinds, string(t.Kind))
		sources = append(sources, t.SourceID)
		groups = append(groups, t.Group)
		collections = append(collections, t.CollectionID)
	}
	args := append(subject.args(), kinds, sources, groups, collections, grantedByUserID)
	return exec(ctx, r.db, `
		WITH wanted(target, src, grp, coll) AS (
			SELECT * FROM unnest($4::text[], $5::text[], $6::text[], $7::text[])
		), held AS (
			SELECT id, target, COALESCE(source_id, '') AS src, COALESCE(source_group, '') AS grp,
				COALESCE(collection_id, '') AS coll
			FROM tv_access_allowances a WHERE `+subjectSQL+`
		), removed AS (
			DELETE FROM tv_access_allowances WHERE id IN (
				SELECT id FROM held WHERE (target, src, grp, coll) NOT IN (SELECT * FROM wanted))
		)
		INSERT INTO tv_access_allowances (access_group_id, user_id, profile_id, target, source_id, source_group, collection_id, granted_by_user_id)
		SELECT NULLIF($1, 0), NULLIF($2, 0), NULLIF($3, ''), target, NULLIF(src, ''), NULLIF(grp, ''), NULLIF(coll, ''), $8
		FROM (SELECT * FROM wanted EXCEPT SELECT target, src, grp, coll FROM held) added`, args...)
}

// checkTargets refuses, at its place, a target that cannot be allowed: one
// whose kind is unknown, that sets a member its kind does not take or lacks
// one it needs, that names no source or collection, that names the
// scheduled source, whose group is empty or too long, or that comes twice.
func (r *Repository) checkTargets(ctx context.Context, targets []AccessTarget) error {
	seen := make(map[AccessTarget]struct{}, len(targets))
	var sources, collections []string
	for i, t := range targets {
		if detail := t.shapeError(); detail != "" {
			return &AllowanceError{Index: i, Detail: detail}
		}
		if _, dup := seen[t]; dup {
			return &AllowanceError{Index: i, Detail: "is given twice"}
		}
		seen[t] = struct{}{}
		if t.SourceID != "" {
			sources = append(sources, t.SourceID)
		}
		if t.CollectionID != "" {
			collections = append(collections, t.CollectionID)
		}
	}
	found, err := queryAll(ctx, r.db, pgx.RowTo[string], `
		SELECT 's' || id FROM tv_sources WHERE id = ANY ($1)
		UNION ALL SELECT 'c' || id FROM tv_collections WHERE id = ANY ($2)`, textArray(sources), textArray(collections))
	if err != nil {
		return err
	}
	exists := idSet(found)
	for i, t := range targets {
		if _, ok := exists["s"+t.SourceID]; t.SourceID != "" && !ok {
			return &AllowanceError{Index: i, Detail: "names no source"}
		}
		if _, ok := exists["c"+t.CollectionID]; t.CollectionID != "" && !ok {
			return &AllowanceError{Index: i, Detail: "names no collection"}
		}
	}
	return nil
}

// shapeError says what is wrong with the members t sets, or "".
func (t AccessTarget) shapeError() string {
	switch t.Kind {
	case AccessTargetAll:
		if t.SourceID != "" || t.Group != "" || t.CollectionID != "" {
			return "every channel takes no source, group or collection"
		}
	case AccessTargetSource, AccessTargetSourceGroup:
		switch {
		case t.SourceID == "":
			return "needs a source"
		case t.SourceID == ScheduledSourceID:
			return "scheduled channels have no source: allow them through a collection or every channel"
		case t.CollectionID != "":
			return "a source takes no collection"
		case t.Kind == AccessTargetSource && t.Group != "":
			return "a source takes no group: use a source group"
		case t.Kind == AccessTargetSourceGroup && t.Group == "":
			return "needs a group"
		case len(t.Group) > MaxAllowanceGroupBytes:
			return fmt.Sprintf("a group is at most %d bytes", MaxAllowanceGroupBytes)
		}
	case AccessTargetCollection:
		if t.CollectionID == "" {
			return "needs a collection"
		}
		if t.SourceID != "" || t.Group != "" {
			return "a collection takes no source or group"
		}
	default:
		return "unknown kind"
	}
	return ""
}

// AllowanceSet is a subject's allowances as an administrator reads them,
// with the subject's names and the access mode in force.
type AllowanceSet struct {
	Subject    AccessSubjectInfo
	Mode       AccessMode
	Allowances []Allowance
}

// AllowanceSet reads the subject's allowances in one snapshot. A subject
// that does not exist answers ErrNotFound.
func (r *Repository) AllowanceSet(ctx context.Context, subject AccessSubject) (AllowanceSet, error) {
	var out AllowanceSet
	err := r.snapshot(ctx, func(tx *Repository) error {
		var err error
		out, err = tx.allowanceSet(ctx, subject)
		return err
	})
	return out, err
}

func (r *Repository) allowanceSet(ctx context.Context, subject AccessSubject) (AllowanceSet, error) {
	out := AllowanceSet{Subject: AccessSubjectInfo{AccessSubject: subject}}
	var restricted bool
	var err error
	switch subject.Kind {
	case AccessSubjectGroup:
		err = r.db.QueryRow(ctx, `SELECT name, `+restrictedSQL+` FROM access_groups WHERE id = $1`, subject.GroupID).
			Scan(&out.Subject.Name, &restricted)
	case AccessSubjectUser:
		err = r.db.QueryRow(ctx, `SELECT COALESCE(username, ''), `+restrictedSQL+` FROM users WHERE id = $1`, subject.UserID).
			Scan(&out.Subject.Name, &restricted)
	case AccessSubjectProfile:
		err = r.db.QueryRow(ctx, `
			SELECT p.name, COALESCE(u.username, ''), p.is_child, `+restrictedSQL+`
			FROM user_profiles p JOIN users u ON u.id = p.user_id WHERE p.user_id = $1 AND p.id = $2`, subject.UserID, subject.ProfileID).
			Scan(&out.Subject.Name, &out.Subject.UserName, &out.Subject.Child, &restricted)
	default:
		return AllowanceSet{}, ErrNotFound
	}
	if err != nil {
		return AllowanceSet{}, storeError(err)
	}
	out.Mode = AccessEveryone
	if restricted {
		out.Mode = AccessRestricted
	}
	out.Allowances, err = r.listAllowances(ctx, subject, true)
	if err != nil {
		return AllowanceSet{}, err
	}
	return out, nil
}

// Key is the target as one text, for an audit row and a validator: its
// kind and members as a JSON array, so a group's text, whatever it holds,
// never runs into another member.
func (t AccessTarget) Key() string {
	members := []string{string(t.Kind)}
	switch t.Kind {
	case AccessTargetSource:
		members = append(members, t.SourceID)
	case AccessTargetSourceGroup:
		members = append(members, t.SourceID, t.Group)
	case AccessTargetCollection:
		members = append(members, t.CollectionID)
	}
	// Marshal cannot fail on strings.
	data, _ := json.Marshal(members)
	return string(data)
}

// ID is the subject as one text: group/<id>, user/<id> or
// profile/<user id>/<profile id>.
func (s AccessSubject) ID() string {
	switch s.Kind {
	case AccessSubjectGroup:
		return "group/" + strconv.FormatInt(s.GroupID, 10)
	case AccessSubjectUser:
		return "user/" + strconv.Itoa(s.UserID)
	}
	return "profile/" + strconv.Itoa(s.UserID) + "/" + s.ProfileID
}
