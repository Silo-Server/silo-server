package historyimport

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/netguard"
)

// preparePersonalRun performs upstream exchanges without holding database locks.
// The repository revalidates captured sources/sessions and consumes a session in
// the same transaction that persists the run and its encrypted credentials.
func (s *Service) preparePersonalRun(ctx context.Context, userID int, input CreateRunInput) (personalRunAdmission, error) {
	out := personalRunAdmission{UserID: userID, ProfileID: input.ProfileID, SourceType: input.Source}
	switch input.Source {
	case SourceTypeEmby:
		mode, err := resolveConnectionMode(input)
		if err != nil {
			return out, err
		}
		out.ConnectionMode = mode
		var auth *embyLocalAuth
		switch mode {
		case ConnectionModeConnect:
			session, err := s.repo.GetConnectSession(ctx, userID, input.ConnectSessionID)
			if err != nil {
				return out, err
			}
			index := slices.IndexFunc(session.Servers, func(server ConnectServer) bool { return server.ID == input.ServerID })
			if index < 0 {
				return out, fmt.Errorf("%w: selected server is not in the connect session", ErrInvalidInput)
			}
			selected := session.Servers[index]
			baseURL := firstNonEmpty(selected.URL, selected.LocalAddress)
			if baseURL == "" {
				return out, fmt.Errorf("%w: selected server has no usable address", ErrInvalidInput)
			}
			// Emby Connect lists whatever addresses the account's server
			// reports, so they are the user's input like a typed address.
			serverCtx, err := s.localNetwork.CheckServerURL(ctx, userID, baseURL)
			if err != nil {
				return out, err
			}
			auth, err = s.emby.ConnectExchange(serverCtx, baseURL, session.ConnectUserID, selected.AccessKey)
			if err != nil {
				return out, tagUnreachable(err)
			}
			out.ConnectSession = session
			out.SelectedServerID = selected.ID
		case ConnectionModePredefined:
			// Emby accounts may have no password, so only the username is required.
			if input.SourceID <= 0 || strings.TrimSpace(input.Username) == "" {
				return out, fmt.Errorf("%w: choose a server and enter the Emby username", ErrInvalidInput)
			}
			source, err := s.repo.GetSourceByID(ctx, input.SourceID)
			if err != nil {
				return out, err
			}
			if !source.Enabled {
				return out, ErrSourceDisabled
			}
			if source.SourceType != SourceTypeEmby {
				return out, fmt.Errorf("%w: source is not an Emby server", ErrInvalidInput)
			}
			// An admin configured this server, so it may be on the local network.
			auth, err = s.emby.AuthenticateServerUser(netguard.WithPrivateAccess(ctx), source.BaseURL, input.Username, input.Password)
			if err != nil {
				return out, tagUnreachable(err)
			}
			out.SourceID = source.ID
			out.SourceRevision = source.Revision
		case ConnectionModeCustom:
			// Emby accounts may have no password, so only the server URL and username are required.
			serverURL := strings.TrimSpace(input.ServerURL)
			username := strings.TrimSpace(input.Username)
			if username == "" {
				return out, fmt.Errorf("%w: enter the Emby username", ErrInvalidInput)
			}
			if err := validateServerURL("Emby server URL", serverURL); err != nil {
				return out, err
			}
			serverCtx, err := s.localNetwork.CheckServerURL(ctx, userID, serverURL)
			if err != nil {
				return out, err
			}
			auth, err = s.emby.AuthenticateServerUser(serverCtx, serverURL, username, input.Password)
			if err != nil {
				return out, tagUnreachable(err)
			}
		default:
			return out, fmt.Errorf("%w: invalid connection mode", ErrInvalidInput)
		}
		out.Credentials = personalRunCredentials{BaseURL: auth.BaseURL, ExternalUserID: auth.UserID, ServerToken: auth.AccessToken}
	case SourceTypeJellyfin:
		if strings.TrimSpace(input.ServerURL) != "" {
			return out, fmt.Errorf("%w: emby_base_url is only supported for Emby imports", ErrInvalidInput)
		}
		baseURL := strings.TrimSpace(input.JellyfinBaseURL)
		username := strings.TrimSpace(input.JellyfinUsername)
		if baseURL == "" || username == "" || input.JellyfinPassword == "" {
			return out, fmt.Errorf("%w: Jellyfin address and credentials are required", ErrInvalidInput)
		}
		if err := validateServerURL("Jellyfin server URL", baseURL); err != nil {
			return out, err
		}
		serverCtx, err := s.localNetwork.CheckServerURL(ctx, userID, baseURL)
		if err != nil {
			return out, err
		}
		auth, err := s.jellyfin.AuthenticateServerUser(serverCtx, baseURL, username, input.JellyfinPassword)
		if err != nil {
			return out, tagUnreachable(err)
		}
		out.ConnectionMode = ConnectionModeCustom
		out.Credentials = personalRunCredentials{BaseURL: auth.BaseURL, ExternalUserID: auth.UserID, ServerToken: auth.AccessToken}
	case SourceTypePlex:
		if strings.TrimSpace(input.ServerURL) != "" {
			return out, fmt.Errorf("%w: emby_base_url is only supported for Emby imports", ErrInvalidInput)
		}
		out.ConnectionMode = ConnectionModePlexOAuth
		switch {
		case input.PlexSessionID != "" && input.PlexServerID == "" && input.SourceID > 0:
			// An admin source, with the person's token from their own plex.tv
			// sign-in: what a native app has after the PIN flow.
			return s.preparePlexAdminSourceWithSession(ctx, userID, input, out)
		case input.PlexSessionID != "":
			session, err := s.repo.GetPlexSession(ctx, userID, input.PlexSessionID)
			if err != nil {
				return out, err
			}
			if session.AuthToken == "" {
				return out, fmt.Errorf("%w: Plex sign-in is not complete", ErrInvalidInput)
			}
			index := slices.IndexFunc(session.Servers, func(server PlexServer) bool { return server.ClientIdentifier == input.PlexServerID })
			if index < 0 {
				return out, fmt.Errorf("%w: selected server is not in the Plex session", ErrInvalidInput)
			}
			selected := session.Servers[index]
			candidates := plexSessionCandidates(selected)
			if len(candidates) == 0 {
				return out, fmt.Errorf("%w: selected Plex server has no usable address", ErrInvalidInput)
			}
			// plex.tv lists whatever addresses the account's server reports.
			candidates, err = s.allowedPlexCandidates(ctx, userID, candidates)
			if err != nil {
				return out, err
			}
			out.PlexSession = session
			out.SelectedServerID = selected.ClientIdentifier
			out.Credentials = plexRunCredentials(candidates, selected.AccessToken, session.AuthToken)
		case input.PlexBaseURL != "" || len(plexBaseURLCandidates("", input.PlexBaseURLs, 1)) > 0:
			if input.PlexToken == "" {
				return out, fmt.Errorf("%w: Plex token is required", ErrInvalidInput)
			}
			candidates := plexSecureBaseURLCandidates(input.PlexBaseURL, input.PlexBaseURLs)
			if len(candidates) == 0 {
				return out, fmt.Errorf("%w: Plex server address is required", ErrInvalidInput)
			}
			candidates, err := s.allowedPlexCandidates(ctx, userID, candidates)
			if err != nil {
				return out, err
			}
			out.Credentials = plexRunCredentials(candidates, input.PlexToken, firstNonEmpty(input.PlexAccountToken, input.PlexToken))
		case input.SourceID > 0:
			if input.PlexToken == "" {
				return out, fmt.Errorf("%w: Plex token is required", ErrInvalidInput)
			}
			source, err := s.repo.GetSourceByID(ctx, input.SourceID)
			if err != nil {
				return out, err
			}
			if !source.Enabled {
				return out, ErrSourceDisabled
			}
			if source.SourceType != SourceTypePlex {
				return out, fmt.Errorf("%w: source is not a Plex server", ErrInvalidInput)
			}
			out.SourceID = source.ID
			out.SourceRevision = source.Revision
			out.ConnectionMode = ConnectionModePredefined
			out.Credentials = personalRunCredentials{BaseURL: source.BaseURL, ServerToken: input.PlexToken, AccountToken: firstNonEmpty(input.PlexAccountToken, input.PlexToken)}
		default:
			return out, fmt.Errorf("%w: select a Plex session or server", ErrInvalidInput)
		}
	default:
		return out, fmt.Errorf("%w: unsupported source type", ErrInvalidInput)
	}
	return out, nil
}

// preparePlexAdminSourceWithSession prepares a run from a Plex source an
// admin set up, authenticated with the person's own plex.tv sign-in session
// rather than a token the client holds. The session must be the account's,
// complete, unused and unexpired, and admission consumes it. When the source
// names its server (system_id), the session must list that server, whose
// own token the run uses; otherwise the run uses the account token, as a
// plex_token run would, and an account that can't reach the server fails
// when the run starts.
func (s *Service) preparePlexAdminSourceWithSession(ctx context.Context, userID int, input CreateRunInput, out personalRunAdmission) (personalRunAdmission, error) {
	session, err := s.repo.GetPlexSession(ctx, userID, input.PlexSessionID)
	if err != nil {
		return out, err
	}
	if session.AuthToken == "" {
		return out, fmt.Errorf("%w: Plex sign-in is not complete", ErrInvalidInput)
	}
	source, err := s.repo.GetSourceByID(ctx, input.SourceID)
	if err != nil {
		return out, err
	}
	if !source.Enabled {
		return out, ErrSourceDisabled
	}
	if source.SourceType != SourceTypePlex {
		return out, fmt.Errorf("%w: source is not a Plex server", ErrInvalidInput)
	}
	serverToken := session.AuthToken
	if source.SystemID != "" {
		index := slices.IndexFunc(session.Servers, func(server PlexServer) bool { return server.ClientIdentifier == source.SystemID })
		if index < 0 {
			return out, fmt.Errorf("%w: this Plex account doesn't have access to that server", ErrInvalidInput)
		}
		serverToken = session.Servers[index].AccessToken
		out.SelectedServerID = source.SystemID
	}
	out.SourceID = source.ID
	out.SourceRevision = source.Revision
	out.ConnectionMode = ConnectionModePredefined
	out.PlexSession = session
	out.Credentials = personalRunCredentials{BaseURL: source.BaseURL, ServerToken: serverToken, AccountToken: session.AuthToken}
	return out, nil
}

func resolveConnectionMode(input CreateRunInput) (string, error) {
	var modes []string
	if input.ConnectSessionID != "" {
		modes = append(modes, ConnectionModeConnect)
	}
	if input.SourceID > 0 {
		modes = append(modes, ConnectionModePredefined)
	}
	if strings.TrimSpace(input.ServerURL) != "" {
		modes = append(modes, ConnectionModeCustom)
	}
	if len(modes) != 1 {
		return "", fmt.Errorf("%w: choose one Emby connection method: Emby Connect, a server URL, or a saved server", ErrInvalidInput)
	}
	return modes[0], nil
}
