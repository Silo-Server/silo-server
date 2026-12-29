package handlers

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

var ErrInvalidAccessGroup = errors.New("invalid access group configuration")
var ErrAccessGroupUnavailable = errors.New("access group administration unavailable")

// memberMovingGroupStore deletes a group after moving its members into the
// default group in the same transaction (access.GroupStore).
type memberMovingGroupStore interface {
	DeleteMovingMembers(context.Context, int64, access.GroupPrecondition) error
}

type guardedAccessGroupStore interface {
	ListPage(context.Context, *access.GroupPageKey, int) ([]access.Group, bool, error)
	UpdateConditional(context.Context, int64, access.UpdateGroupInput, access.GroupPrecondition) (*access.Group, error)
	DeleteConditional(context.Context, int64, access.GroupPrecondition) error
}

func (h *AccessGroupHandler) GetAdminAccessGroup(ctx context.Context, id int64) (*access.Group, error) {
	if h == nil || h.store == nil {
		return nil, ErrAccessGroupUnavailable
	}
	return h.store.Get(ctx, id)
}
func (h *AccessGroupHandler) ListAdminAccessGroupsPage(ctx context.Context, after *access.GroupPageKey, limit int) ([]access.Group, bool, error) {
	s, ok := guardedGroupStore(h)
	if !ok {
		return nil, false, ErrAccessGroupUnavailable
	}
	return s.ListPage(ctx, after, limit)
}
func (h *AccessGroupHandler) CreateAdminAccessGroup(ctx context.Context, in access.CreateGroupInput) (*access.Group, error) {
	if h == nil || h.store == nil {
		return nil, ErrAccessGroupUnavailable
	}
	update := access.UpdateGroupInput{Name: &in.Name, LibraryIDs: &in.LibraryIDs, MaxPlaybackQuality: &in.MaxPlaybackQuality, MaxStreams: &in.MaxStreams, ConditionalLiveStreams: &in.ConditionalLiveStreams, MaxTranscodes: &in.MaxTranscodes, MaxRemoteStreamBitrateKbps: &in.MaxRemoteStreamBitrateKbps, MaxLocalStreamBitrateKbps: &in.MaxLocalStreamBitrateKbps, AllowedPermissions: &in.AllowedPermissions}
	if in.MaxProfiles != 0 {
		update.MaxProfiles = &in.MaxProfiles
	}
	if err := normalizeAdminGroupInput(&update); err != nil {
		return nil, err
	}
	in.Name = *update.Name
	in.MaxPlaybackQuality = *update.MaxPlaybackQuality
	in.AllowedPermissions = *update.AllowedPermissions
	return h.store.Create(ctx, in)
}
func (h *AccessGroupHandler) UpdateAdminAccessGroup(ctx context.Context, id int64, in access.UpdateGroupInput, guard access.GroupPrecondition) (*access.Group, error) {
	s, ok := guardedGroupStore(h)
	if !ok {
		return nil, ErrAccessGroupUnavailable
	}
	if err := normalizeAdminGroupInput(&in); err != nil {
		return nil, err
	}
	scopeChange := h.groupScopeChange(in)
	group, err := s.UpdateConditional(ctx, id, in, guard)
	if err != nil {
		return nil, err
	}
	if scopeChange {
		notifyAccountsScopeChanged(ctx, h.RecWorker, h.groupMembers(ctx, id)...)
	}
	return group, nil
}

// DeleteAdminAccessGroup deletes a group. Its members move into the default
// group in the same transaction, so no regular account is left without a
// group. They stay signed in: the move bumps their access_policy_revision and
// the next request resolves the default group's policy.
func (h *AccessGroupHandler) DeleteAdminAccessGroup(ctx context.Context, id int64, guard access.GroupPrecondition) error {
	s, ok := guardedGroupStore(h)
	if !ok {
		return ErrAccessGroupUnavailable
	}
	// The members are listed first: the delete moves them out of the group.
	members := h.groupMembers(ctx, id)
	var err error
	if mover, ok := h.store.(memberMovingGroupStore); ok {
		// Set-based, so the group-writer lock is not held for per-member statements.
		err = mover.DeleteMovingMembers(ctx, id, guard)
	} else {
		err = s.DeleteConditional(ctx, id, guard)
	}
	if err != nil {
		return err
	}
	notifyAccountsScopeChanged(ctx, h.RecWorker, members...)
	if h.TVAccess != nil {
		h.TVAccess.GroupAccessChanged(ctx)
	}
	return nil
}

// accessGroupMemberLister lists the accounts in an access group.
// *access.GroupStore implements it.
type accessGroupMemberLister interface {
	MemberIDs(ctx context.Context, id int64) ([]int, error)
}

// groupMembers lists group id's member accounts for a recommendations
// rebuild; without a worker, or when the list fails, it is empty.
func (h *AccessGroupHandler) groupMembers(ctx context.Context, id int64) []int {
	lister, ok := h.store.(accessGroupMemberLister)
	if h.RecWorker == nil || !ok {
		return nil
	}
	// The update has committed: the request ending must not leave its
	// members' rows built under the old scope.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	members, err := lister.MemberIDs(ctx, id)
	if err != nil {
		slog.WarnContext(ctx, "listing access group members for a recommendations rebuild failed", "component", "api", "access_group_id", id, "error", err)
		return nil
	}
	return members
}

// groupScopeChange reports whether in may change the access scope of group
// id's members: whenever it sets the group's libraries or quality ceiling.
// Comparing with the stored group would read it outside the update's writer
// lock, where an overlapping update can change it back and forth unnoticed; a
// save that keeps the same values only costs its members a rebuild.
func (h *AccessGroupHandler) groupScopeChange(in access.UpdateGroupInput) bool {
	return (in.LibraryIDs != nil || in.MaxPlaybackQuality != nil) && h.RecWorker != nil
}
func normalizeAdminGroupInput(in *access.UpdateGroupInput) error {
	if in.Name != nil {
		name := strings.TrimSpace(*in.Name)
		if name == "" {
			return ErrInvalidAccessGroup
		}
		in.Name = &name
	}
	if in.LibraryIDs != nil {
		for _, id := range *in.LibraryIDs {
			if id <= 0 {
				return ErrInvalidAccessGroup
			}
		}
	}
	if in.MaxStreams != nil && *in.MaxStreams < 0 || in.ConditionalLiveStreams != nil && *in.ConditionalLiveStreams < models.UnlimitedLiveStreams || in.MaxTranscodes != nil && *in.MaxTranscodes < 0 || in.MaxRemoteStreamBitrateKbps != nil && *in.MaxRemoteStreamBitrateKbps < 0 || in.MaxLocalStreamBitrateKbps != nil && *in.MaxLocalStreamBitrateKbps < 0 {
		return ErrInvalidAccessGroup
	}
	if in.MaxProfiles != nil && *in.MaxProfiles < 1 {
		return ErrInvalidAccessGroup
	}
	if in.MaxPlaybackQuality != nil {
		quality, ok := access.ParsePlaybackQualityPreset(*in.MaxPlaybackQuality)
		if !ok {
			return ErrInvalidAccessGroup
		}
		in.MaxPlaybackQuality = &quality
	}
	if in.AllowedPermissions != nil {
		permissions, err := auth.NormalizePermissions(*in.AllowedPermissions)
		if err != nil {
			return ErrInvalidAccessGroup
		}
		in.AllowedPermissions = &permissions
	}
	return nil
}

func guardedGroupStore(h *AccessGroupHandler) (guardedAccessGroupStore, bool) {
	if h == nil {
		return nil, false
	}
	s, ok := h.store.(guardedAccessGroupStore)
	return s, ok
}
