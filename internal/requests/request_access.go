package requests

import (
	"context"
	"errors"
	"slices"
	"strconv"
	"strings"
	"sync"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
)

// RequestTitle is a title Silo has checked and named itself.
type RequestTitle struct {
	MediaType   MediaType
	Name        string
	Year        int
	PosterPath  string
	ExternalIDs map[string]string
	// Seasons are a series' seasons as TMDB lists them, the specials included.
	Seasons []tmdb.SeasonSummary
	// Facts are what the built-in system's routing rules match on.
	Facts RoutingFacts
}

// CheckTitleRequest reports whether the viewer may ask for this title at all,
// whichever request system would carry it out: requests are on, the account
// and profile may use them, and the title is within the profile's rating
// limit. It returns the title with the server's own name and IDs, never the
// client's.
func (s *Service) CheckTitleRequest(ctx context.Context, viewer Viewer, mediaType MediaType, tmdbID int) (*RequestTitle, error) {
	if err := validateViewer(viewer); err != nil {
		return nil, err
	}
	mediaType, err := normalizeMediaType(mediaType)
	if err != nil {
		return nil, err
	}
	if err := s.CheckTitleAccess(ctx, viewer, mediaType, tmdbID); err != nil {
		return nil, err
	}
	detail := s.requestDetail(ctx, mediaType, tmdbID)
	if detail == nil || strings.TrimSpace(detail.Title) == "" {
		return nil, ErrTitleUnavailable
	}
	input := CreateRequestInput{MediaType: mediaType, TMDBID: tmdbID}
	s.enrichExternalIDs(ctx, &input)
	out := &RequestTitle{
		MediaType: mediaType, Name: strings.TrimSpace(detail.Title), Year: detail.Year, PosterPath: tmdbImagePathOrEmpty(detail.PosterPath),
		ExternalIDs: map[string]string{"tmdb": strconv.Itoa(tmdbID)}, Seasons: detail.Seasons,
		Facts: s.routingFacts(ctx, detail),
	}
	if input.IMDbID != "" {
		out.ExternalIDs["imdb"] = input.IMDbID
	}
	if input.TVDBID != nil && *input.TVDBID > 0 {
		out.ExternalIDs["tvdb"] = strconv.Itoa(*input.TVDBID)
	}
	return out, nil
}

// TitleFacts looks up what rules match a title on. It fails with
// ErrTitleUnavailable when the metadata service cannot say.
func (s *Service) TitleFacts(ctx context.Context, mediaType MediaType, tmdbID int) (RoutingFacts, error) {
	detail := s.requestDetail(ctx, mediaType, tmdbID)
	if detail == nil {
		return RoutingFacts{}, ErrTitleUnavailable
	}
	return s.routingFacts(ctx, detail), nil
}

// CheckTitleAccess is CheckTitleRequest for a title Silo named before: a
// profile with a rating limit may not ask for more of a title above it.
func (s *Service) CheckTitleAccess(ctx context.Context, viewer Viewer, mediaType MediaType, tmdbID int) error {
	if err := s.CheckRequestAccess(ctx, viewer); err != nil {
		return err
	}
	if tmdbID <= 0 {
		return ErrForbidden
	}
	return s.ensureCreateAllowedByCeiling(ctx, viewer, CreateRequestInput{MediaType: mediaType, TMDBID: tmdbID})
}

// SeesHousehold reports whether the viewer's profile may see and manage the
// requests of the account's other profiles. One that is blocked from requests
// or has a rating limit sees only its own: the others may name titles it is
// kept from.
func (s *Service) SeesHousehold(ctx context.Context, viewer Viewer) (bool, error) {
	blocked, err := s.profileRequestsBlocked(ctx, viewer)
	if err != nil || blocked {
		return false, err
	}
	ceiling, err := s.viewerContentCeiling(ctx, viewer)
	return ceiling == "", err
}

// WithinCeiling reports which of these ratings, given by someone else, are
// within the profile's rating limit. An empty one is within no limit.
func (s *Service) WithinCeiling(ctx context.Context, viewer Viewer, ratings ...string) ([]bool, error) {
	ceiling, err := s.viewerContentCeiling(ctx, viewer)
	if err != nil {
		return nil, err
	}
	out := make([]bool, len(ratings))
	for i, rating := range ratings {
		out[i] = access.RatingAllowed(rating, ceiling)
	}
	return out, nil
}

// CheckRequestAccess reports whether requests are on and the viewer's account
// and profile may use them.
func (s *Service) CheckRequestAccess(ctx context.Context, viewer Viewer) error {
	if err := s.ensureRequestsEnabled(ctx); err != nil {
		return err
	}
	return s.ensureViewerRequestsAllowed(ctx, viewer)
}

// AttachLibrary fills in, for requests another system made, what the library
// holds of their titles: the content ID and the progress of their seasons.
func (s *Service) AttachLibrary(ctx context.Context, reqs ...*Request) error {
	if len(reqs) == 0 {
		return nil
	}
	return s.attachLibraryContent(ctx, reqs...)
}

// WithinRatingLimits returns which of these titles are within the profile's
// rating limit. One whose rating is not known, or cannot be read now, is
// within no limit. Without a limit it looks nothing up.
func (s *Service) WithinRatingLimits(ctx context.Context, viewer Viewer, titles []WatchlistKey) (map[WatchlistKey]bool, error) {
	out := make(map[WatchlistKey]bool, len(titles))
	ceiling, err := s.viewerContentCeiling(ctx, viewer)
	if err != nil {
		return nil, err
	}
	if ceiling == "" {
		for _, title := range titles {
			out[title] = true
		}
		return out, nil
	}
	client, ok := s.tmdb.(TMDBCertificationClient)
	if !ok {
		return nil, errors.New("requests: tmdb client cannot resolve certifications")
	}
	var mu sync.Mutex
	var group errgroup.Group
	group.SetLimit(certificationHydrationConcurrency)
	for _, title := range titles {
		group.Go(func() error {
			rating, err := client.GetCertification(ctx, tmdbMediaType(title.MediaType), title.TMDBID)
			if err == nil && access.RatingAllowed(rating, ceiling) {
				mu.Lock()
				defer mu.Unlock()
				out[title] = true
			}
			return nil
		})
	}
	return out, group.Wait()
}

// RequestedBefore returns which of these titles the viewer's profile ever
// requested, whatever became of the request.
func (s *Service) RequestedBefore(ctx context.Context, viewer Viewer, titles []WatchlistTitle) (map[WatchlistKey]bool, error) {
	ids := map[MediaType][]int{}
	for _, title := range titles {
		ids[title.MediaType] = append(ids[title.MediaType], title.tmdbIDs()...)
	}
	requested := map[MediaType]map[int]bool{}
	for mediaType, group := range ids {
		var err error
		if requested[mediaType], err = s.store.ListRequestedTMDB(ctx, viewer, mediaType, group); err != nil {
			return nil, err
		}
	}
	out := map[WatchlistKey]bool{}
	for _, title := range titles {
		if slices.ContainsFunc(title.tmdbIDs(), func(id int) bool { return requested[title.MediaType][id] }) {
			out[WatchlistKey{MediaType: title.MediaType, TMDBID: title.TMDBID}] = true
		}
	}
	return out, nil
}

// WithinRatingLimit reports whether a title is within the profile's rating
// limit. One whose rating is not known is within no limit.
func (s *Service) WithinRatingLimit(ctx context.Context, viewer Viewer, mediaType MediaType, tmdbID int) (bool, error) {
	err := s.ensureCreateAllowedByCeiling(ctx, viewer, CreateRequestInput{MediaType: mediaType, TMDBID: tmdbID})
	if errors.Is(err, ErrForbidden) {
		return false, nil
	}
	return err == nil, err
}
