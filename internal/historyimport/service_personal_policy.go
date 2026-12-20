package historyimport

import (
	"context"
	"fmt"
)

// The Service's side of the personal import policy (personal_policy.go):
// installing it, and admitting personal operations under it and the
// child-profile rule.

// SetPersonalPolicy installs the server-wide personal import policy. Without
// it, personal imports follow the default policy.
func (s *Service) SetPersonalPolicy(policy *PersonalPolicyReader) {
	if s != nil {
		s.personalPolicy = policy
	}
}

// PersonalPolicy returns the effective personal import policy.
func (s *Service) PersonalPolicy(ctx context.Context) (PersonalPolicy, error) {
	return s.personalPolicy.Read(ctx)
}

// admitPersonal checks a personal operation against the policy; adminSource
// reports whether it reads only a source an admin set up.
func (s *Service) admitPersonal(ctx context.Context, adminSource bool) error {
	policy, err := s.personalPolicy.Read(ctx)
	if err != nil {
		return err
	}
	return policy.admit(adminSource)
}

// admitPersonalRun checks a personal run request against the policy. An Emby
// request naming no single connection method is refused when personal
// imports are off and is otherwise the validation error.
func (s *Service) admitPersonalRun(ctx context.Context, input CreateRunInput) error {
	adminSource, err := personalRunReadsAdminSource(input)
	if err != nil {
		if policyErr := s.admitPersonal(ctx, true); policyErr != nil {
			return policyErr
		}
		return err
	}
	return s.admitPersonal(ctx, adminSource)
}

// AdmitPersonalProfile refuses a personal import operation that acts as,
// or writes into, a child profile of the account (ErrChildProfileImport).
// profileID "" is the account acting with no profile, which a child profile
// can't be. A profile the account doesn't hold passes here; the operation's
// own ownership check answers it. A failed read refuses with
// ErrPersonalPolicyUnavailable, so nothing is allowed on a guess.
func (s *Service) AdmitPersonalProfile(ctx context.Context, userID int, profileID string) error {
	if s == nil {
		return nil
	}
	return s.repo.AdmitPersonalProfile(ctx, userID, profileID)
}

// AdmitPersonalProfile is Service.AdmitPersonalProfile on the repository
// alone, for the watch-provider syncs (watchsync.ProfileImportPolicy), which
// apply the same child-profile rule.
func (r *Repository) AdmitPersonalProfile(ctx context.Context, userID int, profileID string) error {
	if r == nil || profileID == "" {
		return nil
	}
	child, err := r.profileIsChild(ctx, userID, profileID)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrPersonalPolicyUnavailable, err)
	}
	if child {
		return ErrChildProfileImport
	}
	return nil
}

// profileIsChild reports whether the account's profile is a child profile;
// false when the account holds no such profile. It reads the same table
// ProfileExistsForUser does.
func (r *Repository) profileIsChild(ctx context.Context, userID int, profileID string) (bool, error) {
	var child bool
	if err := r.pool.QueryRow(ctx,
		`SELECT COALESCE((SELECT is_child FROM user_profiles WHERE user_id = $1 AND id = $2), false)`,
		userID, profileID,
	).Scan(&child); err != nil {
		return false, fmt.Errorf("checking for a child profile: %w", err)
	}
	return child, nil
}

// personalRunReadsAdminSource reports whether a personal run reads only a
// source an admin set up, deciding as preparePersonalRun does: an Emby run in
// the predefined connection mode, or a Plex run with source_id and neither a
// session nor an address of its own. An Emby request naming no single
// connection method is the validation error preparePersonalRun would return.
func personalRunReadsAdminSource(input CreateRunInput) (bool, error) {
	switch input.Source {
	case SourceTypeEmby:
		mode, err := resolveConnectionMode(input)
		if err != nil {
			return false, err
		}
		return mode == ConnectionModePredefined, nil
	case SourceTypePlex:
		// As preparePersonalRun decides: a source_id with a plex_session_id
		// and no plex_server_id reads the admin's source with the session's
		// token; a plex_session_id choosing a plex_server_id reads the
		// person's own server; otherwise a source_id with no address of its
		// own reads the admin's source with the plex_token.
		if input.PlexSessionID != "" {
			return input.PlexServerID == "" && input.SourceID > 0, nil
		}
		return input.PlexBaseURL == "" && len(plexBaseURLCandidates("", input.PlexBaseURLs, 1)) == 0 && input.SourceID > 0, nil
	}
	return false, nil
}
