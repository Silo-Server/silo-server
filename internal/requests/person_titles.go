package requests

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

const (
	// personTitlesPageSize is the most titles a page holds, however many the
	// client asks for: like a Discover page, each title can cost a TMDB lookup.
	personTitlesPageSize = 20
	// personTitlesReadBudget is how many titles a page looks up at TMDB before it
	// settles for those it has. A page that has none yet looks up about three
	// times as many, because apps can take an empty page for the end of the
	// list. Only a strict rating limit gets that far.
	personTitlesReadBudget = sectionBackfillBudgetSingle * personTitlesPageSize
	personTitlesReadLimit  = 3 * personTitlesReadBudget
)

// TMDBPersonCreditsClient lists a TMDB person's movie and series credits.
// Detected by type assertion on the service's TMDBClient.
type TMDBPersonCreditsClient interface {
	PersonCredits(ctx context.Context, personID int) ([]tmdb.PersonCredit, error)
}

// PersonTitle is a title a person is credited on, with their roles on it.
type PersonTitle struct {
	MediaResult
	Roles []string
}

// PersonTitlesQuery selects a page of a person's titles outside the library.
type PersonTitlesQuery struct {
	TMDBPersonID int
	// MediaType narrows the list to movies or series; empty keeps both.
	MediaType MediaType
	// Offset is where in the person's credits the page starts: 0, or the
	// previous page's Next.
	Offset int
	Limit  int
}

// PersonTitlesPage is one page of a person's titles outside the library.
type PersonTitlesPage struct {
	Titles []PersonTitle
	// Next is the offset the next page starts at, 0 after the last credit.
	Next int
}

// EnsurePersonMissingTitlesAllowed answers ErrRequestsDisabled while requests
// are turned off and ErrForbidden when they are off for the viewer, by the same
// rule as the request status: clients hide the list wherever they hide requests.
func (s *Service) EnsurePersonMissingTitlesAllowed(ctx context.Context, viewer Viewer) error {
	if err := s.ensureRequestsEnabled(ctx); err != nil {
		return err
	}
	allowed, err := s.RequestCapabilityAllowed(ctx, viewer)
	if err != nil {
		return err
	}
	if !allowed {
		return ErrForbidden
	}
	return nil
}

// PersonMissingTitles lists the movies and series a TMDB person is credited on
// that the library does not have, newest first and undated titles last. It
// reads the credits as Discover reads a row that hides library titles: the
// viewer's rating ceiling first, then the library and the active requests.
func (s *Service) PersonMissingTitles(ctx context.Context, viewer Viewer, query PersonTitlesQuery) (PersonTitlesPage, error) {
	page := PersonTitlesPage{Titles: []PersonTitle{}}
	if s == nil || s.store == nil || s.tmdb == nil {
		return page, errRequestServiceNotConfigured
	}
	client, ok := s.tmdb.(TMDBPersonCreditsClient)
	if !ok {
		return page, errors.New("requests: tmdb client cannot list person credits")
	}
	// Any viewer can open this list, so it must not edit the library's IDs.
	ctx = withoutPresenceBackfill(withPolicyCache(ctx))
	if err := s.EnsurePersonMissingTitlesAllowed(ctx, viewer); err != nil {
		return page, err
	}
	ceiling, err := s.viewerContentCeiling(ctx, viewer)
	if err != nil {
		return page, err
	}
	credits, err := client.PersonCredits(ctx, query.TMDBPersonID)
	if errors.Is(err, tmdb.ErrNotFound) {
		// TMDB merged or removed the person: there is no filmography.
		return page, nil
	}
	if err != nil {
		return page, tmdbReadError(ctx, err)
	}
	credits = slices.DeleteFunc(slices.Clone(credits), func(credit tmdb.PersonCredit) bool {
		return query.MediaType != "" && credit.MediaType != string(query.MediaType)
	})
	slices.SortFunc(credits, newestCreditFirst)

	limit := min(query.Limit, personTitlesPageSize)
	next := min(max(query.Offset, 0), len(credits))
	held, err := s.creditsHeldByTMDBID(ctx, credits[next:])
	if err != nil {
		return page, err
	}
	lookedUp := 0
	for next < len(credits) && len(page.Titles) < limit &&
		(lookedUp < personTitlesReadBudget || len(page.Titles) == 0 && lookedUp < personTitlesReadLimit) {
		batch := credits[next:min(next+personTitlesPageSize, len(credits))]
		missing, err := s.missingCredits(ctx, viewer, batch, held, ceiling)
		if err != nil {
			return page, err
		}
		for _, credit := range batch {
			if len(page.Titles) == limit {
				break
			}
			next++
			if !held[certKey{MediaType(credit.MediaType), credit.ID}] {
				lookedUp++
			}
			if result, ok := missing[certKey{MediaType(credit.MediaType), credit.ID}]; ok {
				page.Titles = append(page.Titles, PersonTitle{MediaResult: result, Roles: credit.Roles})
			}
		}
	}
	if next < len(credits) {
		page.Next = next
	}
	return page, nil
}

// creditsHeldByTMDBID finds the credits the library has under their TMDB ID, in
// one query, so that only the others cost TMDB lookups.
func (s *Service) creditsHeldByTMDBID(ctx context.Context, credits []tmdb.PersonCredit) (map[certKey]bool, error) {
	candidates := map[MediaType][]PresenceCandidate{}
	for _, credit := range credits {
		mediaType := MediaType(credit.MediaType)
		candidates[mediaType] = append(candidates[mediaType], PresenceCandidate{TMDBID: credit.ID})
	}
	held := map[certKey]bool{}
	for mediaType, titles := range candidates {
		matches, err := s.lookupPresence(ctx, mediaType, titles)
		if err != nil {
			return nil, err
		}
		for id, match := range matches {
			held[certKey{mediaType, id}] = match.Available
		}
	}
	return held, nil
}

// missingCredits returns the titles among credits that the viewer's rating
// ceiling allows and the library does not have. Those not in held are matched
// by their other IDs too, as Discover matches them.
func (s *Service) missingCredits(ctx context.Context, viewer Viewer, credits []tmdb.PersonCredit, held map[certKey]bool, ceiling string) (map[certKey]MediaResult, error) {
	raw := &tmdb.MediaPage{Results: make([]tmdb.MediaResult, 0, len(credits))}
	for _, credit := range credits {
		if !held[certKey{MediaType(credit.MediaType), credit.ID}] {
			raw.Results = append(raw.Results, credit.MediaResult)
		}
	}
	if ceiling != "" {
		var err error
		if raw, err = s.filterPageByCeiling(ctx, raw, ceiling); err != nil {
			return nil, tmdbReadError(ctx, err)
		}
	}
	enriched, err := s.enrichPageWithCeiling(ctx, viewer, raw, "")
	if err != nil {
		return nil, err
	}
	missing := make(map[certKey]MediaResult, len(enriched.Results))
	for _, result := range enriched.Results {
		if result.Availability != AvailabilityAvailable {
			missing[certKey{result.MediaType, result.TMDBID}] = result
		}
	}
	return missing, nil
}

func newestCreditFirst(a, b tmdb.PersonCredit) int {
	// Dates are YYYY-MM-DD, so an empty one sorts last.
	return cmp.Or(
		cmp.Compare(b.ReleaseDate, a.ReleaseDate),
		cmp.Compare(a.MediaType, b.MediaType),
		cmp.Compare(a.ID, b.ID),
	)
}

// tmdbReadError reports a failed TMDB read as TMDB being unavailable, unless
// the viewer has gone.
func tmdbReadError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %w", ErrTMDBUnavailable, err)
}
