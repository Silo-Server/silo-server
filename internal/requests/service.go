package requests

import (
	"context"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/requests/discoverrows"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type TMDBClient interface {
	SearchMedia(ctx context.Context, mediaType, query string, page int) (*tmdb.MediaPage, error)
	ChartPage(ctx context.Context, params tmdb.ChartParams, page int) (*tmdb.MediaPage, error)
	GetMediaDetail(ctx context.Context, mediaType string, id int) (*tmdb.MediaDetail, error)
	DiscoverPage(ctx context.Context, mediaType string, params tmdb.DiscoverParams, page int) (*tmdb.MediaPage, error)
}

type TMDBExternalIDClient interface {
	GetExternalIDs(ctx context.Context, mediaType string, id int) (*tmdb.ExternalIDs, error)
}

// TMDBExternalIDRefresher bypasses the client's external-ID cache. Detected by
// type assertion, like TMDBExternalIDClient.
type TMDBExternalIDRefresher interface {
	RefreshExternalIDs(ctx context.Context, mediaType string, id int) (*tmdb.ExternalIDs, error)
}

// TMDBCertificationClient resolves a title's content rating. Detected by type
// assertion on the service's TMDBClient, like TMDBExternalIDClient.
type TMDBCertificationClient interface {
	GetCertification(ctx context.Context, mediaType string, id int) (string, error)
}

// TMDBSeriesCastClient returns a series' cast across its whole run. Detected
// by type assertion on the service's TMDBClient, like TMDBExternalIDClient.
type TMDBSeriesCastClient interface {
	GetSeriesCast(ctx context.Context, id int) ([]tmdb.MediaCastMember, error)
}

const externalIDHydrationConcurrency = 4

const certificationHydrationConcurrency = 8

type ContentRatingResolver interface {
	// MaxContentRating returns the profile's content-rating ceiling. Empty
	// string means "no ceiling".
	MaxContentRating(ctx context.Context, userID int, profileID string) (string, error)
}

// TVDBIDResolver finds a series' TVDB ID from its other IDs when TMDB has no
// TVDB cross-reference, by asking the configured metadata providers (TVDB's own
// remote-ID search). It returns 0 when no provider knows the series.
type TVDBIDResolver interface {
	ResolveSeriesTVDBID(ctx context.Context, tmdbID int, imdbID string) (int, error)
}

type Service struct {
	store             Store
	tmdb              TMDBClient
	animeIndex        AnimeIndex
	presence          PresenceResolver
	entitlements      ContentRatingResolver
	groupProvider     access.GroupPolicyProvider
	users             access.UserRepository
	profiles          userstore.UserStoreProvider
	tvdbResolver      TVDBIDResolver
	watchlistPref     WatchlistPreference
	titleObserver     TitleObserver
	discoverSnapshots DiscoverSnapshots
	discoverRefresher DiscoverListRefresher
	usage             func(context.Context, int, int) (int, error)
	pluginSupport     func(context.Context) (seasons, follows bool, err error)
	Now               func() time.Time
}

type DiscoverySection struct {
	Key          string        `json:"key"`
	Title        string        `json:"title"`
	Page         int           `json:"page"`
	TotalPages   int           `json:"total_pages"`
	TotalResults int           `json:"total_results"`
	Results      []MediaResult `json:"results"`
	// NextPage is the cursor to request for the following page, needed when
	// backfill (a rating ceiling, or a row hiding titles the library has)
	// consumes more than one source page per request (page+1 would repeat
	// consumed pages). 0 when there are no more pages; on the v2 layout, past
	// TotalPages instead after a multi-page read reached the end. Additive v1
	// field; absent (0) also when plain page+1 semantics apply.
	NextPage int `json:"next_page,omitempty"`
}

func NewService(store Store, tmdbClient TMDBClient, presence PresenceResolver) *Service {
	return &Service{
		store:    store,
		tmdb:     tmdbClient,
		presence: presence,
		Now:      func() time.Time { return time.Now().UTC() },
	}
}

func (s *Service) SetEntitlementResolver(r ContentRatingResolver) { s.entitlements = r }

func (s *Service) SetGroupPolicyProvider(p access.GroupPolicyProvider) { s.groupProvider = p }

// SetUserRepository wires the account loader so the per-user requests_allowed
// override is honored on top of the access group's gate.
func (s *Service) SetUserRepository(users access.UserRepository) { s.users = users }

// SetProfileStores wires the profile loader so a profile's own requests block
// applies on top of the account's switch. Without it no profile is blocked.
func (s *Service) SetProfileStores(stores userstore.UserStoreProvider) { s.profiles = stores }

// SetUsage supplies the active plugin's count for account usage reports.
func (s *Service) SetUsage(count func(context.Context, int, int) (int, error)) { s.usage = count }

// SetPluginSupport reads both flags from one selection, so a plugin
// switch cannot give a client a mix of two plugins' capabilities.
func (s *Service) SetPluginSupport(check func(context.Context) (seasons, follows bool, err error)) {
	s.pluginSupport = check
}

func (s *Service) moreSeasonsRequestable(ctx context.Context) (bool, error) {
	if s.pluginSupport == nil {
		return false, nil
	}
	seasons, _, err := s.pluginSupport(ctx)
	return seasons, err
}

// SetTVDBIDResolver wires the metadata-provider fallback used when TMDB has no
// TVDB ID for a requested series.
func (s *Service) SetTVDBIDResolver(r TVDBIDResolver) { s.tvdbResolver = r }

// Propagate lookup errors. Treating them as an unrestricted rating could leak adult content.
func (s *Service) viewerContentCeiling(ctx context.Context, viewer Viewer) (string, error) {
	if s.entitlements == nil {
		return "", nil
	}
	return s.entitlements.MaxContentRating(ctx, viewer.UserID, viewer.ProfileID)
}

type certKey struct {
	mediaType MediaType
	id        int
}

// hydrateCertifications resolves content ratings for every unique
// (mediaType, id) pair on the page. The TMDB client caches certifications
// title-keyed with a long TTL, so in steady state this issues no requests.
func (s *Service) hydrateCertifications(ctx context.Context, raw *tmdb.MediaPage) (map[certKey]string, error) {
	client, ok := s.tmdb.(TMDBCertificationClient)
	if !ok {
		return nil, fmt.Errorf("requests: tmdb client cannot resolve certifications")
	}

	keys := make([]certKey, 0, len(raw.Results))
	seen := map[certKey]bool{}
	for _, item := range raw.Results {
		mediaType, err := normalizeMediaType(MediaType(item.MediaType))
		if err != nil || item.ID <= 0 {
			continue
		}
		key := certKey{mediaType: mediaType, id: item.ID}
		if !seen[key] {
			seen[key] = true
			keys = append(keys, key)
		}
	}

	certs := make([]string, len(keys))
	group, gctx := errgroup.WithContext(ctx)
	group.SetLimit(certificationHydrationConcurrency)
	for i, key := range keys {
		i, key := i, key
		group.Go(func() error {
			cert, err := client.GetCertification(gctx, tmdbMediaType(key.mediaType), key.id)
			if err != nil {
				return err
			}
			certs[i] = cert
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		return nil, err
	}

	out := make(map[certKey]string, len(keys))
	for i, key := range keys {
		out[key] = certs[i]
	}
	return out, nil
}

// Row backfill: fail-closed filtering hides most of a TMDB page for a
// restricted profile (typically 15+ of 20, since unrated titles are
// dropped), which renders as a nearly empty carousel; a row that hides titles
// the library has thins out the same way. To compensate, such a row page
// consumes consecutive source pages, starting at the requested page, until
// enough titles survive or the per-request page budget is spent (see
// fillRowPage).
//
// Pagination stays honest through two properties: `page` keeps the source's
// own cursor semantics (same as for unrestricted viewers), and the response's
// next_page reports the cursor after the last source page actually consumed.
// Every survivor from a consumed page is returned and no consumed page is
// partially dropped, so resuming at next_page never skips or repeats an
// allowed title. The one exception is the Discover page itself: a row there
// shows at most its limit, and a row it trims loses its cursor (its see all
// page starts again at page 1). The budget also bounds the cold-cache cost: a
// permissive ceiling (R/TV-MA) fills from one page and stops immediately,
// while a strict ceiling spends at most the budget per request.
const (
	// Per-request source page budgets. A single row's page (its see all
	// page) can afford a deeper scan than the Discover page, which renders
	// every row at once: on a cold certification cache each consumed page
	// costs up to 20 cert lookups against the client's rate limiter. A
	// Discover page row reads ceil(limit/20) pages, plus one when it filters
	// (see firstRowPage), so its worst case is rows x that x 20 lookups; a
	// layout preview reads sectionBackfillBudgetAggregate pages per row.
	// Steady state is unaffected: certifications are cached for 7 days,
	// shared across all profiles.
	sectionBackfillBudgetSingle    = 5
	sectionBackfillBudgetAggregate = 2
	sectionResultsPerPage          = discoverrows.PageSize
	sectionBackfillMaxPage         = 500 // TMDB hard-caps page at 500
)

// ensureCreateAllowedByCeiling rejects request submissions for titles above
// the viewer's rating ceiling. List filtering alone is cosmetic — the create
// endpoint is directly callable with a guessable TMDB id.
func (s *Service) ensureCreateAllowedByCeiling(ctx context.Context, viewer Viewer, input CreateRequestInput) error {
	ceiling, err := s.viewerContentCeiling(ctx, viewer)
	if err != nil {
		return err
	}
	if ceiling == "" {
		return nil
	}
	client, ok := s.tmdb.(TMDBCertificationClient)
	if !ok {
		return fmt.Errorf("requests: tmdb client cannot resolve certifications")
	}
	cert, err := client.GetCertification(ctx, tmdbMediaType(input.MediaType), input.TMDBID)
	if err != nil {
		return err
	}
	if !access.RatingAllowed(cert, ceiling) {
		return ErrForbidden
	}
	return nil
}

// filterPageByCeiling drops results whose certification exceeds the ceiling,
// failing closed on missing or unrecognized certifications. TMDB's own
// certification.lte pre-filter (applied on browse paths) is not trusted for
// this: it ranks "NR" below "G" and matches titles when any one of several
// US cert entries qualifies, both of which leak over-ceiling titles.
// TotalPages/TotalResults are intentionally left as TMDB reported them —
// recomputing them would require scanning every page, and short pages are
// benign for the carousel/browse UIs.
func (s *Service) filterPageByCeiling(ctx context.Context, raw *tmdb.MediaPage, ceiling string) (*tmdb.MediaPage, error) {
	certs, err := s.hydrateCertifications(ctx, raw)
	if err != nil {
		return nil, err
	}
	filtered := *raw
	filtered.Results = make([]tmdb.MediaResult, 0, len(raw.Results))
	for _, item := range raw.Results {
		mediaType, err := normalizeMediaType(MediaType(item.MediaType))
		if err != nil || item.ID <= 0 {
			continue
		}
		if access.RatingAllowed(certs[certKey{mediaType: mediaType, id: item.ID}], ceiling) {
			filtered.Results = append(filtered.Results, item)
		}
	}
	return &filtered, nil
}

func (s *Service) Search(ctx context.Context, viewer Viewer, query string, mediaType MediaType, page int) (*MediaPage, error) {
	if s == nil || s.store == nil || s.tmdb == nil {
		return nil, fmt.Errorf("request service is not configured")
	}
	if err := s.ensureDiscoveryAllowed(ctx, viewer); err != nil {
		return nil, err
	}
	mediaType, err := normalizeSearchMediaType(mediaType)
	if err != nil {
		return nil, err
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("%w: query is required", ErrInvalidInput)
	}
	raw, err := s.tmdb.SearchMedia(ctx, string(mediaType), query, page)
	if err != nil {
		return nil, err
	}
	return s.enrichPage(ctx, viewer, raw)
}

// GetDetail fetches a TMDB detail payload and overlays the same availability /
// request-state signals used by search and discovery. Recommendations carry
// their own per-item state so the detail page can render them as request cards.
func (s *Service) GetDetail(ctx context.Context, viewer Viewer, mediaType MediaType, tmdbID int) (*MediaDetail, error) {
	if s == nil || s.store == nil || s.tmdb == nil {
		return nil, fmt.Errorf("request service is not configured")
	}
	if err := s.ensureDiscoveryAllowed(ctx, viewer); err != nil {
		return nil, err
	}
	mediaType, err := normalizeMediaType(mediaType)
	if err != nil {
		return nil, err
	}
	if tmdbID <= 0 {
		return nil, fmt.Errorf("%w: tmdb id is required", ErrInvalidInput)
	}

	raw, err := s.tmdb.GetMediaDetail(ctx, string(mediaType), tmdbID)
	// A watchlist title tracking this TMDB ID refreshes from the read.
	s.observeDetail(ctx, mediaType, tmdbID, raw, err)
	if err != nil {
		return nil, err
	}
	if raw == nil {
		return nil, ErrNotFound
	}

	// Deep-linking a detail page must not bypass the discovery rating filter.
	// The guard uses the US-only enforcement certification (GetCertification,
	// cached), NOT raw.ContentRating: the display rating falls back to any
	// country's cert, and a foreign "PG"/"G" is the same string as the US
	// rating, so it would pass the US ladder. ErrNotFound rather than
	// ErrForbidden: a restricted profile shouldn't learn the title exists.
	ceiling, err := s.viewerContentCeiling(ctx, viewer)
	if err != nil {
		return nil, err
	}
	if ceiling != "" {
		client, ok := s.tmdb.(TMDBCertificationClient)
		if !ok {
			return nil, fmt.Errorf("requests: tmdb client cannot resolve certifications")
		}
		cert, err := client.GetCertification(ctx, tmdbMediaType(mediaType), tmdbID)
		if err != nil {
			return nil, err
		}
		if !access.RatingAllowed(cert, ceiling) {
			return nil, ErrNotFound
		}
	}

	primaryPresence, err := s.lookupAvailable(ctx, mediaType, []int{raw.ID})
	if err != nil {
		return nil, err
	}
	primaryMatch := primaryPresence[raw.ID]
	// A series counts as available only when every aired season is complete;
	// until then its missing seasons can be requested.
	available := primaryMatch.Available
	var seasons []RequestSeason
	if mediaType == MediaTypeSeries {
		counts, err := s.seasonCounts(ctx, primaryMatch)
		if err != nil {
			return nil, err
		}
		seasons = requestSeasons(raw, counts)
		if available && seriesHasOpenSeason(raw, counts) {
			more, err := s.moreSeasonsRequestable(ctx)
			if err != nil {
				return nil, err
			}
			available = !more
		}
	}
	primaryState := requestStateFor(available)

	detail := &MediaDetail{
		MediaType:           mediaType,
		TMDBID:              raw.ID,
		IMDbID:              raw.IMDbID,
		Title:               raw.Title,
		OriginalTitle:       raw.OriginalTitle,
		Tagline:             raw.Tagline,
		Overview:            raw.Overview,
		PosterPath:          raw.PosterPath,
		BackdropPath:        raw.BackdropPath,
		ReleaseDate:         raw.ReleaseDate,
		Year:                raw.Year,
		Runtime:             raw.Runtime,
		Genres:              raw.Genres,
		VoteAverage:         raw.VoteAverage,
		VoteCount:           raw.VoteCount,
		Status:              raw.Status,
		Homepage:            raw.Homepage,
		ContentRating:       raw.ContentRating,
		ProductionCompanies: raw.ProductionCompanies,
		NumberOfSeasons:     raw.NumberOfSeasons,
		NumberOfEpisodes:    raw.NumberOfEpisodes,
		FirstAirDate:        raw.FirstAirDate,
		LastAirDate:         raw.LastAirDate,
		Networks:            raw.Networks,
		Director:            raw.Director,
		Creators:            raw.Creators,
		Availability:        availabilityValue(primaryMatch.Available),
		LibraryContentID:    primaryMatch.ContentID,
		Request:             primaryState,
		Seasons:             seasons,
	}
	if raw.TVDBID > 0 {
		tvdb := raw.TVDBID
		detail.TVDBID = &tvdb
	}
	if len(raw.Recommendations) > 0 {
		recPage := &tmdb.MediaPage{Results: raw.Recommendations}
		enriched, err := s.enrichPageWithCeiling(ctx, recPage, ceiling)
		if err != nil {
			return nil, err
		}
		detail.Recommendations = enriched.Results
	}

	cast := raw.Cast
	if mediaType == MediaTypeSeries {
		// TMDB's plain credits list only a series' latest season, which
		// leaves a long-running series with no cast.
		if wholeRun := s.seriesCast(ctx, raw.ID); len(wholeRun) > 0 {
			cast = wholeRun
		}
	}
	if len(cast) > 0 {
		detail.Cast = make([]MediaCastMember, 0, len(cast))
		for _, member := range cast {
			detail.Cast = append(detail.Cast, MediaCastMember{
				Name:        member.Name,
				Character:   member.Character,
				ProfilePath: member.ProfilePath,
				Order:       member.Order,
			})
		}
	}

	return detail, nil
}

func (s *Service) attachLibraryContent(ctx context.Context, reqs ...*Request) error {
	if s == nil || s.presence == nil || len(reqs) == 0 {
		return nil
	}

	type requestKey struct {
		mediaType MediaType
		tmdbID    int
	}

	candidatesByType := map[MediaType][]PresenceCandidate{}
	requestsByKey := map[requestKey][]*Request{}
	seen := map[requestKey]bool{}
	for _, req := range reqs {
		if req == nil || req.TMDBID <= 0 {
			continue
		}
		key := requestKey{mediaType: req.MediaType, tmdbID: req.TMDBID}
		requestsByKey[key] = append(requestsByKey[key], req)
		if seen[key] {
			continue
		}
		seen[key] = true
		candidatesByType[req.MediaType] = append(candidatesByType[req.MediaType], requestPresenceCandidate(*req))
	}

	// Season requests whose series is in the library, by series content ID,
	// so one query reads every series' season counts.
	seasonRequests := map[string][]*Request{}
	for mediaType, candidates := range candidatesByType {
		matches, err := s.lookupPresence(ctx, mediaType, candidates)
		if err != nil {
			return err
		}
		for tmdbID, match := range matches {
			if !match.Available || strings.TrimSpace(match.ContentID) == "" {
				continue
			}
			for _, req := range requestsByKey[requestKey{mediaType: mediaType, tmdbID: tmdbID}] {
				req.LibraryContentID = match.ContentID
				if req.MediaType == MediaTypeSeries && len(req.Seasons) > 0 {
					seasonRequests[match.ContentID] = append(seasonRequests[match.ContentID], req)
				}
			}
		}
	}
	resolver, ok := s.presence.(SeasonPresenceResolver)
	if !ok || len(seasonRequests) == 0 {
		return nil
	}
	bySeries, err := resolver.SeasonAvailability(ctx, slices.Collect(maps.Keys(seasonRequests)))
	if err != nil {
		return err
	}
	for series, reqs := range seasonRequests {
		for _, req := range reqs {
			req.SeasonProgress = seasonProgress(req.Seasons, bySeries[series])
		}
	}
	return nil
}

func (s *Service) GetSettings(ctx context.Context, viewer Viewer) (Settings, error) {
	if !viewer.IsAdmin {
		return Settings{}, ErrForbidden
	}
	return s.store.GetSettings(ctx)
}

func (s *Service) GetFeatureStatus(ctx context.Context, viewer Viewer) (FeatureStatus, error) {
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return FeatureStatus{}, err
	}
	// Rating enforcement is active when the wiring can resolve both a
	// profile ceiling and per-title certifications; with either missing the
	// server behaves like an older version, and clients should know that.
	hasRatings := s.entitlements != nil
	_, hasCerts := s.tmdb.(TMDBCertificationClient)
	status := FeatureStatus{
		RequestsEnabled:            settings.RequestsEnabled,
		RatingRestrictionsEnforced: hasRatings && hasCerts,
	}
	if settings.RequestsEnabled {
		if s.pluginSupport != nil {
			status.MissingSeasonsRequestable, status.FollowSupported, err = s.pluginSupport(ctx)
			if err != nil {
				return FeatureStatus{}, err
			}
		}
		// The account's own permission is left to the caller, which reads
		// it for the request capability anyway.
		status.WatchlistRequests = settings.WatchlistRequests && viewer.UserID != 0 && s.watchlistAutoRequest(ctx, viewer)
		if status.ProfileRequestsBlocked, err = s.profileRequestsBlocked(ctx, viewer); err != nil {
			return FeatureStatus{}, err
		}
		status.FollowSupported = status.FollowSupported && !status.ProfileRequestsBlocked && viewer.GrantedAppKeyID == ""
	}
	return status, nil
}

func (s *Service) ensureRequestsEnabled(ctx context.Context) error {
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return err
	}
	if !settings.RequestsEnabled {
		return ErrRequestsDisabled
	}
	return nil
}

// ensureViewerRequestsAllowed enforces the viewer's resolved requests gate:
// the account override on top of the access group, then the profile's own
// block. The account loader is required: without it the gate could only see
// the group layer, which would silently ignore a per-user deny, so a missing
// repository is a wiring error rather than a permissive fallback.
func (s *Service) ensureViewerRequestsAllowed(ctx context.Context, viewer Viewer) error {
	if s.users == nil {
		return fmt.Errorf("requests: user repository is not configured")
	}
	user, err := s.users.GetByID(ctx, viewer.UserID)
	if err != nil {
		return ErrForbidden
	}
	effective, err := access.EffectivePolicyForUser(ctx, user, s.groupProvider)
	if err != nil {
		return ErrForbidden
	}
	if !effective.RequestsAllowed {
		return ErrForbidden
	}
	return s.ensureProfileRequestsAllowed(ctx, viewer)
}

// seriesCast returns a series' whole-run cast, or nil when the TMDB client
// cannot supply it. The caller then keeps the cast it already has.
func (s *Service) seriesCast(ctx context.Context, tmdbID int) []tmdb.MediaCastMember {
	client, ok := s.tmdb.(TMDBSeriesCastClient)
	if !ok {
		return nil
	}
	cast, err := client.GetSeriesCast(ctx, tmdbID)
	if err != nil {
		if ctx.Err() == nil {
			slog.WarnContext(ctx, "requests: series cast read failed; showing the latest season's cast", "component", "requests", "tmdb_id", tmdbID, "err", err)
		}
		return nil
	}
	return cast
}

// ensureDiscoveryAllowed gates request discovery, which browses TMDB rather
// than the library: requests must be on, and the viewer's profile must not be
// blocked from requests. The library's parental controls reach discovery only
// as a US certification filter, so a household manager blocks a profile to
// keep it out entirely. An account denied requests keeps discovery; its
// clients hide the feature on the capability's allowed flag.
func (s *Service) ensureDiscoveryAllowed(ctx context.Context, viewer Viewer) error {
	if err := s.ensureRequestsEnabled(ctx); err != nil {
		return err
	}
	return s.ensureProfileRequestsAllowed(ctx, viewer)
}

// ensureProfileRequestsAllowed answers ErrForbidden when the household
// manager has blocked the viewer's profile from requests, or the profile does
// not exist. A viewer without a profile has no profile block.
func (s *Service) ensureProfileRequestsAllowed(ctx context.Context, viewer Viewer) error {
	blocked, err := s.profileRequestsBlocked(ctx, viewer)
	if err != nil {
		return err
	}
	if blocked {
		return ErrForbidden
	}
	return nil
}

func (s *Service) profileRequestsBlocked(ctx context.Context, viewer Viewer) (bool, error) {
	if s.profiles == nil || strings.TrimSpace(viewer.ProfileID) == "" {
		return false, nil
	}
	store, err := s.profiles.ForUser(ctx, viewer.UserID)
	if err != nil {
		return false, fmt.Errorf("requests: opening user store: %w", err)
	}
	profile, err := store.GetProfile(ctx, viewer.ProfileID)
	if err != nil {
		return false, fmt.Errorf("requests: loading profile: %w", err)
	}
	return profile == nil || profile.RequestsBlocked, nil
}

func (s *Service) GetUserLimit(ctx context.Context, viewer Viewer, userID int) (*UserLimit, error) {
	if !viewer.IsAdmin {
		return nil, ErrForbidden
	}
	if userID <= 0 {
		return nil, fmt.Errorf("%w: invalid user id", ErrInvalidInput)
	}
	if store, ok := s.store.(interface {
		UserExists(context.Context, int) (bool, error)
	}); ok {
		exists, err := store.UserExists(ctx, userID)
		if err != nil {
			return nil, err
		}
		if !exists {
			return nil, ErrNotFound
		}
	}
	limit, err := s.store.GetUserLimit(ctx, userID)
	if err != nil {
		return nil, err
	}
	if limit != nil {
		return limit, nil
	}
	return &UserLimit{
		UserID:       userID,
		LimitMode:    LimitModeInherit,
		ApprovalMode: ApprovalModeInherit,
	}, nil
}

func (s *Service) ListIntegrations(ctx context.Context, viewer Viewer) ([]Integration, error) {
	if !viewer.IsAdmin {
		return nil, ErrForbidden
	}
	return s.store.ListIntegrations(ctx)
}

// LayeredPolicy is the request policy an account gets, without its usage:
// the server's settings, then its access group's limits, then its own, a
// layer set to inherit deferring to the next; allowed is the account's
// requests switch. A server admin is never capped by a quota from any layer,
// though a block still applies. Every reader of an account's request
// authority uses it.
func LayeredPolicy(settings Settings, allowed bool, group *GroupLimit, limit *UserLimit, admin bool) EffectivePolicy {
	policy := EffectivePolicy{
		RequestsEnabled: settings.RequestsEnabled,
		MaxRequests:     settings.GlobalMaxRequests,
		WindowDays:      settings.GlobalWindowDays,
		AutoApprove:     settings.GlobalAutoApprovalEnabled,
		Blocked:         !allowed,
	}
	if policy.WindowDays <= 0 {
		policy.WindowDays = 7
	}
	// The account's own limits win, then its access group's, then the
	// server's; a layer set to inherit defers to the next.
	limitMode, maxRequests, windowDays := LimitModeInherit, (*int)(nil), (*int)(nil)
	approval := ApprovalModeInherit
	layers := []*UserLimit{}
	if g := group; g != nil {
		layers = append(layers, &UserLimit{LimitMode: g.LimitMode, MaxRequests: g.MaxRequests, WindowDays: g.WindowDays, ApprovalMode: g.ApprovalMode})
	}
	if limit != nil {
		layers = append(layers, limit)
	}
	for _, layer := range layers {
		if layer.LimitMode != "" && layer.LimitMode != LimitModeInherit {
			limitMode, maxRequests, windowDays = layer.LimitMode, layer.MaxRequests, layer.WindowDays
		}
		if layer.ApprovalMode != "" && layer.ApprovalMode != ApprovalModeInherit {
			approval = layer.ApprovalMode
		}
	}
	switch limitMode {
	case LimitModeBlocked:
		policy.Blocked = true
	case LimitModeUnlimited:
		policy.Unlimited = true
	case LimitModeCustom:
		if maxRequests != nil {
			policy.MaxRequests = *maxRequests
		}
		if windowDays != nil && *windowDays > 0 {
			policy.WindowDays = *windowDays
		}
	}
	switch approval {
	case ApprovalModeBlocked:
		policy.Blocked = true
	case ApprovalModeManual:
		policy.AutoApprove = false
	case ApprovalModeAuto:
		policy.AutoApprove = true
	}
	if admin {
		policy.Unlimited = true
	}

	return policy
}

// EffectivePolicy supplies the account usage report. Decisions about a
// specific title go through the request portal's media-type grants.
func (s *Service) EffectivePolicy(ctx context.Context, userID int) (EffectivePolicy, error) {
	settings, err := s.store.GetSettings(ctx)
	if err != nil {
		return EffectivePolicy{}, err
	}
	limit, err := s.store.GetUserLimit(ctx, userID)
	if err != nil {
		return EffectivePolicy{}, err
	}
	viewerAccess, err := s.viewerRequestAccess(ctx, userID)
	if err != nil {
		return EffectivePolicy{}, err
	}

	policy := LayeredPolicy(settings, viewerAccess.allowed, viewerAccess.group, limit, viewerAccess.admin)
	policy.WindowStart = s.now().AddDate(0, 0, -policy.WindowDays)
	if !policy.Unlimited {
		if s.usage != nil {
			policy.Used, err = s.usage(ctx, userID, policy.WindowDays)
			if err != nil {
				return EffectivePolicy{}, err
			}
		}
		policy.Remaining = max(0, policy.MaxRequests-policy.Used)
	}
	return policy, nil
}

func (s *Service) enrichPage(ctx context.Context, viewer Viewer, raw *tmdb.MediaPage) (*MediaPage, error) {
	ceiling, err := s.viewerContentCeiling(ctx, viewer)
	if err != nil {
		return nil, err
	}
	return s.enrichPageWithCeiling(ctx, raw, ceiling)
}

// enrichPageWithCeiling is enrichPage for callers that already resolved the
// viewer's rating ceiling (discovery, browse, detail). The production
// resolver loads the user, profile, and policy on every call, so resolving
// once per request instead of again per page matters — DiscoverAll otherwise
// doubles to 12 resolutions per load.
func (s *Service) enrichPageWithCeiling(ctx context.Context, raw *tmdb.MediaPage, ceiling string) (*MediaPage, error) {
	if raw == nil {
		return &MediaPage{Results: []MediaResult{}}, nil
	}
	var err error
	if ceiling != "" {
		// Filtering before the presence lookups below means
		// those (and their external-ID hydration) only pay for surviving items.
		raw, err = s.filterPageByCeiling(ctx, raw, ceiling)
		if err != nil {
			return nil, err
		}
	}
	idsByType := map[MediaType][]int{}
	for _, item := range raw.Results {
		mediaType, err := normalizeMediaType(MediaType(item.MediaType))
		if err != nil || item.ID <= 0 {
			continue
		}
		idsByType[mediaType] = append(idsByType[mediaType], item.ID)
	}

	available := map[MediaType]map[int]PresenceMatch{}
	for mediaType, ids := range idsByType {
		presence, err := s.lookupAvailable(ctx, mediaType, ids)
		if err != nil {
			return nil, err
		}
		available[mediaType] = presence
	}

	out := &MediaPage{
		Page:         raw.Page,
		TotalPages:   raw.TotalPages,
		TotalResults: raw.TotalResults,
		Results:      make([]MediaResult, 0, len(raw.Results)),
	}
	for _, item := range raw.Results {
		mediaType, err := normalizeMediaType(MediaType(item.MediaType))
		if err != nil || item.ID <= 0 {
			continue
		}
		match := available[mediaType][item.ID]
		state := requestStateFor(match.Available)
		out.Results = append(out.Results, MediaResult{
			MediaType:        mediaType,
			TMDBID:           item.ID,
			Title:            item.Title,
			Year:             item.Year,
			Overview:         item.Overview,
			PosterPath:       item.PosterPath,
			BackdropPath:     item.BackdropPath,
			ReleaseDate:      item.ReleaseDate,
			Popularity:       item.Popularity,
			VoteAverage:      item.VoteAverage,
			Availability:     availabilityValue(match.Available),
			LibraryContentID: match.ContentID,
			Request:          state,
		})
	}
	return out, nil
}

func (s *Service) lookupPresence(ctx context.Context, mediaType MediaType, candidates []PresenceCandidate) (map[int]PresenceMatch, error) {
	if s.presence == nil {
		return map[int]PresenceMatch{}, nil
	}
	return s.presence.Lookup(ctx, mediaType, candidates)
}

func requestPresenceCandidate(req Request) PresenceCandidate {
	candidate := PresenceCandidate{
		TMDBID: req.TMDBID,
		IMDbID: strings.TrimSpace(req.IMDbID),
	}
	if req.TVDBID != nil && *req.TVDBID > 0 {
		tvdbID := *req.TVDBID
		candidate.TVDBID = &tvdbID
	}
	return candidate
}

func (s *Service) hydratePresenceCandidate(ctx context.Context, mediaType MediaType, candidate PresenceCandidate) PresenceCandidate {
	if candidate.TMDBID <= 0 {
		return candidate
	}
	client, ok := s.tmdb.(TMDBExternalIDClient)
	if !ok {
		return candidate
	}
	externalIDs, err := client.GetExternalIDs(ctx, tmdbMediaType(mediaType), candidate.TMDBID)
	if err != nil || externalIDs == nil {
		return candidate
	}
	if candidate.IMDbID == "" {
		candidate.IMDbID = strings.TrimSpace(externalIDs.IMDbID)
	}
	if candidate.TVDBID == nil && externalIDs.TVDBID > 0 {
		tvdbID := externalIDs.TVDBID
		candidate.TVDBID = &tvdbID
	}
	return candidate
}

func (s *Service) hydratePresenceCandidates(ctx context.Context, mediaType MediaType, candidates []PresenceCandidate) []PresenceCandidate {
	if len(candidates) == 0 {
		return candidates
	}
	if _, ok := s.tmdb.(TMDBExternalIDClient); !ok {
		return candidates
	}

	hydrated := append([]PresenceCandidate(nil), candidates...)
	if externalIDHydrationConcurrency <= 1 {
		for i := range hydrated {
			if ctx.Err() != nil {
				return hydrated
			}
			hydrated[i] = s.hydratePresenceCandidate(ctx, mediaType, hydrated[i])
		}
		return hydrated
	}

	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(externalIDHydrationConcurrency)
	for i := range hydrated {
		if groupCtx.Err() != nil {
			break
		}
		i := i
		group.Go(func() error {
			if err := groupCtx.Err(); err != nil {
				return err
			}
			hydrated[i] = s.hydratePresenceCandidate(groupCtx, mediaType, hydrated[i])
			return nil
		})
	}
	_ = group.Wait()
	return hydrated
}

func tmdbMediaType(mediaType MediaType) string {
	if mediaType == MediaTypeSeries {
		return "tv"
	}
	return "movie"
}

func (s *Service) lookupAvailable(ctx context.Context, mediaType MediaType, ids []int) (map[int]PresenceMatch, error) {
	if s.presence == nil {
		return map[int]PresenceMatch{}, nil
	}
	candidates := make([]PresenceCandidate, 0, len(ids))
	for _, id := range ids {
		if id > 0 {
			candidates = append(candidates, PresenceCandidate{TMDBID: id})
		}
	}
	candidates = s.hydratePresenceCandidates(ctx, mediaType, candidates)
	matches, err := s.lookupPresence(ctx, mediaType, candidates)
	if err != nil {
		return nil, err
	}
	return matches, nil
}

// enrichExternalIDs fills missing IMDb and TVDB IDs from TMDB and, for a
// series still without a TVDB ID, from the metadata providers.
func (s *Service) enrichExternalIDs(ctx context.Context, input *CreateRequestInput) {
	// Only TMDB's own IMDb ID is trusted for the provider lookup. A
	// caller-supplied one may be stale or belong to another series, and a TVDB
	// match found by it can't always be checked against the TMDB ID.
	lookupIMDbID := ""
	if client, ok := s.tmdb.(TMDBExternalIDClient); ok {
		externalIDs, err := client.GetExternalIDs(ctx, tmdbMediaType(input.MediaType), input.TMDBID)
		// A cached answer may predate an ID correction.
		if refresher, ok := s.tmdb.(TMDBExternalIDRefresher); ok && input.MediaType == MediaTypeSeries &&
			input.TVDBID == nil && err == nil && (externalIDs == nil || externalIDs.TVDBID <= 0) {
			if fresh, refreshErr := refresher.RefreshExternalIDs(ctx, tmdbMediaType(input.MediaType), input.TMDBID); refreshErr == nil {
				externalIDs = fresh
			}
		}
		if err == nil && externalIDs != nil {
			lookupIMDbID = strings.TrimSpace(externalIDs.IMDbID)
			if input.IMDbID == "" {
				input.IMDbID = strings.TrimSpace(externalIDs.IMDbID)
			}
			if input.TVDBID == nil && externalIDs.TVDBID > 0 {
				tvdbID := externalIDs.TVDBID
				input.TVDBID = &tvdbID
			}
		}
	}
	if input.MediaType == MediaTypeSeries && input.TVDBID == nil && s.tvdbResolver != nil {
		tvdbID, err := s.tvdbResolver.ResolveSeriesTVDBID(ctx, input.TMDBID, lookupIMDbID)
		if tvdbID > 0 {
			input.TVDBID = &tvdbID
		} else if err != nil {
			slog.WarnContext(ctx, "requests: resolve series tvdb id via metadata providers failed", "component", "requests",
				"tmdb_id", input.TMDBID, "err", err)
		}
	}
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now().UTC()
}

// The request portal applies permissions, open records and per-type limits.
func requestStateFor(available bool) RequestState {
	if available {
		return RequestState{Reason: "already_available"}
	}
	return RequestState{Requestable: true}
}

func validateViewer(viewer Viewer) error {
	if viewer.UserID == 0 {
		return ErrForbidden
	}
	if strings.TrimSpace(viewer.ProfileID) == "" {
		return fmt.Errorf("%w: profile is required", ErrInvalidInput)
	}
	return nil
}

func normalizeUserLimit(limit UserLimit) (UserLimit, error) {
	if limit.UserID <= 0 {
		return UserLimit{}, fmt.Errorf("%w: invalid user id", ErrInvalidInput)
	}
	switch limit.LimitMode {
	case "", LimitModeInherit:
		limit.LimitMode = LimitModeInherit
		limit.MaxRequests = nil
		limit.WindowDays = nil
	case LimitModeCustom:
		if limit.MaxRequests == nil || limit.WindowDays == nil || *limit.MaxRequests < 0 || *limit.WindowDays <= 0 {
			return UserLimit{}, fmt.Errorf("%w: custom limits require max_requests >= 0 and window_days > 0", ErrInvalidInput)
		}
	case LimitModeUnlimited:
		limit.MaxRequests = nil
		limit.WindowDays = nil
	case LimitModeBlocked:
		limit.MaxRequests = nil
		limit.WindowDays = nil
	default:
		return UserLimit{}, fmt.Errorf("%w: invalid limit mode", ErrInvalidInput)
	}
	switch limit.ApprovalMode {
	case "", ApprovalModeInherit:
		limit.ApprovalMode = ApprovalModeInherit
	case ApprovalModeManual, ApprovalModeAuto, ApprovalModeBlocked:
	default:
		return UserLimit{}, fmt.Errorf("%w: invalid approval mode", ErrInvalidInput)
	}
	return limit, nil
}

func normalizeMediaType(mediaType MediaType) (MediaType, error) {
	switch MediaType(strings.ToLower(strings.TrimSpace(string(mediaType)))) {
	case MediaTypeMovie:
		return MediaTypeMovie, nil
	case MediaTypeSeries, "tv":
		return MediaTypeSeries, nil
	default:
		return "", ErrInvalidMediaType
	}
}

func normalizeSearchMediaType(mediaType MediaType) (MediaType, error) {
	switch MediaType(strings.ToLower(strings.TrimSpace(string(mediaType)))) {
	case "", MediaTypeAll:
		return MediaTypeAll, nil
	case MediaTypeMovie:
		return MediaTypeMovie, nil
	case MediaTypeSeries, "tv":
		return MediaTypeSeries, nil
	default:
		return "", ErrInvalidMediaType
	}
}

func availabilityValue(available bool) Availability {
	if available {
		return AvailabilityAvailable
	}
	return AvailabilityMissing
}

// maxRouteTitleResults bounds the admin title search.
const maxRouteTitleResults = 10

// SearchRouteTitles finds titles to try the routing rules on. It is the
// admins' own search: it works while requests are turned off and applies no
// viewer's rating ceiling.
func (s *Service) SearchRouteTitles(ctx context.Context, viewer Viewer, mediaType MediaType, query string) ([]tmdb.MediaResult, error) {
	if !viewer.IsAdmin {
		return nil, ErrForbidden
	}
	mediaType, err := normalizeMediaType(mediaType)
	if err != nil {
		return nil, err
	}
	query = strings.TrimSpace(query)
	if query == "" {
		return nil, fmt.Errorf("%w: search text is required", ErrInvalidInput)
	}
	if s.tmdb == nil {
		return nil, ErrIntegrationUnreachable
	}
	page, err := s.tmdb.SearchMedia(ctx, string(mediaType), query, 1)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrIntegrationUnreachable, err)
	}
	out := []tmdb.MediaResult{}
	if page == nil {
		return out, nil
	}
	for _, result := range page.Results {
		if len(out) == maxRouteTitleResults {
			break
		}
		if resultType, err := normalizeMediaType(MediaType(result.MediaType)); err == nil && resultType == mediaType && result.ID > 0 {
			out = append(out, result)
		}
	}
	return out, nil
}

// RequestsEnabled reports whether requests are on for the server, so a
// surface that offers request features can leave them out while they are off.
func (s *Service) RequestsEnabled(ctx context.Context) (bool, error) {
	settings, err := s.store.GetSettings(ctx)
	return settings.RequestsEnabled, err
}
