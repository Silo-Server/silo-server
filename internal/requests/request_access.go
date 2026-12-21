package requests

import (
	"context"
	"strconv"
	"strings"
)

// RequestTitle is a title Silo has checked and named itself.
type RequestTitle struct {
	MediaType   MediaType
	Name        string
	Year        int
	ExternalIDs map[string]string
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
	input, err := normalizeCreateInput(CreateRequestInput{MediaType: mediaType, TMDBID: tmdbID})
	if err != nil {
		return nil, err
	}
	if err := s.CheckRequestAccess(ctx, viewer); err != nil {
		return nil, err
	}
	if err := s.ensureCreateAllowedByCeiling(ctx, viewer, input); err != nil {
		return nil, err
	}
	detail := s.requestDetail(ctx, input.MediaType, input.TMDBID)
	if detail == nil || strings.TrimSpace(detail.Title) == "" {
		return nil, ErrTitleUnavailable
	}
	s.enrichExternalIDs(ctx, &input)
	out := &RequestTitle{
		MediaType: input.MediaType, Name: strings.TrimSpace(detail.Title), Year: detail.Year,
		ExternalIDs: map[string]string{"tmdb": strconv.Itoa(input.TMDBID)},
	}
	if input.IMDbID != "" {
		out.ExternalIDs["imdb"] = input.IMDbID
	}
	if input.TVDBID != nil && *input.TVDBID > 0 {
		out.ExternalIDs["tvdb"] = strconv.Itoa(*input.TVDBID)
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
