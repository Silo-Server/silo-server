package access

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/access/review"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
)

// Group is an access group with its admin-facing member count.
type Group struct {
	ID                         int64
	Revision                   int64
	Name                       string
	Description                string
	LibraryIDs                 []int
	MaxPlaybackQuality         string
	DownloadAllowed            bool
	DownloadTranscodeAllowed   bool
	TranscodeAllowed           bool
	AudioTranscodeAllowed      bool
	MaxStreams                 int
	ConditionalLiveStreams     int
	MaxTranscodes              int
	MaxRemoteStreamBitrateKbps int
	MaxLocalStreamBitrateKbps  int
	MaxProfiles                int
	AllowedPermissions         []string
	RequestsAllowed            bool
	IsDefault                  bool
	MemberCount                int
	CreatedAt                  time.Time
	UpdatedAt                  time.Time
}

// Policy returns the group's policy layer as consumed by ApplyGroupPolicy.
func (g Group) Policy() GroupPolicy {
	return GroupPolicy{
		ID:                         g.ID,
		LibraryIDs:                 cloneInts(g.LibraryIDs),
		MaxPlaybackQuality:         g.MaxPlaybackQuality,
		DownloadAllowed:            g.DownloadAllowed,
		DownloadTranscodeAllowed:   g.DownloadTranscodeAllowed,
		TranscodeAllowed:           g.TranscodeAllowed,
		AudioTranscodeAllowed:      g.AudioTranscodeAllowed,
		MaxStreams:                 g.MaxStreams,
		ConditionalLiveStreams:     g.ConditionalLiveStreams,
		MaxTranscodes:              g.MaxTranscodes,
		MaxRemoteStreamBitrateKbps: g.MaxRemoteStreamBitrateKbps,
		MaxLocalStreamBitrateKbps:  g.MaxLocalStreamBitrateKbps,
		MaxProfiles:                g.MaxProfiles,
		AllowedPermissions:         cloneStrings(g.AllowedPermissions),
		RequestsAllowed:            g.RequestsAllowed,
	}
}

// CreateGroupInput contains the required fields for creating an access group.
type CreateGroupInput struct {
	Name                       string
	Description                string
	LibraryIDs                 []int
	MaxPlaybackQuality         string
	DownloadAllowed            bool
	DownloadTranscodeAllowed   bool
	TranscodeAllowed           bool
	AudioTranscodeAllowed      bool
	MaxStreams                 int
	ConditionalLiveStreams     int
	MaxTranscodes              int
	MaxRemoteStreamBitrateKbps int
	MaxLocalStreamBitrateKbps  int
	MaxProfiles                int // 0 = DefaultMaxProfiles
	AllowedPermissions         []string
	RequestsAllowed            bool
	IsDefault                  bool
}

// UpdateGroupInput contains optional fields for updating an access group.
type UpdateGroupInput struct {
	Name                       *string
	Description                *string
	LibraryIDs                 *[]int
	MaxPlaybackQuality         *string
	DownloadAllowed            *bool
	DownloadTranscodeAllowed   *bool
	TranscodeAllowed           *bool
	AudioTranscodeAllowed      *bool
	MaxStreams                 *int
	ConditionalLiveStreams     *int
	MaxTranscodes              *int
	MaxRemoteStreamBitrateKbps *int
	MaxLocalStreamBitrateKbps  *int
	MaxProfiles                *int
	AllowedPermissions         *[]string
	RequestsAllowed            *bool
	IsDefault                  *bool
}

var (
	// ErrGroupNotFound reports that an access group does not exist.
	ErrGroupNotFound = errors.New("access group not found")
	// ErrGroupDuplicate reports a unique-name conflict.
	ErrGroupDuplicate = errors.New("access group already exists")
	// ErrDefaultGroupRequired reports an operation that would leave the server
	// without a default access group. New non-admin users are assigned to the
	// default group at creation, so losing it would create them ungrouped and
	// uncapped (the legacy per-user column defaults were retired).
	ErrDefaultGroupRequired = errors.New("a default access group is required")
)

// GroupStore persists access groups in Postgres.
type GroupStore struct {
	pool *pgxpool.Pool
}

// NewGroupStore creates a Postgres-backed access-group store.
func NewGroupStore(pool *pgxpool.Pool) *GroupStore {
	return &GroupStore{pool: pool}
}

const accessGroupSelectColumns = `g.id, g.name, g.description, g.library_ids, g.max_playback_quality,
	g.download_allowed, g.download_transcode_allowed, g.transcode_allowed, g.audio_transcode_allowed,
	g.max_streams, g.conditional_live_streams, g.max_transcodes, g.max_remote_stream_bitrate_kbps, g.max_local_stream_bitrate_kbps,
	g.max_profiles, g.allowed_permissions, g.requests_allowed, g.is_default, g.created_at, g.updated_at, g.configuration_revision`

type groupScanner interface {
	Scan(dest ...any) error
}

func scanGroup(row groupScanner) (*Group, error) {
	var g Group
	if err := row.Scan(
		&g.ID,
		&g.Name,
		&g.Description,
		&g.LibraryIDs,
		&g.MaxPlaybackQuality,
		&g.DownloadAllowed,
		&g.DownloadTranscodeAllowed,
		&g.TranscodeAllowed,
		&g.AudioTranscodeAllowed,
		&g.MaxStreams,
		&g.ConditionalLiveStreams,
		&g.MaxTranscodes,
		&g.MaxRemoteStreamBitrateKbps,
		&g.MaxLocalStreamBitrateKbps,
		&g.MaxProfiles,
		&g.AllowedPermissions,
		&g.RequestsAllowed,
		&g.IsDefault,
		&g.CreatedAt,
		&g.UpdatedAt,
		&g.Revision,
		&g.MemberCount,
	); err != nil {
		return nil, err
	}
	return &g, nil
}

func scanGroupPolicy(row groupScanner) (*GroupPolicy, error) {
	var p GroupPolicy
	if err := row.Scan(
		&p.ID,
		&p.LibraryIDs,
		&p.MaxPlaybackQuality,
		&p.DownloadAllowed,
		&p.DownloadTranscodeAllowed,
		&p.TranscodeAllowed,
		&p.AudioTranscodeAllowed,
		&p.MaxStreams,
		&p.ConditionalLiveStreams,
		&p.MaxTranscodes,
		&p.MaxRemoteStreamBitrateKbps,
		&p.MaxLocalStreamBitrateKbps,
		&p.MaxProfiles,
		&p.AllowedPermissions,
		&p.RequestsAllowed,
	); err != nil {
		return nil, err
	}
	return &p, nil
}

// List returns all access groups with member counts.
func (s *GroupStore) List(ctx context.Context) ([]Group, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT `+accessGroupSelectColumns+`, COUNT(u.id)::int AS member_count
		FROM access_groups g
		LEFT JOIN users u ON u.access_group_id = g.id
		GROUP BY g.id
		ORDER BY lower(g.name), g.id`)
	if err != nil {
		return nil, fmt.Errorf("listing access groups: %w", err)
	}
	defer rows.Close()

	groups := []Group{}
	for rows.Next() {
		group, err := scanGroup(rows)
		if err != nil {
			return nil, fmt.Errorf("scanning access group: %w", err)
		}
		groups = append(groups, *group)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterating access groups: %w", err)
	}
	return groups, nil
}

// Get returns one access group with its member count.
func (s *GroupStore) Get(ctx context.Context, id int64) (*Group, error) {
	group, err := scanGroup(s.pool.QueryRow(ctx, `
		SELECT `+accessGroupSelectColumns+`, COUNT(u.id)::int AS member_count
		FROM access_groups g
		LEFT JOIN users u ON u.access_group_id = g.id
		WHERE g.id = $1
		GROUP BY g.id`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrGroupNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("loading access group: %w", err)
	}
	return group, nil
}

// Create inserts a new access group.
func (s *GroupStore) Create(ctx context.Context, input CreateGroupInput) (*Group, error) {
	name := strings.TrimSpace(input.Name)
	if name == "" {
		return nil, fmt.Errorf("access group name is required")
	}
	maxProfiles := input.MaxProfiles
	if maxProfiles == 0 {
		maxProfiles = DefaultMaxProfiles
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning access group create: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockGroupWriters(ctx, tx); err != nil {
		return nil, err
	}
	var defaultAudits []*auditmutation.Entry
	if input.IsDefault {
		defaultAudits, err = clearPreviousDefaults(ctx, tx, 0, 201)
		if err != nil {
			return nil, err
		}
	}

	var id int64
	err = tx.QueryRow(ctx, `
		INSERT INTO access_groups (
			name, description, library_ids, max_playback_quality,
			download_allowed, download_transcode_allowed, transcode_allowed, audio_transcode_allowed,
			max_streams, conditional_live_streams, max_transcodes, max_remote_stream_bitrate_kbps, max_local_stream_bitrate_kbps,
			max_profiles, allowed_permissions, requests_allowed, is_default, live_access
		)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, 'chosen')
		RETURNING id`,
		name,
		input.Description,
		input.LibraryIDs,
		NormalizePlaybackQuality(input.MaxPlaybackQuality),
		input.DownloadAllowed,
		input.DownloadTranscodeAllowed,
		input.TranscodeAllowed,
		input.AudioTranscodeAllowed,
		input.MaxStreams,
		input.ConditionalLiveStreams,
		input.MaxTranscodes,
		input.MaxRemoteStreamBitrateKbps,
		input.MaxLocalStreamBitrateKbps,
		maxProfiles,
		input.AllowedPermissions,
		input.RequestsAllowed,
		input.IsDefault,
	).Scan(&id)
	if err != nil {
		if isGroupDuplicate(err) {
			return nil, ErrGroupDuplicate
		}
		return nil, fmt.Errorf("creating access group: %w", err)
	}
	// On Live it starts with every virtual channel, whose programs its
	// libraries still decide. Nothing else decides who watches a tuner or a
	// playlist, so an administrator adds those (internal/tv/liveaccess).
	if _, err := tx.Exec(ctx, `INSERT INTO tv_access_targets (access_group_id, target) VALUES ($1, 'virtual')`, id); err != nil {
		return nil, fmt.Errorf("giving a new access group its live access: %w", err)
	}
	created, err := ReadGroupInTransaction(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	audit, err := recordGroupMutation(ctx, tx, nil, created)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing access group create: %w", err)
	}
	auditmutation.CommitMutation(ctx, audit)
	for _, entry := range defaultAudits {
		auditmutation.CommitMutation(ctx, entry)
	}
	return created, nil
}

// Update modifies an access group. Setting IsDefault true clears the previous
// default, and changing max_playback_quality bumps member access-policy
// revisions in the same transaction. The current default cannot be demoted
// directly (which would leave no default) — promote another group instead.
func (s *GroupStore) Update(ctx context.Context, id int64, input UpdateGroupInput) (*Group, error) {
	return s.UpdateConditional(ctx, id, input, GroupPrecondition{Any: true})
}

func (s *GroupStore) UpdateConditional(ctx context.Context, id int64, input UpdateGroupInput, guard GroupPrecondition) (*Group, error) {
	if !guard.valid() {
		return nil, ErrGroupInvalidPrecondition
	}
	sets := []string{}
	args := []any{}
	arg := 1

	if input.Name != nil {
		sets = append(sets, fmt.Sprintf("name = $%d", arg))
		args = append(args, strings.TrimSpace(*input.Name))
		arg++
	}
	if input.Description != nil {
		sets = append(sets, fmt.Sprintf("description = $%d", arg))
		args = append(args, *input.Description)
		arg++
	}
	if input.LibraryIDs != nil {
		sets = append(sets, fmt.Sprintf("library_ids = $%d", arg))
		args = append(args, *input.LibraryIDs)
		arg++
	}
	if input.MaxPlaybackQuality != nil {
		normalized := NormalizePlaybackQuality(*input.MaxPlaybackQuality)
		sets = append(sets, fmt.Sprintf("max_playback_quality = $%d", arg))
		args = append(args, normalized)
		arg++
	}
	if input.DownloadAllowed != nil {
		sets = append(sets, fmt.Sprintf("download_allowed = $%d", arg))
		args = append(args, *input.DownloadAllowed)
		arg++
	}
	if input.DownloadTranscodeAllowed != nil {
		sets = append(sets, fmt.Sprintf("download_transcode_allowed = $%d", arg))
		args = append(args, *input.DownloadTranscodeAllowed)
		arg++
	}
	if input.TranscodeAllowed != nil {
		sets = append(sets, fmt.Sprintf("transcode_allowed = $%d", arg))
		args = append(args, *input.TranscodeAllowed)
		arg++
	}
	if input.AudioTranscodeAllowed != nil {
		sets = append(sets, fmt.Sprintf("audio_transcode_allowed = $%d", arg))
		args = append(args, *input.AudioTranscodeAllowed)
		arg++
	}
	if input.MaxStreams != nil {
		sets = append(sets, fmt.Sprintf("max_streams = $%d", arg))
		args = append(args, *input.MaxStreams)
		arg++
	}
	if input.ConditionalLiveStreams != nil {
		sets = append(sets, fmt.Sprintf("conditional_live_streams = $%d", arg))
		args = append(args, *input.ConditionalLiveStreams)
		arg++
	}
	if input.MaxTranscodes != nil {
		sets = append(sets, fmt.Sprintf("max_transcodes = $%d", arg))
		args = append(args, *input.MaxTranscodes)
		arg++
	}
	if input.MaxRemoteStreamBitrateKbps != nil {
		sets = append(sets, fmt.Sprintf("max_remote_stream_bitrate_kbps = $%d", arg))
		args = append(args, *input.MaxRemoteStreamBitrateKbps)
		arg++
	}
	if input.MaxLocalStreamBitrateKbps != nil {
		sets = append(sets, fmt.Sprintf("max_local_stream_bitrate_kbps = $%d", arg))
		args = append(args, *input.MaxLocalStreamBitrateKbps)
		arg++
	}
	if input.MaxProfiles != nil {
		sets = append(sets, fmt.Sprintf("max_profiles = $%d", arg))
		args = append(args, *input.MaxProfiles)
		arg++
	}
	if input.AllowedPermissions != nil {
		sets = append(sets, fmt.Sprintf("allowed_permissions = $%d", arg))
		args = append(args, *input.AllowedPermissions)
		arg++
	}
	if input.RequestsAllowed != nil {
		sets = append(sets, fmt.Sprintf("requests_allowed = $%d", arg))
		args = append(args, *input.RequestsAllowed)
		arg++
	}
	if input.IsDefault != nil {
		sets = append(sets, fmt.Sprintf("is_default = $%d", arg))
		args = append(args, *input.IsDefault)
		arg++
	}

	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("beginning access group update: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()

	if err := lockGroupWriters(ctx, tx); err != nil {
		return nil, err
	}
	currentGroup, err := lockGroup(ctx, tx, id, guard)
	if err != nil {
		return nil, err
	}
	if len(sets) == 0 {
		return currentGroup, nil
	}
	qualityChanged := input.MaxPlaybackQuality != nil && NormalizePlaybackQuality(currentGroup.MaxPlaybackQuality) != NormalizePlaybackQuality(*input.MaxPlaybackQuality)
	var defaultAudits []*auditmutation.Entry
	if input.IsDefault != nil && *input.IsDefault {
		defaultAudits, err = clearPreviousDefaults(ctx, tx, id, 200)
		if err != nil {
			return nil, err
		}
	}
	if input.IsDefault != nil && !*input.IsDefault && currentGroup.IsDefault {
		return nil, ErrDefaultGroupRequired
	}

	sets = append(sets, "updated_at = NOW()")
	query := fmt.Sprintf("UPDATE access_groups SET %s WHERE id = $%d", strings.Join(sets, ", "), arg)
	args = append(args, id)
	tag, err := tx.Exec(ctx, query, args...)
	if err != nil {
		if isGroupDuplicate(err) {
			return nil, ErrGroupDuplicate
		}
		return nil, fmt.Errorf("updating access group: %w", err)
	}
	if tag.RowsAffected() == 0 {
		return nil, ErrGroupNotFound
	}
	if qualityChanged {
		if _, err := tx.Exec(ctx, `
			UPDATE users
			SET access_policy_revision = access_policy_revision + 1
			WHERE access_group_id = $1`, id); err != nil {
			return nil, fmt.Errorf("bumping access group member revisions: %w", err)
		}
	}
	updated, err := ReadGroupInTransaction(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	audit, err := recordGroupMutation(ctx, tx, currentGroup, updated)
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(ctx); err != nil {
		return nil, fmt.Errorf("committing access group update: %w", err)
	}
	auditmutation.CommitMutation(ctx, audit)
	for _, entry := range defaultAudits {
		auditmutation.CommitMutation(ctx, entry)
	}
	return updated, nil
}

// Delete removes an access group. User memberships are cleared by the FK.
// A group that live invitations use is refused (GroupUsedByInvitationsError).
// The default group cannot be deleted — promote another group to default
// first — so new-user creation always finds a governing group.
func (s *GroupStore) Delete(ctx context.Context, id int64) error {
	return s.DeleteConditional(ctx, id, GroupPrecondition{Any: true})
}
func (s *GroupStore) DeleteConditional(ctx context.Context, id int64, guard GroupPrecondition) error {
	if !guard.valid() {
		return ErrGroupInvalidPrecondition
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err = lockGroupWriters(ctx, tx); err != nil {
		return err
	}
	row, err := lockGroup(ctx, tx, id, guard)
	if err != nil {
		return err
	}
	if row.IsDefault {
		return ErrDefaultGroupRequired
	}
	if err = refuseSignInMappedGroup(ctx, tx, id); err != nil {
		return err
	}
	revoked, err := releaseGroupInvitations(ctx, tx, id)
	if err != nil {
		return err
	}
	if _, err = tx.Exec(ctx, `DELETE FROM access_groups WHERE id=$1`, id); err != nil {
		return err
	}
	audit, err := recordGroupDelete(ctx, tx, row, revoked)
	if err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	auditmutation.CommitMutation(ctx, audit)
	return nil
}

// DeleteMovingMembers deletes a group as DeleteConditional does, but first
// moves its members into the default group in the same transaction, so a
// regular account never falls back to having no group. Each moved account's
// access_policy_revision is bumped, as for other group changes; members stay
// signed in and pick up the default group's policy on their next request. If
// no default group exists the members are left to the foreign key, as
// DeleteConditional does.
func (s *GroupStore) DeleteMovingMembers(ctx context.Context, id int64, guard GroupPrecondition) error {
	if !guard.valid() {
		return ErrGroupInvalidPrecondition
	}
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("beginning access group delete: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()
	if err = review.Lock(ctx, tx); err != nil {
		return err
	}
	if err = lockGroupWriters(ctx, tx); err != nil {
		return err
	}
	row, err := lockGroup(ctx, tx, id, guard)
	if err != nil {
		return err
	}
	if row.IsDefault {
		return ErrDefaultGroupRequired
	}
	if err = refuseSignInMappedGroup(ctx, tx, id); err != nil {
		return err
	}
	revoked, err := releaseGroupInvitations(ctx, tx, id)
	if err != nil {
		return err
	}
	var memberAudits []*auditmutation.Entry
	if err = review.Run(ctx, tx, func() error {
		if memberAudits, err = moveGroupMembersToDefault(ctx, tx, id); err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `DELETE FROM access_groups WHERE id=$1`, id)
		return err
	}); err != nil {
		return err
	}
	audit, err := recordGroupDelete(ctx, tx, row, revoked)
	if err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return err
	}
	auditmutation.CommitMutation(ctx, audit)
	for _, entry := range memberAudits {
		auditmutation.CommitMutation(ctx, entry)
	}
	return nil
}

// moveGroupMembersToDefault reassigns every member of group id to the default
// group. It moves none when there is no default group other than id.
func moveGroupMembersToDefault(ctx context.Context, tx pgx.Tx, id int64) ([]*auditmutation.Entry, error) {
	var defaultID int64
	err := tx.QueryRow(ctx, `SELECT id FROM access_groups WHERE is_default AND id <> $1`, id).Scan(&defaultID)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	rows, err := tx.Query(ctx, `UPDATE users SET access_group_id=$1,access_policy_revision=access_policy_revision+1 WHERE access_group_id=$2 RETURNING id`, defaultID, id)
	if err != nil {
		return nil, err
	}
	var members []int
	for rows.Next() {
		var member int
		if err = rows.Scan(&member); err != nil {
			rows.Close()
			return nil, err
		}
		members = append(members, member)
	}
	err = rows.Err()
	rows.Close()
	if err != nil {
		return nil, err
	}
	targets := make([]string, len(members))
	for i, member := range members {
		targets[i] = fmt.Sprint(member)
	}
	return auditmutation.RecordMutations(ctx, tx, "user.updated", "user", targets, 204,
		auditmutation.Changes(map[string]any{"access_group_id": id}, map[string]any{"access_group_id": defaultID}))
}

// ErrGroupUsedBySignIn reports a delete of an access group a sign-in
// provider's group mapping assigns, as a rule's target or its fallback group.
var ErrGroupUsedBySignIn = errors.New("access group is used by a sign-in provider's group mapping")

// GroupUsedBySignInError names the plugins whose group mappings use the
// group. It matches ErrGroupUsedBySignIn.
type GroupUsedBySignInError struct {
	PluginIDs []string
}

func (e *GroupUsedBySignInError) Error() string {
	return ErrGroupUsedBySignIn.Error() + ": " + strings.Join(e.PluginIDs, ", ")
}

func (e *GroupUsedBySignInError) Unwrap() error { return ErrGroupUsedBySignIn }

// ErrGroupUsedByInvitations reports a delete of an access group that
// invitations which can still be accepted assign.
var ErrGroupUsedByInvitations = errors.New("access group is used by pending invitations")

// GroupUsedByInvitationsError counts the live invitations that use the group.
// It matches ErrGroupUsedByInvitations.
type GroupUsedByInvitationsError struct {
	Count int
}

func (e *GroupUsedByInvitationsError) Error() string {
	return fmt.Sprintf("%s: %d", ErrGroupUsedByInvitations.Error(), e.Count)
}

func (e *GroupUsedByInvitationsError) Unwrap() error { return ErrGroupUsedByInvitations }

// releaseGroupInvitations refuses deleting group id while a live invitation
// uses it, and revokes the expired ones, returning how many. The foreign key
// would clear their group, so accepting or resending one would place the
// account in the default group. The caller holds the group's row lock, which
// invitation create and resend take before any invitation row, so none can
// start using the group.
func releaseGroupInvitations(ctx context.Context, tx pgx.Tx, id int64) (int64, error) {
	var live int
	if err := tx.QueryRow(ctx, `SELECT count(*) FROM invitations
		WHERE access_group_id = $1 AND accepted_at IS NULL AND revoked_at IS NULL AND expires_at > clock_timestamp()`, id).Scan(&live); err != nil {
		return 0, fmt.Errorf("checking invitations for access group: %w", err)
	}
	if live > 0 {
		return 0, &GroupUsedByInvitationsError{Count: live}
	}
	// None is live, so every invitation still pending here has expired.
	tag, err := tx.Exec(ctx, `UPDATE invitations SET revoked_at = clock_timestamp(), updated_at = clock_timestamp()
		WHERE access_group_id = $1 AND accepted_at IS NULL AND revoked_at IS NULL`, id)
	if err != nil {
		return 0, fmt.Errorf("revoking expired invitations for access group: %w", err)
	}
	return tag.RowsAffected(), nil
}

// refuseSignInMappedGroup refuses deleting group id while a sign-in
// provider's group mapping uses it: its accounts would lose the group the
// mapping places them in. The foreign keys refuse it too; this names the
// provider first.
func refuseSignInMappedGroup(ctx context.Context, tx pgx.Tx, id int64) error {
	rows, err := tx.Query(ctx, `SELECT DISTINCT p.plugin_id FROM plugin_auth_group_mappings m
		JOIN plugin_installations p ON p.id = m.plugin_installation_id
		WHERE m.fallback_access_group_id = $1
			OR EXISTS (SELECT 1 FROM plugin_auth_group_rules r WHERE r.plugin_installation_id = m.plugin_installation_id AND r.access_group_id = $1)
		ORDER BY p.plugin_id`, id)
	if err != nil {
		return fmt.Errorf("checking sign-in group mappings: %w", err)
	}
	plugins, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return fmt.Errorf("checking sign-in group mappings: %w", err)
	}
	if len(plugins) > 0 {
		return &GroupUsedBySignInError{PluginIDs: plugins}
	}
	return nil
}

// MemberIDs lists the accounts in access group id.
func (s *GroupStore) MemberIDs(ctx context.Context, id int64) ([]int, error) {
	rows, err := s.pool.Query(ctx, `SELECT id FROM users WHERE access_group_id = $1 ORDER BY id`, id)
	if err != nil {
		return nil, fmt.Errorf("listing access group %d members: %w", id, err)
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, fmt.Errorf("listing access group %d members: %w", id, err)
	}
	return ids, nil
}

// GetPolicyForUser returns the access-group policy for a user, or nil when
// the user has no group.
func (s *GroupStore) GetPolicyForUser(ctx context.Context, userID int) (*GroupPolicy, error) {
	if s == nil || s.pool == nil {
		// A nil store wrapped in the provider interface (DB-less wiring) means
		// "no access groups", not a failure.
		return nil, nil
	}
	return groupPolicyForUser(ctx, s.pool, userID)
}

// GroupPolicyInTransaction reads group authority in the caller's snapshot.
func GroupPolicyInTransaction(ctx context.Context, tx pgx.Tx, userID int) (*GroupPolicy, error) {
	return groupPolicyForUser(ctx, tx, userID)
}
func groupPolicyForUser(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, userID int) (*GroupPolicy, error) {
	return groupPolicyFromRow(db.QueryRow(ctx, groupPolicyForUserQuery, userID), userID)
}

// QueueGroupPolicy queues GetPolicyForUser's read on batch. The returned
// function reads the result from the sent batch, in the order the batch's
// reads were queued, with GetPolicyForUser's answer: nil for an account
// without a group.
func QueueGroupPolicy(batch *pgx.Batch, userID int) func(pgx.BatchResults) (*GroupPolicy, error) {
	batch.Queue(groupPolicyForUserQuery, userID)
	return func(results pgx.BatchResults) (*GroupPolicy, error) {
		return groupPolicyFromRow(results.QueryRow(), userID)
	}
}

const groupPolicyForUserQuery = `
		SELECT g.id, g.library_ids, g.max_playback_quality, g.download_allowed,
			g.download_transcode_allowed, g.transcode_allowed, g.audio_transcode_allowed,
			g.max_streams, g.conditional_live_streams, g.max_transcodes, g.max_remote_stream_bitrate_kbps, g.max_local_stream_bitrate_kbps,
			g.max_profiles, g.allowed_permissions, g.requests_allowed
		FROM users u
		JOIN access_groups g ON g.id = u.access_group_id
		WHERE u.id = $1`

func groupPolicyFromRow(row pgx.Row, userID int) (*GroupPolicy, error) {
	policy, err := scanGroupPolicy(row)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading access group policy for user %d: %w", userID, err)
	}
	return policy, nil
}

// GroupPolicyForUser reads a user's group policy through db, a pool or a
// transaction; nil when the account has no group.
func GroupPolicyForUser(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, userID int) (*GroupPolicy, error) {
	return groupPolicyForUser(ctx, db, userID)
}

// GroupPolicyByName reads the policy and name of the group called name,
// matched as the name's unique constraint does; nil when there is none. A
// restore joins a restored account to its backup group's namesake here.
func GroupPolicyByName(ctx context.Context, db interface {
	QueryRow(context.Context, string, ...any) pgx.Row
}, name string) (*GroupPolicy, error) {
	policy, err := scanGroupPolicy(db.QueryRow(ctx, `
		SELECT g.id, g.library_ids, g.max_playback_quality, g.download_allowed,
			g.download_transcode_allowed, g.transcode_allowed, g.audio_transcode_allowed,
			g.max_streams, g.conditional_live_streams, g.max_transcodes, g.max_remote_stream_bitrate_kbps, g.max_local_stream_bitrate_kbps,
			g.max_profiles, g.allowed_permissions, g.requests_allowed
		FROM access_groups g WHERE g.name = $1`, name))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("loading access group %q: %w", name, err)
	}
	return policy, nil
}

func isGroupDuplicate(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

// GroupPrecondition explicitly distinguishes a current-resource wildcard from a revision.
type GroupPrecondition struct {
	Revision int64
	Any      bool
}

func (g GroupPrecondition) valid() bool { return g.Any && g.Revision == 0 || !g.Any && g.Revision > 0 }

var ErrGroupInvalidPrecondition = errors.New("invalid access group precondition")
var ErrGroupRevisionConflict = errors.New("access group configuration changed")

type GroupRevisionConflict struct{ Current *Group }

func (e *GroupRevisionConflict) Error() string { return ErrGroupRevisionConflict.Error() }
func (e *GroupRevisionConflict) Unwrap() error { return ErrGroupRevisionConflict }

// Serialize the small administrator-maintained configuration set before row
// locks. Default promotion edits a sibling, so target-first locks can deadlock.
func lockGroupWriters(ctx context.Context, tx pgx.Tx) error {
	_, err := tx.Exec(ctx, `LOCK TABLE access_groups IN SHARE ROW EXCLUSIVE MODE`)
	return err
}

// ReadGroupInTransaction reads group configuration using the caller's existing transaction.
// Callers coordinating user assignment must acquire their group lock before user locks.
func ReadGroupInTransaction(ctx context.Context, tx pgx.Tx, id int64) (*Group, error) {
	g, err := scanGroup(tx.QueryRow(ctx, `SELECT `+accessGroupSelectColumns+`,(SELECT count(*)::int FROM users u WHERE u.access_group_id=g.id) FROM access_groups g WHERE g.id=$1`, id))
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, ErrGroupNotFound
	}
	return g, err
}
func lockGroup(ctx context.Context, tx pgx.Tx, id int64, guard GroupPrecondition) (*Group, error) {
	if _, err := tx.Exec(ctx, `SELECT id FROM access_groups WHERE id=$1 FOR UPDATE`, id); err != nil {
		return nil, err
	}
	g, err := ReadGroupInTransaction(ctx, tx, id)
	if err != nil {
		return nil, err
	}
	if !guard.Any && guard.Revision != g.Revision {
		return nil, &GroupRevisionConflict{Current: g}
	}
	return g, nil
}

type GroupPageKey struct{ ID int64 }

func (s *GroupStore) ListPage(ctx context.Context, after *GroupPageKey, limit int) ([]Group, bool, error) {
	if limit < 1 {
		limit = 50
	}
	limit = min(limit, 200)
	var id int64
	if after != nil {
		id = after.ID
	}
	rows, err := s.pool.Query(ctx, `SELECT `+accessGroupSelectColumns+`,(SELECT count(*)::int FROM users u WHERE u.access_group_id=g.id) FROM access_groups g WHERE g.id>$1 ORDER BY g.id LIMIT $2`, id, limit+1)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	out := []Group{}
	for rows.Next() {
		g, err := scanGroup(rows)
		if err != nil {
			return nil, false, err
		}
		out = append(out, *g)
	}
	if err = rows.Err(); err != nil {
		return nil, false, err
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, nil
}
