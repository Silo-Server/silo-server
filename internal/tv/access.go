package tv

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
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
//  3. The access mode (tv.access_mode). In AccessEveryone it passes. In
//     AccessRestricted it passes for an administrator's profiles, and for
//     any other profile only for a channel one of its allowances reaches:
//     an allowance of its account's access group, of its account, or of the
//     profile itself, naming every channel, the channel's source, the
//     channel's group of that source, or a collection that holds the
//     channel. A profile with no allowance reaches nothing. It lifts no rule
//     below, an administrator's profiles included (viewer.reaches).
//  4. Child profiles. A child profile sees a channel only when the channel is
//     in a collection allowed to that profile itself (a grant). No grant, no
//     channel; an allowance of its account or group, or of every channel or
//     a source, is none (viewer.mayReachChannel).
//  5. The channel's rating. A channel that carries a rating is hidden from a
//     profile whose ceiling does not admit it. A rating that cannot be read is
//     not admitted. A grant does not lift this (viewer.admitsChannelRating).
//  6. The slot. A channel the profile sees shows a slot only when:
//     a. a scheduled slot's file exists, is not marked missing, and passes
//     the catalog's whole policy for the profile: library access, rating,
//     advisory age, title allowances and the playback quality ceiling, as
//     playback start applies them (Repository.playableFileIDs). A grant
//     never lifts any of it.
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
	// admin is an administrator's profile, which rule 3 always passes.
	admin bool
	// restricted is the access mode the read found: AccessRestricted.
	restricted bool
	// noLive is an account that may have neither a reserved nor a conditional
	// live stream (part of rule 3): it reaches no live channel.
	noLive bool
	limits access.MaturityLimits
	// filter is the profile's catalog access, built from the scope exactly as
	// the catalog and playback handlers build theirs.
	filter           catalog.AccessFilter
	favorites        map[string]struct{}
	hidden           map[string]struct{}
	hiddenChannels   map[string]struct{}
	serverHidden     bool
	canCreate        bool
	personal         []personalListing
	scheduleRevision string
	// granted are the collections allowed to the profile itself: its
	// grants (rule 4, and see admitsLiveSlot).
	granted map[string]struct{}
	// reach is what rule 3 lets the profile reach, nil when the rule passes
	// every channel: in AccessEveryone, for an administrator, and for a
	// profile allowed every channel.
	reach *reach
	// A cached view discards the temporary allowance maps. These stamps
	// let a tune or socket verify its inputs against a fresh snapshot.
	allowances [sha256.Size]byte
	generation string
}

// reach is the union of a profile's allowances in AccessRestricted (rule 3).
type reach struct {
	sources     map[string]struct{}
	groups      map[sourceGroup]struct{}
	collections map[string]struct{}
}

// sourceGroup is a group of a live source as the source stores its text.
type sourceGroup struct{ source, group string }

// reaches is rule 3 for one channel. inCollection says whether the channel
// is in one of reach's collections.
func (v viewer) reaches(channel *Channel, inCollection bool) bool {
	if v.noLive && channel.isLive() {
		return false
	}
	if v.reach == nil || inCollection {
		return true
	}
	if _, ok := v.reach.sources[channel.SourceID]; ok {
		return true
	}
	_, ok := v.reach.groups[sourceGroup{channel.SourceID, channel.SourceGroup}]
	return ok && channel.SourceGroup != ""
}

// limitedByAccess reports a profile that may reach no channel at all: a
// child, whom only grants admit (rule 4), and in AccessRestricted any
// profile but an administrator's, whose allowances decide what it reaches
// (rule 3), an allowance of every channel included, and one whose account may
// have no live stream. Such a profile may use TV only while it sees at least
// one channel.
func (v viewer) limitedByAccess() bool { return v.isChild || v.noLive || (v.restricted && !v.admin) }

// noLiveSQL is whether account u, of access group ag, may have no live stream:
// it has no reserved one, which only the account sets, and its other count
// comes to 0 (access.ApplyGroupPolicy, whose default for an account in no
// group this is).
const noLiveSQL = `(u.reserved_live_streams = 0
	AND COALESCE(u.conditional_live_streams, ag.conditional_live_streams, -1) = 0)`

// loadViewer applies rule 1. ok is false when the scope names no profile or
// the profile is not one of the scope's account; such a viewer sees nothing.
// The profile row, not the caller, says whether the profile is a child:
// access.Scope carries no child flag (it would change the access fingerprint
// socket tickets and progress snapshots hash).
func (r *Repository) loadViewer(ctx context.Context, scope access.Scope) (v viewer, ok bool, err error) {
	if scope.ProfileID == "" {
		return viewer{}, false, nil
	}
	var favorites, hidden, granted, hiddenChannels []string
	var private []byte
	var scheduleRevision string
	var enabled bool
	var allowances []byte
	// One statement in either mode: the allowances are read only in
	// AccessRestricted and only for a profile that is not an
	// administrator's (a subquery in a CASE branch not taken is not run).
	err = r.db.QueryRow(ctx, `
		WITH mode AS (SELECT `+restrictedSQL+` AS restricted)
		SELECT p.is_child, u.role = 'admin', `+noLiveSQL+`, mode.restricted, (`+lineupGenerationSQL+`),
			u.enabled AND EXISTS(SELECT FROM server_settings WHERE key='tv.enabled' AND value='true')
				AND EXISTS(SELECT FROM server_settings WHERE key='tv.personal_channels_enabled' AND value='true'),
			EXISTS(SELECT FROM tv_profile_lineups h WHERE h.user_id=p.user_id AND h.profile_id=p.id AND NOT show_server_channels),
			ARRAY(SELECT h.channel_id FROM tv_profile_hidden_channels h WHERE h.user_id=p.user_id AND h.profile_id=p.id),
			(SELECT json_agg(json_build_object('id',c.id,'name',c.name,'favorite',c.favorite,'revision',c.revision)
				ORDER BY c.created_at DESC,c.id) FROM tv_personal_channels c
				WHERE c.user_id=p.user_id AND c.profile_id=p.id AND c.build_state='ready'
					AND c.built_revision=c.revision AND c.built_policy=$3),
			COALESCE((SELECT string_agg(concat_ws(':',id,revision,build_state,schedule_revision),',' ORDER BY id)
			FROM tv_personal_channels WHERE user_id=p.user_id AND profile_id=p.id),''),
			ARRAY(SELECT f.channel_id FROM tv_profile_favorites f WHERE f.user_id = p.user_id AND f.profile_id = p.id),
			ARRAY(SELECT h.collection_id FROM tv_profile_hidden_collections h WHERE h.user_id = p.user_id AND h.profile_id = p.id),
			ARRAY(SELECT g.collection_id FROM tv_access_allowances g
				WHERE g.user_id = p.user_id AND g.profile_id = p.id AND g.target = 'collection'),
			CASE WHEN mode.restricted AND u.role IS DISTINCT FROM 'admin' THEN
				(SELECT COALESCE(json_agg(json_build_array(a.target, a.source_id, a.source_group, a.collection_id) ORDER BY a.id), '[]')
				FROM tv_access_allowances a
				WHERE (a.access_group_id = u.access_group_id)
					OR (a.user_id = p.user_id AND a.profile_id IS NULL)
					OR (a.user_id = p.user_id AND a.profile_id = p.id))
			END
		FROM user_profiles p JOIN users u ON u.id = p.user_id
			LEFT JOIN access_groups ag ON ag.id = u.access_group_id AND u.role IS DISTINCT FROM 'admin', mode
		WHERE p.user_id = $1 AND p.id = $2`, scope.UserID, scope.ProfileID, personalPolicy(scope)).
		Scan(&v.isChild, &v.admin, &v.noLive, &v.restricted, &v.generation, &enabled, &v.serverHidden, &hiddenChannels, &private, &scheduleRevision, &favorites, &hidden, &granted, &allowances)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return viewer{}, false, nil
		}
		return viewer{}, false, storeError(err)
	}
	if allowances != nil {
		v.allowances = sha256.Sum256(allowances)
		if v.reach, err = reachOf(allowances); err != nil {
			return viewer{}, false, err
		}
	}
	v.userID, v.profileID = scope.UserID, scope.ProfileID
	v.hiddenChannels = idSet(hiddenChannels)
	// reach is nil for Everyone, administrators and effective all-channel
	// allowances. Live stream capacity has no bearing on scheduled content.
	v.canCreate = enabled && !v.isChild && v.reach == nil && !serverOnly(ctx)
	if v.canCreate && scheduleRevision != "" {
		v.scheduleRevision = fmt.Sprintf("%x", sha256.Sum256([]byte(scheduleRevision)))
	}
	if v.canCreate && len(private) > 0 {
		if err := json.Unmarshal(private, &v.personal); err != nil {
			return viewer{}, false, fmt.Errorf("tv: read personal lineup: %w", err)
		}
	}
	v.limits = scope.MaturityLimits
	v.filter = catalog.AccessFilter{
		AllowedLibraryIDs:  scope.AllowedLibraryIDs,
		DisabledLibraryIDs: scope.DisabledLibraryIDs,
		MaturityLimits:     scope.MaturityLimits,
		MaxPlaybackQuality: scope.MaxPlaybackQuality,
		UserID:             scope.UserID,
		ProfileID:          scope.ProfileID,
	}
	v.favorites, v.hidden, v.granted = idSet(favorites), idSet(hidden), idSet(granted)
	return v, true, nil
}

// mayReachChannel is rule 4. granted says whether the channel is in a
// collection granted to the profile.
func (v viewer) mayReachChannel(granted bool) bool {
	return !v.isChild || granted
}

// admitsChannelRating is rule 5. A channel with no rating of its own is not
// restricted by it: each slot is still decided on its own. Any other text has
// to resolve to an age at or under the ceiling, so a rating no ladder
// recognizes, an explicit "not rated" and a ceiling that resolves to no age
// all hide the channel from a profile with a ceiling.
func (v viewer) admitsChannelRating(channel *Channel) bool {
	return channel.ContentRating == "" || access.RatingAllowed(channel.ContentRating, v.limits.MaxContentRating)
}

// timeshiftAllowed reports whether the profile may seek behind live. A child
// profile and a profile with any maturity limit get the newest segments only:
// a program the profile may not watch could still be in the window.
func (v viewer) timeshiftAllowed() bool {
	return !v.isChild && !v.limits.Active()
}

// admitsSlot is rule 6 for one slot of a channel the profile sees. playable
// holds the scheduled files of the window that passed the catalog's policy
// (see playableFileIDs); granted is as for mayReachChannel.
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
// no advisory age is denied every live slot unless an administrator granted
// it the channel's collection.
//
// Rating: the channel's rating and the slot's are each compared with the
// profile's ceiling, so the stricter decides. A rating that cannot be read is
// denied, and so is every slot under a ceiling that resolves to no age. A
// slot with no rating of its own, and a placeholder slot, is decided by the
// channel's rating: a channel an administrator rated within the ceiling
// admits it. Only when the channel has no rating either is the slot unrated,
// and then it is allowed when the server allows unrated content or the
// channel is in a granted collection.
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
