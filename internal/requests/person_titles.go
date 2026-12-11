package requests

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strconv"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

// TMDBPersonCreditsClient lists a TMDB person's movie and series credits.
// Detected by type assertion on the service's TMDBClient.
type TMDBPersonCreditsClient interface {
	PersonCredits(ctx context.Context, personID int) ([]tmdb.PersonCredit, error)
}

// TMDBFindClient finds the TMDB ID of a title known by IMDb or TVDB ID.
// Detected by type assertion on the service's TMDBClient.
type TMDBFindClient interface {
	FindTMDBID(ctx context.Context, mediaType, imdbID, tvdbID string) (int, error)
}

// presenceGaps is the PresenceResolver side that lists library titles without
// a TMDB ID. Detected by type assertion; *CatalogPresence implements it.
type presenceGaps interface {
	TitlesWithoutTMDBID(ctx context.Context, mediaType MediaType, limit int) ([]catalog.TitleWithoutTMDBID, error)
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
	held, err := s.heldWithoutTMDBID(ctx, page.Results)
	if err != nil {
		return nil, err
	}
	out := make([]PersonTitle, 0, len(page.Results))
	for _, result := range page.Results {
		if result.LibraryContentID != "" || held[personTitleKey{result.MediaType, result.TMDBID}] {
			continue
		}
		out = append(out, PersonTitle{MediaResult: result, Roles: roles[personTitleKey{result.MediaType, result.TMDBID}]})
	}
	return out, nil
}

// heldWithoutTMDBID finds, among results the TMDB ID did not match, the
// titles the library holds under another ID only (a series scanned from TVDB
// whose TVDB entry had no TMDB link). It works from whichever side is
// smaller, as catalog.MatchTMDBEntries does: when the library has few such
// titles it asks TMDB for their TMDB IDs, otherwise it asks TMDB for the
// unmatched results' IMDb and TVDB IDs. A library where every title has a
// TMDB ID costs one query and no TMDB call.
func (s *Service) heldWithoutTMDBID(ctx context.Context, results []MediaResult) (map[personTitleKey]bool, error) {
	gaps, ok := s.presence.(presenceGaps)
	if !ok {
		return nil, nil
	}
	held := map[personTitleKey]bool{}
	for _, mediaType := range []MediaType{MediaTypeMovie, MediaTypeSeries} {
		var unmatched []int
		for _, result := range results {
			if result.MediaType == mediaType && result.LibraryContentID == "" && result.TMDBID > 0 {
				unmatched = append(unmatched, result.TMDBID)
			}
		}
		if len(unmatched) == 0 {
			continue
		}
		// One past the unmatched results is enough to tell which side is smaller.
		titles, err := gaps.TitlesWithoutTMDBID(ctx, mediaType, len(unmatched)+1)
		if err != nil {
			return nil, err
		}
		if len(titles) == 0 {
			continue
		}
		var found []int
		if finder, ok := s.tmdb.(TMDBFindClient); ok && len(titles) <= len(unmatched) {
			found, err = s.matchLibraryGaps(ctx, finder, mediaType, titles, unmatched)
		} else {
			found, err = s.matchByOtherIDs(ctx, mediaType, unmatched)
		}
		if err != nil {
			return nil, err
		}
		for _, id := range found {
			held[personTitleKey{mediaType, id}] = true
		}
	}
	return held, nil
}

// matchLibraryGaps asks TMDB for the TMDB IDs of library titles known only by
// IMDb or TVDB ID and returns those among unmatched that the library holds.
// Each hit goes back through the presence check with the title's own IDs, so
// it counts only as presence does (a title whose files are all gone does not).
func (s *Service) matchLibraryGaps(ctx context.Context, finder TMDBFindClient, mediaType MediaType, titles []catalog.TitleWithoutTMDBID, unmatched []int) ([]int, error) {
	ids := make([]int, len(titles))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(externalIDHydrationConcurrency)
	for i, title := range titles {
		group.Go(func() error {
			id, err := finder.FindTMDBID(groupCtx, string(mediaType), title.IMDbID, title.TVDBID)
			ids[i] = id
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}
	candidates := make([]PresenceCandidate, 0, len(titles))
	for i, title := range titles {
		if ids[i] <= 0 || !slices.Contains(unmatched, ids[i]) {
			continue
		}
		candidate := PresenceCandidate{TMDBID: ids[i], IMDbID: title.IMDbID}
		if tvdbID, err := strconv.Atoi(title.TVDBID); err == nil && tvdbID > 0 {
			candidate.TVDBID = &tvdbID
		}
		candidates = append(candidates, candidate)
	}
	if len(candidates) == 0 {
		return nil, nil
	}
	matches, err := s.lookupPresence(withoutPresenceBackfill(ctx), mediaType, candidates)
	if err != nil {
		return nil, err
	}
	return availableIDs(matches), nil
}

// matchByOtherIDs looks the TMDB IDs up with their IMDb and TVDB IDs, as the
// request presence check does, and returns those the library holds. It
// writes no TMDB ID back to the catalog: this is a read.
func (s *Service) matchByOtherIDs(ctx context.Context, mediaType MediaType, tmdbIDs []int) ([]int, error) {
	ctx = withoutPresenceBackfill(context.WithValue(ctx, tmdbOnlyPresenceKey{}, false))
	matches, err := s.lookupAvailable(ctx, mediaType, tmdbIDs)
	if err != nil {
		return nil, err
	}
	return availableIDs(matches), nil
}

func availableIDs(matches map[int]PresenceMatch) []int {
	held := make([]int, 0, len(matches))
	for id, match := range matches {
		if match.Available {
			held = append(held, id)
		}
	}
	return held
}
