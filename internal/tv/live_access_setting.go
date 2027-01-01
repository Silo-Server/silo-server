package tv

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// MaxAccessTargets bounds how many targets a write may give one subject. One
// that holds more, as the conversion can leave it, keeps them and may be
// written with as many as it has.
const MaxAccessTargets = 200

// ErrAccessNotSettable refuses a setting for a subject that has none of its
// own: an administrator, or a profile without a limit.
var ErrAccessNotSettable = errors.New("tv: this account or profile has no live access of its own to set")

// AccessSetting is what an administrator set for a subject.
type AccessSetting struct {
	Subject AccessSubject
	// Follows is an account that has its group's access. Mode is then empty.
	Follows bool
	// GroupID is the access group of an account that follows it, and
	// GroupVersion the Version of that group's setting: what the account has
	// changes with both.
	GroupID      int64  `json:",omitempty"`
	GroupVersion string `json:",omitempty"`
	// Mode is empty for a profile, which only has targets.
	Mode    liveaccess.Mode
	Targets []liveaccess.ProfileTarget
}

// Version changes with everything a write of the setting replaces.
func (s AccessSetting) Version() string {
	// Marshal cannot fail: the setting holds strings, numbers and booleans.
	data, _ := json.Marshal(s)
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

// AccessSettingWrite is a whole new setting.
type AccessSettingWrite struct {
	Follows bool
	Mode    liveaccess.Mode
	Targets []liveaccess.Target
	// OpenUnrated lets a limited profile also watch programs without a
	// rating on channels the conversion carried over (ProfileTarget.Strict).
	// Without it, a target that stays is as strict as it was.
	OpenUnrated bool
}

// LiveAccessSetting reads a subject's setting. ErrNotFound when the subject
// does not exist, ErrAccessNotSettable when it has none.
func (r *Repository) LiveAccessSetting(ctx context.Context, subject AccessSubject) (AccessSetting, error) {
	var out AccessSetting
	// The mode and the targets of one moment.
	err := r.snapshot(ctx, func(tx *Repository) (err error) {
		out, err = tx.liveAccessSetting(ctx, subject)
		return err
	})
	return out, err
}

func (r *Repository) liveAccessSetting(ctx context.Context, subject AccessSubject) (AccessSetting, error) {
	out := AccessSetting{Subject: subject}
	var mode *string
	settable := true
	var err error
	switch subject.Kind {
	case AccessSubjectGroup:
		err = r.db.QueryRow(ctx, `SELECT live_access FROM access_groups WHERE id = $1`, subject.GroupID).Scan(&mode)
	case AccessSubjectUser:
		err = r.db.QueryRow(ctx, `SELECT live_access, role IS DISTINCT FROM 'admin', COALESCE(access_group_id, 0) FROM users WHERE id = $1`, subject.UserID).
			Scan(&mode, &settable, &out.GroupID)
		if out.Follows = mode == nil; !out.Follows {
			out.GroupID = 0
		}
	case AccessSubjectProfile:
		var limits access.MaturityLimits
		var child bool
		err = r.db.QueryRow(ctx, `
			SELECT is_child, COALESCE(max_content_rating, ''), COALESCE(max_advisory_age, 0), require_advisory_age
			FROM user_profiles WHERE user_id = $1 AND id = $2`, subject.UserID, subject.ProfileID).
			Scan(&child, &limits.MaxContentRating, &limits.MaxAdvisoryAge, &limits.RequireAdvisoryAge)
		settable = liveaccess.IsLimited(child, limits)
	default:
		return AccessSetting{}, ErrNotFound
	}
	switch {
	case err != nil:
		return AccessSetting{}, storeError(err)
	case !settable:
		return AccessSetting{}, ErrAccessNotSettable
	case mode != nil:
		out.Mode = liveaccess.Mode(*mode)
	}
	if out.GroupID != 0 {
		group, err := r.liveAccessSetting(ctx, AccessSubject{Kind: AccessSubjectGroup, GroupID: out.GroupID})
		if err != nil {
			return AccessSetting{}, err
		}
		out.GroupVersion = group.Version()
	}
	rows, err := queryAll(ctx, r.db, pgx.RowToStructByPos[storedTarget], `
		SELECT COALESCE(t.access_group_id, 0), COALESCE(t.user_id, 0), COALESCE(t.profile_id, ''), `+targetMembersSQL+`
		FROM tv_access_targets t
		WHERE COALESCE(t.access_group_id, 0) = $1 AND COALESCE(t.user_id, 0) = $2 AND COALESCE(t.profile_id, '') = $3`, subject.args()...)
	if err != nil {
		return AccessSetting{}, err
	}
	for _, t := range rows {
		out.Targets = append(out.Targets, liveaccess.ProfileTarget{Target: t.target(), Strict: t.Strict})
	}
	slices.SortFunc(out.Targets, func(a, b liveaccess.ProfileTarget) int { return liveaccess.CompareTargets(a.Target, b.Target) })
	return out, nil
}

// ReplaceLiveAccessSetting makes in the subject's whole setting, in r's
// transaction. guard sees the setting under the subject's lock and may refuse
// the write. It is to be called within Reviewed.
func (r *Repository) ReplaceLiveAccessSetting(ctx context.Context, subject AccessSubject, in AccessSettingWrite, byUserID int,
	guard func(current AccessSetting) error) (before, after AccessSetting, err error) {
	if err := r.lockSubject(ctx, subject); err != nil {
		return AccessSetting{}, AccessSetting{}, err
	}
	if before, err = r.LiveAccessSetting(ctx, subject); err != nil {
		return AccessSetting{}, AccessSetting{}, err
	}
	if guard != nil {
		if err := guard(before); err != nil {
			return AccessSetting{}, AccessSetting{}, err
		}
	}
	if err := r.checkAccessSetting(ctx, subject, &in, len(before.Targets)); err != nil {
		return AccessSetting{}, AccessSetting{}, err
	}
	switch subject.Kind {
	case AccessSubjectGroup:
		err = exec(ctx, r.db, `UPDATE access_groups SET live_access = $2 WHERE id = $1`, subject.GroupID, string(in.Mode))
	case AccessSubjectUser:
		var mode *string
		if !in.Follows {
			mode = new(string(in.Mode))
		}
		err = exec(ctx, r.db, `UPDATE users SET live_access = $2 WHERE id = $1`, subject.UserID, mode)
	}
	if err != nil {
		return AccessSetting{}, AccessSetting{}, err
	}
	if err := r.writeAccessTargets(ctx, subject, in, byUserID); err != nil {
		return AccessSetting{}, AccessSetting{}, err
	}
	after, err = r.LiveAccessSetting(ctx, subject)
	return before, after, err
}

// checkAccessSetting refuses what cannot be set, a target at its place
// (*AccessTargetError), and settles in: a setting with nothing chosen is none.
func (r *Repository) checkAccessSetting(ctx context.Context, subject AccessSubject, in *AccessSettingWrite, held int) error {
	switch {
	case subject.Kind == AccessSubjectProfile:
		if in.Mode != "" || in.Follows {
			return &FieldError{Field: "mode", Detail: "a profile has chosen channels only"}
		}
	case in.Follows:
		if subject.Kind != AccessSubjectUser || in.Mode != "" {
			return &FieldError{Field: "mode", Detail: "only an account follows its access group"}
		}
	case in.Mode != liveaccess.ModeAll && in.Mode != liveaccess.ModeChosen && in.Mode != liveaccess.ModeNone:
		return &FieldError{Field: "mode", Detail: "must be all, chosen or none"}
	}
	if subject.Kind != AccessSubjectProfile && in.Mode != liveaccess.ModeChosen && len(in.Targets) > 0 {
		return &FieldError{Field: "targets", Detail: "only go with chosen channels"}
	}
	if in.Mode == liveaccess.ModeChosen && len(in.Targets) == 0 {
		in.Mode = liveaccess.ModeNone
	}
	if most := max(MaxAccessTargets, held); len(in.Targets) > most {
		return &AccessTargetError{Index: most, Detail: fmt.Sprintf("at most %d", most)}
	}
	var sources, collections, channels []string
	seen := make(map[liveaccess.Target]struct{}, len(in.Targets))
	for i, t := range in.Targets {
		if detail := accessTargetError(subject, t); detail != "" {
			return &AccessTargetError{Index: i, Detail: detail}
		}
		if _, twice := seen[t]; twice {
			return &AccessTargetError{Index: i, Detail: "is given twice"}
		}
		seen[t] = struct{}{}
		sources, collections, channels = append(sources, t.SourceID), append(collections, t.CollectionID), append(channels, t.ChannelID)
	}
	found, err := queryAll(ctx, r.db, pgx.RowTo[string], `
		SELECT 's' || id FROM tv_sources WHERE id = ANY ($1) AND id <> $4
		UNION ALL SELECT 'c' || id FROM tv_collections WHERE id = ANY ($2)
		UNION ALL SELECT 'h' || id FROM tv_channels WHERE id = ANY ($3)`, textArray(sources), textArray(collections), textArray(channels), ScheduledSourceID)
	if err != nil {
		return err
	}
	exists := idSet(found)
	for i, t := range in.Targets {
		for _, named := range [][3]string{{"s", t.SourceID, "names no source"}, {"c", t.CollectionID, "names no collection"}, {"h", t.ChannelID, "names no channel"}} {
			if _, ok := exists[named[0]+named[1]]; named[1] != "" && !ok {
				return &AccessTargetError{Index: i, Detail: named[2]}
			}
		}
	}
	return nil
}

// accessTargetError says what is wrong with the members t sets, or "".
func accessTargetError(subject AccessSubject, t liveaccess.Target) string {
	want := liveaccess.Target{Kind: t.Kind}
	switch t.Kind {
	case liveaccess.TargetVirtual:
	case liveaccess.TargetSource:
		want.SourceID = t.SourceID
	case liveaccess.TargetSourceGroup:
		want.SourceID, want.Group = t.SourceID, t.Group
		if t.Group == "" || len(t.Group) > MaxFollowGroupBytes {
			return fmt.Sprintf("needs a playlist group of at most %d bytes", MaxFollowGroupBytes)
		}
	case liveaccess.TargetCollection:
		want.CollectionID = t.CollectionID
	case liveaccess.TargetChannel:
		want.ChannelID = t.ChannelID
	default:
		return "unknown kind"
	}
	switch {
	case want != t:
		return "names more than its kind takes"
	case t.Kind != liveaccess.TargetVirtual && t.SourceID+t.CollectionID+t.ChannelID == "":
		return "names nothing"
	case subject.Kind == AccessSubjectProfile && t.Kind != liveaccess.TargetCollection && t.Kind != liveaccess.TargetChannel:
		return "a profile has collections and single channels only"
	}
	return ""
}

// writeAccessTargets applies both differences at once. A target that stays
// keeps who gave it, when, and that it is strict, unless the write opens it.
func (r *Repository) writeAccessTargets(ctx context.Context, subject AccessSubject, in AccessSettingWrite, byUserID int) error {
	n := len(in.Targets)
	kinds, sources, groups, collections, channels := make([]string, n), make([]string, n), make([]string, n), make([]string, n), make([]string, n)
	for i, t := range in.Targets {
		kinds[i], sources[i], groups[i], collections[i], channels[i] = string(t.Kind), t.SourceID, t.Group, t.CollectionID, t.ChannelID
	}
	return exec(ctx, r.db, `
		WITH wanted(target, src, grp, coll, chan) AS (
			SELECT * FROM unnest($4::text[], $5::text[], $6::text[], $7::text[], $8::text[])
		), held AS (
			SELECT id, target, COALESCE(source_id, '') AS src, COALESCE(source_group, '') AS grp,
				COALESCE(collection_id, '') AS coll, COALESCE(channel_id, '') AS chan
			FROM tv_access_targets
			WHERE COALESCE(access_group_id, 0) = $1 AND COALESCE(user_id, 0) = $2 AND COALESCE(profile_id, '') = $3
		), removed AS (
			DELETE FROM tv_access_targets WHERE id IN (SELECT id FROM held WHERE (target, src, grp, coll, chan) NOT IN (SELECT * FROM wanted))
		), opened AS (
			UPDATE tv_access_targets SET strict = false
			WHERE $10 AND strict AND id IN (SELECT id FROM held WHERE (target, src, grp, coll, chan) IN (SELECT * FROM wanted))
		)
		INSERT INTO tv_access_targets (access_group_id, user_id, profile_id, target, source_id, source_group, collection_id, channel_id, granted_by_user_id)
		SELECT NULLIF($1, 0), NULLIF($2, 0), NULLIF($3, ''), target, NULLIF(src, ''), NULLIF(grp, ''), NULLIF(coll, ''), NULLIF(chan, ''), $9
		FROM (SELECT * FROM wanted EXCEPT SELECT target, src, grp, coll, chan FROM held) added`,
		append(subject.args(), kinds, sources, groups, collections, channels, byUserID, in.OpenUnrated)...)
}

// AllowCollectionChannels answers for channels that wait in a collection for
// limited profiles. It is to be called within Reviewed. A channel the
// collection doesn't have through a playlist group is a *FieldError.
func (r *Repository) AllowCollectionChannels(ctx context.Context, collectionID string, channelIDs []string) error {
	// The collection's row, so its contents stay as they are checked.
	if _, err := queryOne(ctx, r.db, pgx.RowTo[string], `SELECT id FROM tv_collections WHERE id = $1 FOR UPDATE`, collectionID); err != nil {
		return err
	}
	if err := r.holdChannelGroups(ctx, channelIDs); err != nil {
		return err
	}
	followed, err := queryAll(ctx, r.db, pgx.RowTo[string], `
		SELECT c.id FROM tv_channels c JOIN tv_collection_groups g ON g.source_id = c.source_id AND g.source_group COLLATE "C" = c.source_group COLLATE "C"
		WHERE g.collection_id = $1 AND c.id = ANY ($2)
			AND NOT EXISTS (SELECT FROM tv_collection_left_out x WHERE x.collection_id = g.collection_id AND x.channel_id = c.id)`, collectionID, channelIDs)
	if err != nil {
		return err
	}
	has := idSet(followed)
	for i, id := range channelIDs {
		if _, ok := has[id]; !ok {
			return &FieldError{Field: fmt.Sprintf("channel_ids[%d]", i), Detail: "is not a channel the collection has from a playlist group"}
		}
	}
	return exec(ctx, r.db, `
		INSERT INTO tv_collection_allowed (collection_id, channel_id, source_group)
		SELECT $1, id, source_group FROM tv_channels WHERE id = ANY ($2)
		ON CONFLICT (collection_id, channel_id) DO UPDATE SET source_group = EXCLUDED.source_group`, collectionID, channelIDs)
}

// LiveAccessSettingIn is LiveAccessSetting and the state it is part of, both
// of one moment.
func (r *Repository) LiveAccessSettingIn(ctx context.Context, subject AccessSubject, facts AccessFacts) (setting AccessSetting, state *AccessState, err error) {
	err = r.snapshot(ctx, func(tx *Repository) error {
		if setting, err = tx.liveAccessSetting(ctx, subject); err != nil {
			return err
		}
		state, err = tx.LoadAccessState(ctx, facts)
		return err
	})
	return setting, state, err
}
