package requests

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strconv"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/access"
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

// presenceGaps is the PresenceResolver side for library titles without a TMDB
// ID: it lists them, all or those sharing a candidate's IMDb or TVDB ID, and
// matches candidates against them alone. Detected by
// type assertion; *CatalogPresence implements it.
type presenceGaps interface {
	TitlesWithoutTMDBID(ctx context.Context, mediaType MediaType, limit int) ([]catalog.TitleWithoutTMDBID, error)
	TitlesWithoutTMDBIDSharing(ctx context.Context, mediaType MediaType, candidates []PresenceCandidate) ([]catalog.TitleWithoutTMDBID, error)
	LookupWithoutTMDBID(ctx context.Context, mediaType MediaType, candidates []PresenceCandidate) (map[int]PresenceMatch, error)
}

// PersonTitle is a title a person is credited on, with the roles they had on
// it and its request state as this list's library matching sees it.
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

type titleRef struct {
	mediaType MediaType
	id        int
}

// PersonTitleKey is a missing title's place in the list: newest first,
// undated titles last, equal dates ordered by media type and then TMDB ID.
// A page resumes after a key even when the title it names has left the list.
// A title whose TMDB release date changes between pages can move across the
// key and show twice or not at all; the list pages live, like other v2 lists.
type PersonTitleKey struct {
	ReleaseDate string
	MediaType   MediaType
	TMDBID      int
}

// Key is the title's place in the list.
func (t PersonTitle) Key() PersonTitleKey {
	return titleKey(t.MediaType, t.ReleaseDate, t.TMDBID)
}

func titleKey(mediaType MediaType, releaseDate string, tmdbID int) PersonTitleKey {
	return PersonTitleKey{ReleaseDate: releaseDate, MediaType: mediaType, TMDBID: tmdbID}
}

func comparePersonTitleKeys(a, b PersonTitleKey) int {
	if (a.ReleaseDate == "") != (b.ReleaseDate == "") {
		if a.ReleaseDate == "" {
			return 1
		}
		return -1
	}
	if c := cmp.Compare(b.ReleaseDate, a.ReleaseDate); c != 0 {
		return c
	}
	if c := cmp.Compare(a.MediaType, b.MediaType); c != 0 {
		return c
	}
	return cmp.Compare(a.TMDBID, b.TMDBID)
}

// PersonTitlesQuery selects a page of a person's missing titles.
type PersonTitlesQuery struct {
	TMDBPersonID int
	// MediaType narrows the list to movies or series; empty keeps both.
	MediaType MediaType
	// After resumes the list after this key; nil starts at the newest title.
	After *PersonTitleKey
	// Limit is the page size; 0 returns the rest of the list.
	Limit int
}

// PersonTitlesPage is one page of a person's missing titles.
type PersonTitlesPage struct {
	Titles []PersonTitle
	// More reports titles after the page.
	More bool
}

// PersonMissingTitles lists a page of the movies and series a TMDB person is
// credited on that the library does not have, in PersonTitleKey order.
//
// Unlike discovery it does not require requests to be turned on: with
// requests off every title without an active request reads requests_disabled,
// so clients can still show what is missing. A profile blocked from requests
// is kept out, as it is from discovery, and the viewer's rating ceiling hides
// titles above it.
func (s *Service) PersonMissingTitles(ctx context.Context, viewer Viewer, query PersonTitlesQuery) (PersonTitlesPage, error) {
	tmdbPersonID, mediaType := query.TMDBPersonID, query.MediaType
	if s == nil || s.store == nil || s.tmdb == nil {
		return PersonTitlesPage{}, errors.New("request service is not configured")
	}
	client, ok := s.tmdb.(TMDBPersonCreditsClient)
	if !ok {
		return PersonTitlesPage{}, errors.New("requests: tmdb client cannot list person credits")
	}
	if tmdbPersonID <= 0 {
		return PersonTitlesPage{}, fmt.Errorf("%w: tmdb person id is required", ErrInvalidInput)
	}
	if mediaType != "" {
		normalized, err := normalizeMediaType(mediaType)
		if err != nil {
			return PersonTitlesPage{}, err
		}
		mediaType = normalized
	}
	// A filmography can run to hundreds of titles: match the library by TMDB
	// ID rather than one TMDB external-ID call per credit, then check the
	// rest against the library's titles without a TMDB ID (heldWithoutTMDBID).
	ctx = withTMDBOnlyPresence(withPolicyCache(ctx))
	if err := s.ensureProfileRequestsAllowed(ctx, viewer); err != nil {
		return PersonTitlesPage{}, err
	}
	ceiling, err := s.viewerContentCeiling(ctx, viewer)
	if err != nil {
		return PersonTitlesPage{}, err
	}

	credits, err := client.PersonCredits(ctx, tmdbPersonID)
	if errors.Is(err, tmdb.ErrNotFound) {
		// The stored TMDB ID is stale (merged or removed on TMDB): there is
		// no filmography to list.
		return PersonTitlesPage{Titles: []PersonTitle{}}, nil
	}
	if err != nil {
		return PersonTitlesPage{}, tmdbLookupError(ctx, err)
	}
	var unread []tmdb.MediaResult
	roles := make(map[titleRef][]string, len(credits))
	for _, credit := range credits {
		creditType, err := normalizeMediaType(MediaType(credit.MediaType))
		if err != nil || (mediaType != "" && creditType != mediaType) {
			continue
		}
		// Titles up to the cursor were on earlier pages: skip the library
		// and request checks for them.
		if query.After != nil && comparePersonTitleKeys(titleKey(creditType, credit.ReleaseDate, credit.ID), *query.After) <= 0 {
			continue
		}
		unread = append(unread, credit.MediaResult)
		roles[titleRef{creditType, credit.ID}] = credit.Roles
	}
	slices.SortFunc(unread, func(a, b tmdb.MediaResult) int {
		return comparePersonTitleKeys(creditKey(a), creditKey(b))
	})
	reader := &missingReader{service: s, viewer: viewer, credits: unread, window: query.Limit + 1}
	if query.Limit <= 0 {
		reader.window = len(unread)
	}
	missing, cut, err := s.takePage(ctx, reader, ceiling, query.Limit)
	if err != nil {
		return PersonTitlesPage{}, err
	}
	out := PersonTitlesPage{More: cut || query.Limit > 0 && len(missing) > query.Limit}
	if query.Limit > 0 && len(missing) > query.Limit {
		missing = missing[:query.Limit]
	}
	out.Titles = make([]PersonTitle, 0, len(missing))
	for _, result := range missing {
		out.Titles = append(out.Titles, PersonTitle{MediaResult: result, Roles: roles[titleRef{result.MediaType, result.TMDBID}]})
	}
	return out, nil
}

// creditKey is the place in the list of a credit that is still to be matched.
func creditKey(credit tmdb.MediaResult) PersonTitleKey {
	mediaType, _ := normalizeMediaType(MediaType(credit.MediaType))
	return titleKey(mediaType, credit.ReleaseDate, credit.ID)
}

// missingReader reads the titles the library lacks from credits in list
// order, matching one window of credits at a time, so a page pays for the
// credits it reads rather than for the rest of the filmography.
type missingReader struct {
	service *Service
	viewer  Viewer
	// credits are those still to be matched, in list order.
	credits []tmdb.MediaResult
	// window is how many credits the next round matches. It doubles each
	// round, so a filmography the library mostly holds takes few rounds.
	window int
	// ready are missing titles matched but not taken yet.
	ready []MediaResult
}

// take returns the next n missing titles, fewer once the credits run out.
func (r *missingReader) take(ctx context.Context, n int) ([]MediaResult, error) {
	for len(r.ready) < n && len(r.credits) > 0 {
		window := r.credits[:min(r.window, len(r.credits))]
		r.credits = r.credits[len(window):]
		r.window *= 2
		// The rating ceiling is applied last (takePage), so only titles the
		// library lacks have their rating looked up.
		page, err := r.service.enrichPageWithCeiling(ctx, r.viewer, &tmdb.MediaPage{Results: window}, "")
		if err != nil {
			return nil, err
		}
		held, err := r.service.heldWithoutTMDBID(ctx, page.Results)
		if err != nil {
			return nil, err
		}
		for _, result := range page.Results {
			if result.LibraryContentID == "" && !held[titleRef{result.MediaType, result.TMDBID}] {
				r.ready = append(r.ready, result)
			}
		}
	}
	taken := r.ready[:min(n, len(r.ready))]
	r.ready = r.ready[len(taken):]
	return taken, nil
}

// takePage reads up to limit+1 missing titles (all of them when limit is 0),
// the extra one telling the caller a next page exists. Under a rating
// ceiling it rates results in order, one round of concurrent lookups at a
// time, stopping once the page is full. A round where only some lookups fail
// goes on to the next. A page that ends empty after a failed lookup, or meets
// a round that fails entirely before it holds a title, is reported as a TMDB
// outage rather than an empty page; once it holds titles, a round whose
// lookups all fail ends the page at what it kept (cut), and the next page,
// starting at the first unrated title, meets the outage itself.
func (s *Service) takePage(ctx context.Context, missing *missingReader, ceiling string, limit int) (kept []MediaResult, cut bool, err error) {
	if limit <= 0 {
		limit = len(missing.credits)
	}
	if ceiling == "" {
		kept, err = missing.take(ctx, limit+1)
		return kept, false, err
	}
	anyFailed := false
	for len(kept) <= limit {
		batch, err := missing.take(ctx, certificationHydrationConcurrency)
		if err != nil {
			return nil, false, err
		}
		if len(batch) == 0 {
			break
		}
		allowed, failed, err := s.withinCeiling(ctx, batch, ceiling)
		if err != nil {
			return nil, false, err
		}
		anyFailed = anyFailed || failed > 0
		// Stop there rather than rate the rest against a TMDB that is down.
		if failed == len(batch) {
			if len(kept) == 0 {
				return nil, false, fmt.Errorf("%w: rating lookups failed", ErrTMDBUnavailable)
			}
			return kept, true, nil
		}
		// A round with some lookups answered goes on to the next: one title
		// whose lookup keeps failing costs that title, not the page.
		kept = append(kept, allowed...)
	}
	// A page left with nothing to show after a failed lookup cannot tell an
	// outage from titles above the ceiling (ratings an earlier page cached
	// still answer), so it reports the outage.
	if anyFailed && len(kept) == 0 {
		return nil, false, fmt.Errorf("%w: rating lookups failed", ErrTMDBUnavailable)
	}
	return kept, false, nil
}

// withinCeiling keeps the results rated at or under the viewer's ceiling,
// and counts the lookups that failed. A title whose rating cannot be fetched
// is hidden, as an unrated one is, so one failed TMDB call costs that title
// rather than the whole list.
func (s *Service) withinCeiling(ctx context.Context, results []MediaResult, ceiling string) ([]MediaResult, int, error) {
	client, ok := s.tmdb.(TMDBCertificationClient)
	if !ok {
		return nil, 0, errors.New("requests: tmdb client cannot resolve certifications")
	}
	allowed := make([]bool, len(results))
	lookedUp := make([]bool, len(results))
	var group errgroup.Group
	group.SetLimit(certificationHydrationConcurrency)
	for i, result := range results {
		// The client fetches detached from ctx, so stop starting lookups
		// once the viewer has gone.
		if ctx.Err() != nil {
			break
		}
		group.Go(func() error {
			if ctx.Err() == nil {
				allowed[i], lookedUp[i] = ratedWithin(ctx, client, result, ceiling)
			}
			return nil
		})
	}
	_ = group.Wait()
	if err := ctx.Err(); err != nil {
		return nil, 0, err
	}
	kept := results[:0]
	failed := 0
	for i, result := range results {
		if allowed[i] {
			kept = append(kept, result)
		}
		if !lookedUp[i] {
			failed++
		}
	}
	return kept, failed, nil
}

// ratedWithin reports whether result's rating is at or under ceiling, and
// whether the lookup succeeded. A failed lookup reads as not allowed.
func ratedWithin(ctx context.Context, client TMDBCertificationClient, result MediaResult, ceiling string) (allowed, lookedUp bool) {
	cert, err := client.GetCertification(ctx, tmdbMediaType(result.MediaType), result.TMDBID)
	if errors.Is(err, tmdb.ErrNotFound) {
		// TMDB no longer has the title: hidden like an unrated one, and not
		// a sign of an outage.
		return false, true
	}
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "requests: person title rating lookup failed; hiding it", "component", "requests", "media_type", result.MediaType, "tmdb_id", result.TMDBID, "error", err)
		}
		return false, false
	}
	return access.RatingAllowed(cert, ceiling), true
}

// heldWithoutTMDBID finds, among results the TMDB ID did not match, the
// titles the library holds under another ID only (a series scanned from TVDB
// whose TVDB entry had no TMDB link). Such a title is the one TMDB finds for
// its own IDs (matchLibraryGaps), whatever the results it is compared with, so
// the page size never decides what is missing. When the library has more such
// titles than there are unmatched results, only those sharing an IMDb or TVDB
// ID with a result are looked up, which keeps the TMDB calls to the results'
// number. A library where every title has a TMDB ID costs one query and no
// TMDB call. A lookup TMDB fails to answer fails the read: a title it might
// have matched must not list as missing.
func (s *Service) heldWithoutTMDBID(ctx context.Context, results []MediaResult) (map[titleRef]bool, error) {
	gaps, ok := s.presence.(presenceGaps)
	if !ok {
		return nil, nil
	}
	finder, ok := s.tmdb.(TMDBFindClient)
	if !ok {
		return nil, errors.New("requests: tmdb client cannot find titles by external id")
	}
	held := map[titleRef]bool{}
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
		if len(titles) > len(unmatched) {
			if titles, err = s.gapsSharingIDs(ctx, gaps, mediaType, unmatched); err != nil {
				return nil, err
			}
		}
		if len(titles) == 0 {
			continue
		}
		found, err := s.matchLibraryGaps(ctx, gaps, finder, mediaType, titles, unmatched)
		if err != nil {
			return nil, err
		}
		for _, id := range found {
			held[titleRef{mediaType, id}] = true
		}
	}
	return held, nil
}

// matchLibraryGaps asks TMDB for the TMDB IDs of library titles known only by
// IMDb or TVDB ID and returns those among unmatched that the library holds.
// Each hit goes back through the library, among titles without a TMDB ID,
// with the title's own IDs, so it counts only as presence does (a title whose
// files are all gone, or only in a disabled library, does not). It writes no
// TMDB ID back to the catalog: this is a read.
func (s *Service) matchLibraryGaps(ctx context.Context, gaps presenceGaps, finder TMDBFindClient, mediaType MediaType, titles []catalog.TitleWithoutTMDBID, unmatched []int) ([]int, error) {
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
		return nil, tmdbLookupError(ctx, err)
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
	matches, err := gaps.LookupWithoutTMDBID(withoutPresenceBackfill(ctx), mediaType, candidates)
	if err != nil {
		return nil, err
	}
	return availableIDs(matches), nil
}

// gapsSharingIDs asks TMDB for the IMDb and TVDB IDs of tmdbIDs and returns
// the library titles without a TMDB ID that share one of them.
func (s *Service) gapsSharingIDs(ctx context.Context, gaps presenceGaps, mediaType MediaType, tmdbIDs []int) ([]catalog.TitleWithoutTMDBID, error) {
	candidates := make([]PresenceCandidate, len(tmdbIDs))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(externalIDHydrationConcurrency)
	for i, id := range tmdbIDs {
		group.Go(func() error {
			if err := groupCtx.Err(); err != nil {
				return err
			}
			candidate, err := s.hydratePresenceCandidate(groupCtx, mediaType, PresenceCandidate{TMDBID: id})
			candidates[i] = candidate
			if errors.Is(err, tmdb.ErrNotFound) {
				// TMDB no longer has the title, so it has no other IDs.
				return nil
			}
			return err
		})
	}
	if err := group.Wait(); err != nil {
		return nil, tmdbLookupError(ctx, err)
	}
	return gaps.TitlesWithoutTMDBIDSharing(ctx, mediaType, candidates)
}

// tmdbLookupError reports a failed TMDB lookup as TMDB being unavailable,
// unless the viewer has gone.
func tmdbLookupError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return fmt.Errorf("%w: %w", ErrTMDBUnavailable, err)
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
