package historyimport

import (
	"context"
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
// or writes into, a child profile of the account (ProfileRules).
func (s *Service) AdmitPersonalProfile(ctx context.Context, userID int, profileID string) error {
	if s == nil {
		return nil
	}
	return s.profileRules().AdmitPersonalProfile(ctx, userID, profileID)
}

// RecordWatchHistoryStarted records the profile's onboarding task
// "watch_history" as answered (ProfileRules.RecordWatchHistoryStarted).
func (s *Service) RecordWatchHistoryStarted(ctx context.Context, userID int, profileID string) {
	if s != nil {
		s.profileRules().RecordWatchHistoryStarted(ctx, userID, profileID)
	}
}

// profileRules is the installed rules, else the rules on the service's own
// user stores.
func (s *Service) profileRules() profileRuler {
	if s.rules != nil {
		return s.rules
	}
	return NewProfileRules(s.stores)
}

// profileRuler is what the service needs of ProfileRules; tests that don't
// keep whole profiles replace it.
type profileRuler interface {
	AdmitPersonalProfile(ctx context.Context, userID int, profileID string) error
	RecordWatchHistoryStarted(ctx context.Context, userID int, profileID string)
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
