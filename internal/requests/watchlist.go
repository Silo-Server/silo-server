package requests

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// WatchlistPreference reads a profile's own opt-out,
// requests.watchlist_auto_request.
type WatchlistPreference interface {
	WatchlistAutoRequest(ctx context.Context, userID int, profileID string) bool
}

// TitleObserver hears about TMDB detail fetches, so a tracked watchlist title
// refreshes its IDs at no extra TMDB cost. watchlist.Titles implements it.
type TitleObserver interface {
	ObservedDetail(ctx context.Context, mediaType string, tmdbID int, detail *tmdb.MediaDetail)
	ObservedNotFound(ctx context.Context, mediaType string, tmdbID int)
}

// SetWatchlistPreference wires the profile opt-out. Without one every profile
// counts as opted in.
func (s *Service) SetWatchlistPreference(p WatchlistPreference) { s.watchlistPref = p }

// SetTitleObserver wires the observer GetDetail reports its TMDB reads to.
func (s *Service) SetTitleObserver(o TitleObserver) { s.titleObserver = o }

// StoreWatchlistPreference resolves the opt-out from the profile's stored
// settings. A read failure counts as opted out: a request is a side effect
// the profile may have turned off.
type StoreWatchlistPreference struct {
	Stores userstore.UserStoreProvider
}

// WatchlistAutoRequest implements WatchlistPreference.
func (p StoreWatchlistPreference) WatchlistAutoRequest(ctx context.Context, userID int, profileID string) bool {
	if p.Stores == nil || profileID == "" {
		return false
	}
	fail := func(msg string, err error) bool {
		slog.WarnContext(ctx, "watchlist request preference unavailable",
			"component", "requests", "step", msg, "profile_id", profileID, "error", err)
		return false
	}
	store, err := p.Stores.ForUser(ctx, userID)
	if err != nil {
		return fail("opening user store failed", err)
	}
	contract, err := settingscontract.Load()
	if err != nil {
		return fail("loading settings contract failed", err)
	}
	resolved, err := settingsresolve.New(contract).Resolve(ctx, store,
		settingsresolve.Context{ProfileID: profileID},
		[]string{settingskeys.RequestsWatchlistAutoRequest}, nil)
	if err != nil {
		return fail("reading setting values failed", err)
	}
	if len(resolved) != 1 {
		return false
	}
	var enabled bool
	if err := json.Unmarshal(resolved[0].Value, &enabled); err != nil {
		return fail("decoding the setting failed", err)
	}
	return enabled
}

func (s *Service) watchlistAutoRequest(ctx context.Context, viewer Viewer) bool {
	if s.watchlistPref == nil {
		return true
	}
	return s.watchlistPref.WatchlistAutoRequest(ctx, viewer.UserID, viewer.ProfileID)
}

// WatchlistRequestsEnabled reports whether a watchlist add requests for the
// viewer: requests and watchlist requests are on for the server, the profile
// has not opted out, and the account may request.
func (s *Service) WatchlistRequestsEnabled(ctx context.Context, viewer Viewer) (bool, error) {
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return false, err
	}
	if !settings.RequestsEnabled || !settings.WatchlistRequests {
		return false, nil
	}
	if !s.watchlistAutoRequest(ctx, viewer) {
		return false, nil
	}
	return s.RequestCapabilityAllowed(ctx, viewer)
}

// WatchlistCeiling gates the watchlist-title operations, which live on the
// requests surface: it answers ErrRequestsDisabled while requests are off,
// ErrForbidden for a profile blocked from requests (the titles come from
// TMDB, like discovery), and otherwise the viewer's parental rating ceiling
// ("" = unrestricted).
// A title above the ceiling is hidden from the viewer's watchlist the way
// Discover hides it.
func (s *Service) WatchlistCeiling(ctx context.Context, viewer Viewer) (string, error) {
	if err := validateViewer(viewer); err != nil {
		return "", err
	}
	if err := s.ensureDiscoveryAllowed(ctx, viewer); err != nil {
		return "", err
	}
	return s.viewerContentCeiling(ctx, viewer)
}

// WatchlistTitleDetail fetches the TMDB detail of a title being added to the
// viewer's watchlist. It answers ErrNotFound when TMDB has no such title or
// the title is above the viewer's rating ceiling, as GetDetail does, and
// reports the read to the title observer.
func (s *Service) WatchlistTitleDetail(ctx context.Context, viewer Viewer, mediaType MediaType, tmdbID int) (*tmdb.MediaDetail, error) {
	if s == nil || s.store == nil || s.tmdb == nil {
		return nil, fmt.Errorf("request service is not configured")
	}
	ceiling, err := s.WatchlistCeiling(ctx, viewer)
	if err != nil {
		return nil, err
	}
	mediaType, err = normalizeMediaType(mediaType)
	if err != nil {
		return nil, err
	}
	if tmdbID <= 0 {
		return nil, fmt.Errorf("%w: tmdb id is required", ErrInvalidInput)
	}
	raw, err := s.tmdb.GetMediaDetail(ctx, string(mediaType), tmdbID)
	s.observeDetail(ctx, mediaType, tmdbID, raw, err)
	switch {
	case errors.Is(err, tmdb.ErrNotFound):
		return nil, ErrNotFound
	case err != nil:
		return nil, err
	case raw == nil:
		return nil, ErrNotFound
	}
	// The US certification alone, as the discovery filter and the stored
	// watchlist snapshot use it; a missing one fails closed.
	if ceiling != "" && !access.RatingAllowed(raw.USCertification, ceiling) {
		return nil, ErrNotFound
	}
	return raw, nil
}

// WatchlistTitle is what the watchlist knows about a title it asks to
// request: its IDs and the stored display fields.
type WatchlistTitle struct {
	MediaType    MediaType
	TMDBID       int
	IMDbID       string
	TVDBID       int
	Title        string
	Year         int
	PosterPath   string
	BackdropPath string
	Overview     string
	// FormerTMDBIDs are IDs TMDB replaced; a request made under one of them
	// is still the title's request.
	FormerTMDBIDs []int
	// Synced marks an automatic import. A provider can list a title again
	// after its request was declined, withdrawn or removed.
	Synced bool
}

func (t WatchlistTitle) presenceCandidate() PresenceCandidate {
	candidate := PresenceCandidate{TMDBID: t.TMDBID, IMDbID: strings.TrimSpace(t.IMDbID)}
	if t.TVDBID > 0 {
		tvdb := t.TVDBID
		candidate.TVDBID = &tvdb
	}
	return candidate
}

// WatchlistKey names a title in the WatchlistRequestStates answer.
type WatchlistKey struct {
	MediaType MediaType
	TMDBID    int
}

// WatchlistRequestStates checks availability using stored IDs, without a TMDB call.
// The bridge adds plugin records and per-title limits.
func (s *Service) WatchlistRequestStates(ctx context.Context, viewer Viewer, titles []WatchlistTitle) (map[WatchlistKey]RequestState, error) {
	out := make(map[WatchlistKey]RequestState, len(titles))
	if len(titles) == 0 {
		return out, nil
	}
	byType := map[MediaType][]WatchlistTitle{}
	for _, t := range titles {
		mediaType, err := normalizeMediaType(t.MediaType)
		if err != nil || t.TMDBID <= 0 {
			continue
		}
		t.MediaType = mediaType
		byType[mediaType] = append(byType[mediaType], t)
	}
	for mediaType, group := range byType {
		candidates := make([]PresenceCandidate, len(group))
		for i, t := range group {
			candidates[i] = t.presenceCandidate()
		}
		presence, err := s.lookupPresence(ctx, mediaType, candidates)
		if err != nil {
			return nil, err
		}
		for _, t := range group {
			key := WatchlistKey{MediaType: mediaType, TMDBID: t.TMDBID}
			out[key] = requestStateFor(presence[t.TMDBID].Available)
		}
	}
	return out, nil
}

// observeDetail reports a GetDetail TMDB read to the title observer.
func (s *Service) observeDetail(ctx context.Context, mediaType MediaType, tmdbID int, detail *tmdb.MediaDetail, err error) {
	if s.titleObserver == nil {
		return
	}
	switch {
	case errors.Is(err, tmdb.ErrNotFound):
		s.titleObserver.ObservedNotFound(ctx, string(mediaType), tmdbID)
	case err == nil && detail != nil:
		s.titleObserver.ObservedDetail(ctx, string(mediaType), tmdbID, detail)
	}
}
