package requests

import (
	"context"
	"errors"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

// TMDBPersonCreditsClient lists a TMDB person's movie and series credits.
// Detected by type assertion on the service's TMDBClient.
type TMDBPersonCreditsClient interface {
	PersonCredits(ctx context.Context, personID int) ([]tmdb.PersonCredit, error)
}

// PersonTitle is a title a person is credited on, with the roles they had on
// it and the request state discovery would show for it.
type PersonTitle struct {
	MediaResult
	Roles []string
}

// PersonMissingTitlesAllowed reports whether PersonMissingTitles answers the
// viewer: a profile blocked from requests is refused it.
func (s *Service) PersonMissingTitlesAllowed(ctx context.Context, viewer Viewer) (bool, error) {
	blocked, err := s.profileRequestsBlocked(ctx, viewer)
	return !blocked && err == nil, err
}

type personTitleKey struct {
	mediaType MediaType
	id        int
}

// PersonMissingTitles lists the movies and series a TMDB person is credited
// on that the library does not have, newest first. mediaType narrows the list
// to movies or series; empty keeps both.
//
// Unlike discovery it does not require requests to be turned on: with
// requests off every title reads requests_disabled, so clients can still show
// what is missing. A profile blocked from requests is kept out, as it is from
// discovery, and the viewer's rating ceiling hides titles above it.
func (s *Service) PersonMissingTitles(ctx context.Context, viewer Viewer, tmdbPersonID int, mediaType MediaType) ([]PersonTitle, error) {
	if s == nil || s.store == nil || s.tmdb == nil {
		return nil, errors.New("request service is not configured")
	}
	client, ok := s.tmdb.(TMDBPersonCreditsClient)
	if !ok {
		return nil, errors.New("requests: tmdb client cannot list person credits")
	}
	if tmdbPersonID <= 0 {
		return nil, fmt.Errorf("%w: tmdb person id is required", ErrInvalidInput)
	}
	if mediaType != "" {
		normalized, err := normalizeMediaType(mediaType)
		if err != nil {
			return nil, err
		}
		mediaType = normalized
	}
	// A filmography can run to hundreds of titles: match the library by TMDB
	// ID alone rather than one TMDB external-ID call per credit. A library
	// title without a TMDB ID then lists as missing; requesting it is still
	// refused as already available, since creation checks every ID.
	ctx = withTMDBOnlyPresence(withPolicyCache(ctx))
	if err := s.ensureProfileRequestsAllowed(ctx, viewer); err != nil {
		return nil, err
	}

	credits, err := client.PersonCredits(ctx, tmdbPersonID)
	if errors.Is(err, tmdb.ErrNotFound) {
		// The stored TMDB ID is stale (merged or removed on TMDB): there is
		// no filmography to list.
		return []PersonTitle{}, nil
	}
	if err != nil {
		return nil, err
	}
	raw := &tmdb.MediaPage{Page: 1, TotalPages: 1}
	roles := make(map[personTitleKey][]string, len(credits))
	for _, credit := range credits {
		creditType, err := normalizeMediaType(MediaType(credit.MediaType))
		if err != nil || (mediaType != "" && creditType != mediaType) {
			continue
		}
		raw.Results = append(raw.Results, credit.MediaResult)
		roles[personTitleKey{creditType, credit.ID}] = credit.Roles
	}
	raw.TotalResults = len(raw.Results)

	page, err := s.enrichPage(ctx, viewer, raw)
	if err != nil {
		return nil, err
	}
	out := make([]PersonTitle, 0, len(page.Results))
	for _, result := range page.Results {
		if result.LibraryContentID != "" {
			continue
		}
		out = append(out, PersonTitle{MediaResult: result, Roles: roles[personTitleKey{result.MediaType, result.TMDBID}]})
	}
	return out, nil
}
