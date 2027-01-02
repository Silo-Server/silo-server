package tv

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
	"unsafe"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/tv/liveaccess"
)

// What a profile may see and tune is decided here, by these rules in this
// order. The first rule that denies wins, a later rule never lifts an earlier
// one, and a rule whose input is unknown or unreadable denies: a read that
// fails makes the whole call fail, it never yields a partial answer.
//
//  1. The profile. The scope must name a profile, and that profile must be a
//     row of the scope's account. A scope without a profile, or a profile id
//     of another account, sees nothing (loadViewer).
//  2. The channel's state. A channel that is disabled, no longer present, or
//     whose source is disabled is not in any projection; it looks the same as
//     a channel that does not exist (ChannelFilter.EnabledOnly).
//  3. Live access (package liveaccess). An administrator's account has every
//     channel; any other has what its own setting or, without one, its access
//     group's reaches: every channel, no channel, or those its targets name.
//     An account with neither has none.
//  4. Limited profiles: children, and profiles with a rating limit or a
//     required advisory age on their row. Of their account's channels they
//     have the virtual ones whose rating their limit admits, and what an
//     administrator added to the profile itself, less what waits.
//  5. The channel's rating. A channel that carries a rating is hidden from a
//     profile whose ceiling does not admit it. A rating that cannot be read is
//     not admitted. Nothing added to the profile lifts this.
//  6. The slot. A channel the profile sees shows a slot only when:
//     a. a scheduled slot's file exists, is not marked missing, and passes
//     the catalog's whole policy for the profile: library access, rating,
//     advisory age, title allowances and the playback quality ceiling, as
//     playback start applies them (Repository.playableFileIDs), with the
//     limit Live gives a child that has none, which leaves titles without
//     a rating to the library. Nothing added to the
//     profile lifts any of it.
//     b. a live slot passes the advisory-age rule and then the rating rule
//     (viewer.admitsLiveSlot), where a slot without a rating of its own
//     takes the channel's.
//     c. a slot of any other origin is denied.
//
// A profile's own hidden collections are not access: see lineup.
//
// A slot that fails rule 6 is not reported as denied. The guide and tune show
// the time as unavailable, exactly as they show time with nothing scheduled.
// The time itself still shows: see GuideWindow for what a profile can and
// cannot read from it.

// UnavailableReason says why a stretch of a channel's timeline has nothing
// the profile can play. It is a machine-readable code, never interface text.
type UnavailableReason string

// UnavailableNoProgram is the one reason scheduled channels have: nothing is
// scheduled, the scheduled file is gone, or the profile may not play it. The
// three are deliberately not told apart.
const UnavailableNoProgram UnavailableReason = "no_program"

// viewer is the profile a projection is for: who it is, what limits it, and
// its own TV state.
type viewer struct {
	userID    int
	profileID string
	isChild   bool
	// admin is an administrator's profile, whose account has every channel.
	admin bool
	// noStreams is an account that may have neither a reserved nor a
	// conditional live stream. It decides nothing about what is seen.
	noStreams bool
	// limited is a profile with access of its own (rule 4), which its row
	// decides and never the scope: an administrator could not add a channel
	// for a limit that only a policy sets.
	limited bool
	// setting is what its account has (rule 3), and targets what was added
	// to the profile itself, which count only while it is limited.
	setting liveaccess.Setting
	targets []liveaccess.ProfileTarget
	// limits are the scope's, with the rating limit Live applies
	// (liveaccess.Ceiling).
	limits access.MaturityLimits
	// filter is the profile's catalog access, built from the scope exactly as
	// the catalog and playback handlers build theirs.
	filter    catalog.AccessFilter
	favorites map[string]struct{}
	hidden    map[string]struct{}
	// generation is the lineup generation its read saw.
	generation string
}

// seesAll reports a profile that sees every channel, whatever the channels
// are: nothing has to be worked out for it.
func (v viewer) seesAll() bool {
	return !v.limited && v.setting.Mode == liveaccess.ModeAll && !access.HasCeiling(v.limits.MaxContentRating) && !v.limits.HidesUnadvised()
}

// access is what the viewer has of the channels of x, by rules 3 to 5.
func (v viewer) access(x *liveaccess.Index) liveaccess.Access {
	return x.Profile(x.Reach(v.setting), liveaccess.Profile{Child: v.isChild, Limited: v.limited, Limits: v.limits, Targets: v.targets})
}

// targetBytes is what the viewer's targets hold, for the lineup cache's count.
func (v viewer) targetBytes() int {
	size := 0
	for _, t := range v.setting.Targets {
		size += targetBytes(t)
	}
	for _, t := range v.targets {
		size += targetBytes(t.Target)
	}
	return size
}

func targetBytes(t liveaccess.Target) int {
	return int(unsafe.Sizeof(t)) + len(t.SourceID) + len(t.Group) + len(t.CollectionID) + len(t.ChannelID)
}

// named are the collections the viewer's account or the viewer was given.
func (v viewer) named() map[string]struct{} {
	out := map[string]struct{}{}
	for _, t := range v.setting.Targets {
		if t.Kind == liveaccess.TargetCollection {
			out[t.CollectionID] = struct{}{}
		}
	}
	for _, t := range v.targets {
		if t.Kind == liveaccess.TargetCollection {
			out[t.CollectionID] = struct{}{}
		}
	}
	return out
}

// loadViewer applies rule 1. ok is false when the scope names no profile or
// the profile is not one of the scope's account; such a viewer sees nothing.
// The profile row, not the caller, says whether the profile is a child:
// access.Scope carries no child flag (it would change the access fingerprint
// socket tickets and progress snapshots hash).
func (r *Repository) loadViewer(ctx context.Context, scope access.Scope) (v viewer, ok bool, err error) {
	if scope.ProfileID == "" {
		return viewer{}, false, nil
	}
	var favorites, hidden []string
	var mode *string
	var row access.MaturityLimits
	var targets []storedTarget
	err = r.db.QueryRow(ctx, `
		SELECT p.is_child, COALESCE(p.max_content_rating, ''), COALESCE(p.max_advisory_age, 0), p.require_advisory_age,
			u.role IS NOT DISTINCT FROM 'admin', COALESCE(u.live_access, ag.live_access),
			u.reserved_live_streams = 0 AND COALESCE(u.conditional_live_streams, ag.conditional_live_streams, -1) = 0, (`+lineupGenerationSQL+`),
			ARRAY(SELECT f.channel_id FROM tv_profile_favorites f WHERE f.user_id = p.user_id AND f.profile_id = p.id),
			ARRAY(SELECT h.collection_id FROM tv_profile_hidden_collections h WHERE h.user_id = p.user_id AND h.profile_id = p.id),
			(SELECT COALESCE(json_agg(json_build_object('GroupID', COALESCE(t.access_group_id, 0), 'ProfileID', COALESCE(t.profile_id, ''), 'Kind', t.target,
					'SourceID', COALESCE(t.source_id, ''), 'Group', COALESCE(t.source_group, ''), 'Coll', COALESCE(t.collection_id, ''),
					'ChannelID', COALESCE(t.channel_id, ''), 'Strict', t.strict) ORDER BY t.id), '[]')
				FROM tv_access_targets t
				WHERE (t.access_group_id = u.access_group_id AND u.live_access IS NULL)
					OR (t.user_id = p.user_id AND t.profile_id IS NULL AND u.live_access IS NOT NULL)
					OR (t.user_id = p.user_id AND t.profile_id = p.id))
		FROM user_profiles p JOIN users u ON u.id = p.user_id
			LEFT JOIN access_groups ag ON ag.id = u.access_group_id
		WHERE p.user_id = $1 AND p.id = $2`, scope.UserID, scope.ProfileID).
		Scan(&v.isChild, &row.MaxContentRating, &row.MaxAdvisoryAge, &row.RequireAdvisoryAge, &v.admin, &mode, &v.noStreams, &v.generation, &favorites, &hidden, &targets)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return viewer{}, false, nil
		}
		return viewer{}, false, storeError(err)
	}
	v.limited = liveaccess.IsLimited(v.isChild, row)
	v.setting.Mode = liveaccess.ModeNone
	switch {
	case v.admin:
		v.setting.Mode = liveaccess.ModeAll
	case mode != nil:
		v.setting.Mode = liveaccess.Mode(*mode)
	}
	for _, t := range targets {
		switch {
		case t.ProfileID != "":
			if v.limited {
				v.targets = append(v.targets, liveaccess.ProfileTarget{Target: t.target(), Strict: t.Strict})
			}
		case v.setting.Mode == liveaccess.ModeChosen:
			v.setting.Targets = append(v.setting.Targets, t.target())
		}
	}
	v.userID, v.profileID = scope.UserID, scope.ProfileID
	v.limits = scope.MaturityLimits
	v.limits.MaxContentRating = liveaccess.Ceiling(v.isChild, row.MaxContentRating, scope.MaxContentRating)
	v.filter = catalog.AccessFilter{
		AllowedLibraryIDs:  scope.AllowedLibraryIDs,
		DisabledLibraryIDs: scope.DisabledLibraryIDs,
		MaturityLimits:     v.limits,
		MaxPlaybackQuality: scope.MaxPlaybackQuality,
		UserID:             scope.UserID,
		ProfileID:          scope.ProfileID,
	}
	if !access.HasCeiling(scope.MaxContentRating) {
		// A child's library without a limit shows titles without a rating. The
		// limit Live gives it closes the rated ones above it only.
		v.filter.AllowUnratedContent = true
	}
	v.favorites, v.hidden = idSet(favorites), idSet(hidden)
	return v, true, nil
}

// timeshiftAllowed reports whether the profile may seek behind live. A child
// profile and a profile with any maturity limit get the newest segments only:
// a program the profile may not watch could still be in the window.
func (v viewer) timeshiftAllowed() bool {
	return !v.isChild && !v.limits.Active()
}

// admitsSlot is rule 6 for one slot of a channel the profile sees. playable
// holds the scheduled files of the window that passed the catalog's policy
// (see playableFileIDs); granted says whether the channel was added to a limited
// profile by a target that opens unrated programs (liveaccess.Access.Granted).
func (v viewer) admitsSlot(channel Channel, granted bool, slot Program, playable map[int]playableFile) bool {
	switch slot.Origin {
	case ProgramOriginScheduled:
		if slot.FileID == nil {
			return false
		}
		_, ok := playable[*slot.FileID]
		return ok
	case ProgramOriginXMLTV, ProgramOriginPlaceholder:
		return v.admitsLiveSlot(channel, granted, slot)
	default:
		return false
	}
}

// admitsLiveSlot is rule 6b: the design's advisory-age rule, then its rating
// rule.
//
// Advisory age: guide data carries none, so a profile that hides titles with
// no advisory age is denied every live slot unless an administrator added the
// channel to it.
//
// Rating: the channel's rating and the slot's are each compared with the
// profile's ceiling, so the stricter decides. A rating that cannot be read is
// denied, and so is every slot under a ceiling that resolves to no age. A
// slot with no rating of its own, and a placeholder slot, is decided by the
// channel's rating: a channel an administrator rated within the ceiling
// admits it. Only when the channel has no rating either is the slot unrated,
// and then it is allowed when the server allows unrated content or the
// channel was added to the profile.
//
// This is the one rule for what a profile with a limit may watch of a live
// channel (docs/architecture/tv-live-contract.md, "Live TV access by group,
// account and profile"): the guide and tune apply it to each slot
// here, and the session part applies it to what is on air through
// admitsOnAir, so a slot the guide shows is one the profile can start, and
// one it shows as unavailable is one it cannot.
func (v viewer) admitsLiveSlot(channel Channel, granted bool, slot Program) bool {
	if v.limits.HidesUnadvised() && !granted {
		return false
	}
	if !access.HasCeiling(v.limits.MaxContentRating) {
		return true
	}
	ceiling, ok := access.AgeForCeiling(v.limits.MaxContentRating)
	if !ok {
		return false
	}
	// StoredRating reads a rating the way the catalog stores one: nil for no
	// rating, access.UnrecognizedRatingAge (above every ceiling) for text no
	// ladder recognizes.
	channelAge, slotAge := access.StoredRating(channel.ContentRating), access.StoredRating(slot.Rating)
	if channelAge != nil && *channelAge > *ceiling || slotAge != nil && *slotAge > *ceiling {
		return false
	}
	if slotAge != nil && slot.Origin != ProgramOriginPlaceholder || channelAge != nil {
		return true
	}
	return v.limits.AllowUnratedContent || granted
}

// admitsOnAir is admitsLiveSlot for the moment a session asks about: the
// program on air on a live channel, or nil when the guide has no row for
// now. No row is decided as a placeholder is, by the channel alone, so a
// missing guide refuses nothing by itself.
func (v viewer) admitsOnAir(channel Channel, granted bool, onAir *Program) bool {
	if onAir == nil {
		return v.admitsLiveSlot(channel, granted, Program{Origin: ProgramOriginPlaceholder})
	}
	return v.admitsLiveSlot(channel, granted, *onAir)
}

// playableFileIDs returns those of fileIDs the profile may play right now, in
// one query however many files are asked about, each with the id of the
// catalog item it is a file of: the episode, or the movie. It is the batch form of the
// check playback start makes on one file (PlaybackHandler.loadAuthorizedFile):
// the file exists and is not marked missing, the movie or the episode's
// series passes catalog.ItemRepository.EnsureAccessible (item library
// membership and maturity limits, title allowances included), and the file
// passes catalog.FileAllowedByAccess (its own library and the quality
// ceiling). Every predicate is rendered by the catalog's own builders; none
// is restated here. TestTVSlotsAndPlaybackStartAgreeDB runs this query and
// playback's check over the same files and scopes and fails when they differ,
// so a rule added to one has to reach the other.
//
// A file of an extra is not playable, linked to a title as well or not: no
// schedule picks one. That is stricter than playback, which authorizes an
// extra through its parent title.
func (r *Repository) playableFileIDs(ctx context.Context, filter catalog.AccessFilter, fileIDs []int) (map[int]playableFile, error) {
	playable := make(map[int]playableFile, len(fileIDs))
	// An empty, non-nil list of allowed libraries allows none.
	if len(fileIDs) == 0 || (filter.AllowedLibraryIDs != nil && len(filter.AllowedLibraryIDs) == 0) {
		return playable, nil
	}
	ids := make([]int64, len(fileIDs))
	for i, id := range fileIDs {
		ids[i] = int64(id)
	}
	statement, args := playableFileSQL(filter, "mf.id = ANY($1::bigint[])", []any{ids})
	rows, _ := r.db.Query(ctx, statement, args...)
	type file struct {
		ID      int
		Item    string
		Seconds int64
	}
	found, err := pgx.CollectRows(rows, pgx.RowToStructByPos[file])
	if err != nil {
		return nil, fmt.Errorf("tv: check file access: %w", err)
	}
	for _, f := range found {
		playable[f.ID] = playableFile{Item: f.Item, Duration: time.Duration(f.Seconds) * time.Second}
	}
	return playable, nil
}

// playableFileSQL applies one catalog policy to a batch of file ids and
// to a streamed guide slot. match is a predicate on mf.id.
func playableFileSQL(filter catalog.AccessFilter, match string, args []any) (string, []any) {
	conditions := []string{match, "mf.missing_since IS NULL", "mf.extra_id IS NULL"}
	fileAccess, args := catalog.MediaFileAccessSQL("mf", filter, args)
	conditions = append(conditions, fileAccess...)
	argIdx := len(args) + 1
	catalog.ApplyLibraryAccessFilter("mi.content_id", filter, &conditions, &args, &argIdx)
	catalog.ApplySectionAccessFilter("mi", filter, &conditions, &args, &argIdx)

	// mi is the item playback authorizes: an episode file's series, any
	// other file's own item. An episode file whose episode is gone joins to
	// nothing.
	return `
		SELECT mf.id, COALESCE(mf.episode_id, mf.content_id, '') AS item, COALESCE(mf.duration, 0) AS seconds
		FROM media_files mf
		LEFT JOIN episodes e ON e.content_id = mf.episode_id
		JOIN media_items mi ON mi.content_id = CASE WHEN mf.episode_id IS NULL THEN mf.content_id ELSE e.series_id END
		WHERE ` + strings.Join(conditions, " AND "), args
}

// playableFile is what the file check reads of a file the profile may play.
type playableFile struct {
	// Item is the catalog item the file plays: the episode, or the movie.
	Item string
	// Duration is the file's play time as the catalog has it now, which is
	// not always the length of a slot that was laid out for it: a slot that
	// started keeps its length when its file is replaced by a shorter one.
	// Zero or less when the catalog has none, which a caller reads as
	// unknown, never as a file with nothing in it.
	Duration time.Duration
}

func idSet(ids []string) map[string]struct{} {
	set := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		set[id] = struct{}{}
	}
	return set
}
