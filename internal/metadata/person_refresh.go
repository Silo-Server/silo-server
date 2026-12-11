package metadata

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

var (
	ErrPersonNotFound         = errors.New("person not found")
	ErrPersonMetadataNotFound = errors.New("no person metadata found from any provider")
)

// PersonLookupRateLimitedError reports a lookup that no provider answered
// because at least one was rate limiting. RetryAfter is the longest wait a
// provider asked for, or zero. It unwraps to ErrPersonMetadataNotFound.
type PersonLookupRateLimitedError struct {
	RetryAfter time.Duration
}

func (e *PersonLookupRateLimitedError) Error() string {
	return "person lookup rate limited by a provider"
}

func (e *PersonLookupRateLimitedError) Unwrap() error { return ErrPersonMetadataNotFound }

// RateLimitRetryAfter lets callers outside this package back off without
// importing it.
func (e *PersonLookupRateLimitedError) RateLimitRetryAfter() time.Duration { return e.RetryAfter }

// PersonAnsweredRateLimitedError comes back with a person whose lookup was
// answered and stored while another provider rate limited it. The sweep
// pauses on it, as it would ask that provider again for every person in its
// backlog; RefreshPerson's callers, which only want the person, never see it.
type PersonAnsweredRateLimitedError struct {
	RetryAfter time.Duration
}

func (e *PersonAnsweredRateLimitedError) Error() string {
	return "person lookup answered while a provider rate limited it"
}

// RateLimitRetryAfter lets callers outside this package back off without
// importing it.
func (e *PersonAnsweredRateLimitedError) RateLimitRetryAfter() time.Duration { return e.RetryAfter }

type personRefreshRepo interface {
	Get(ctx context.Context, id int64) (*models.Person, error)
	UpdateRefreshed(ctx context.Context, person models.Person, lookedUp catalog.PersonIdentity) (catalog.PersonIdentity, error)
	MarkRefreshAttempt(ctx context.Context, id int64) error
	StartRefreshAttemptUnlessStartedSince(ctx context.Context, id int64, since time.Time) (bool, error)
	RecordRefreshOutcome(ctx context.Context, id int64, identity catalog.PersonIdentity, outcome catalog.PersonRefreshOutcome) error
	ClaimRefreshCandidates(ctx context.Context, limit int) ([]int64, error)
}

// personProvidersTTL is how long resolved person providers are reused, the
// same window as the item chain cache (MetadataService.chainCacheTTL). It
// bounds how long a plugin change takes to reach person lookups on a replica
// whose InvalidateProviders was not called.
const personProvidersTTL = 60 * time.Second

type PersonRefreshService struct {
	pool           *pgxpool.Pool
	pluginResolver pluginMetadataResolver
	repo           personRefreshRepo
	imageCacher    ImageCacher
	imageCacheJobs ImageCacheJobEnqueuer
	imageResolver  interface {
		ResolveImageURL(ctx context.Context, path string, variant string) string
	}

	// providersMu guards the resolved providers every lookup shares. The
	// generation advances on InvalidateProviders, so a resolution that was
	// already running when a plugin changed is not stored.
	providersMu         sync.Mutex
	providers           []Provider
	providersExpiresAt  time.Time
	providersGeneration uint64
}

func NewPersonRefreshService(
	pool *pgxpool.Pool,
	pluginResolver pluginMetadataResolver,
	repo *catalog.PersonRepository,
) *PersonRefreshService {
	return &PersonRefreshService{
		pool:           pool,
		pluginResolver: pluginResolver,
		repo:           repo,
	}
}

// InvalidateProviders drops the resolved providers, so the next lookup sees a
// plugin that was just installed, enabled, disabled, updated or removed.
func (s *PersonRefreshService) InvalidateProviders() {
	s.providersMu.Lock()
	defer s.providersMu.Unlock()
	s.providers = nil
	s.providersExpiresAt = time.Time{}
	s.providersGeneration++
}

func (s *PersonRefreshService) SetImageCacher(cacher ImageCacher) {
	s.imageCacher = cacher
}

func (s *PersonRefreshService) SetImageCacheJobEnqueuer(enqueuer ImageCacheJobEnqueuer) {
	s.imageCacheJobs = enqueuer
}

func (s *PersonRefreshService) SetImageResolver(resolver interface {
	ResolveImageURL(ctx context.Context, path string, variant string) string
}) {
	s.imageResolver = resolver
}

func (s *PersonRefreshService) RefreshPerson(ctx context.Context, id int64) (*models.Person, error) {
	if s.repo == nil {
		return nil, fmt.Errorf("person refresh repository is not configured")
	}
	if s.pluginResolver == nil || s.pool == nil {
		return nil, fmt.Errorf("person refresh providers are not configured")
	}
	return withoutAnsweredRateLimit(s.refreshPerson(ctx, id, s.resolveProviders, time.Time{}))
}

// withoutAnsweredRateLimit drops the rate-limit signal from an answered
// lookup, for callers that only want the person.
func withoutAnsweredRateLimit(person *models.Person, err error) (*models.Person, error) {
	var answered *PersonAnsweredRateLimitedError
	if errors.As(err, &answered) {
		return person, nil
	}
	return person, err
}

// resolveProviders returns the enabled providers. Every person a sweep looks
// up asks for the same list, so it is resolved once and reused for
// personProvidersTTL. A failed resolution is not kept. Resolution reads the
// database rather than the plugins service's installation cache, which other
// replicas do not refresh on a plugin change.
func (s *PersonRefreshService) resolveProviders(ctx context.Context) ([]Provider, error) {
	s.providersMu.Lock()
	if s.providers != nil && time.Now().Before(s.providersExpiresAt) {
		providers := s.providers
		s.providersMu.Unlock()
		return providers, nil
	}
	generation := s.providersGeneration
	s.providersMu.Unlock()

	providers, err := resolveEnabledProviders(ctx, s.pluginResolver, s.pool)
	if err != nil {
		return nil, fmt.Errorf("resolve person providers: %w", err)
	}

	s.providersMu.Lock()
	if generation == s.providersGeneration {
		s.providers = providers
		s.providersExpiresAt = time.Now().Add(personProvidersTTL)
	}
	s.providersMu.Unlock()
	return providers, nil
}

// RefreshPersonUnlessStartedSince refreshes a person unless a lookup for them
// started after since: the sweep's claim, or a person page's request. Another
// API node may have looked them up meanwhile, and asking the providers twice
// would also count the outcome twice. Starting the lookup is atomic (see
// catalog.PersonRepository.StartRefreshAttemptUnlessStartedSince), so only
// one node proceeds; a skipped call returns the stored person. since comes
// from the API node's clock; a small skew against the database only risks the
// duplicate lookup this avoids.
func (s *PersonRefreshService) RefreshPersonUnlessStartedSince(ctx context.Context, id int64, since time.Time) (*models.Person, error) {
	if s.repo == nil {
		return nil, fmt.Errorf("person refresh repository is not configured")
	}
	if s.pluginResolver == nil || s.pool == nil {
		return nil, fmt.Errorf("person refresh providers are not configured")
	}
	return s.refreshPerson(ctx, id, s.resolveProviders, since)
}

// ClaimCandidates claims people due for a background lookup; see
// catalog.PersonRepository.ClaimRefreshCandidates.
func (s *PersonRefreshService) ClaimCandidates(ctx context.Context, limit int) ([]int64, error) {
	if s.repo == nil {
		return nil, fmt.Errorf("person refresh repository is not configured")
	}
	return s.repo.ClaimRefreshCandidates(ctx, limit)
}

func (s *PersonRefreshService) refreshPersonWithProviders(
	ctx context.Context,
	id int64,
	providers []Provider,
) (*models.Person, error) {
	return s.refreshPersonSince(ctx, id, providers, time.Time{})
}

func (s *PersonRefreshService) refreshPersonSince(
	ctx context.Context,
	id int64,
	providers []Provider,
	since time.Time,
) (*models.Person, error) {
	return s.refreshPerson(ctx, id, func(context.Context) ([]Provider, error) { return providers, nil }, since)
}

// refreshPerson looks the person up, unless since is set and another lookup
// started after it. resolve supplies the providers once the attempt is
// recorded, so a failure to resolve them is a failed lookup that backs off
// like any other.
func (s *PersonRefreshService) refreshPerson(
	ctx context.Context,
	id int64,
	resolve func(context.Context) ([]Provider, error),
	since time.Time,
) (*models.Person, error) {
	person, err := s.repo.Get(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, ErrPersonNotFound
		}
		return nil, fmt.Errorf("load person %d: %w", id, err)
	}
	if person == nil {
		return nil, ErrPersonNotFound
	}
	// Record the attempt before any provider I/O so the backoff survives a
	// crash mid-refresh. Unconditionally, the write is bookkeeping, not a
	// precondition: if it fails, the refresh still runs and only the backoff
	// is lost. With since set it decides which node looks the person up, so a
	// failure skips the lookup; a claim comes back when its lease runs out.
	if !since.IsZero() {
		started, err := s.repo.StartRefreshAttemptUnlessStartedSince(ctx, id, since)
		if err != nil {
			return nil, err
		}
		if !started {
			// Another lookup started after since and records its own outcome.
			return person, nil
		}
	} else if err := s.repo.MarkRefreshAttempt(ctx, id); err != nil {
		slog.WarnContext(ctx, "person refresh: failed to record refresh attempt", "component", "metadata",
			"person_id", id,
			"error", err,
		)
	}
	providers, err := resolve(ctx)
	if err != nil {
		s.recordRefreshOutcome(ctx, *person, catalog.PersonRefreshFailed)
		return nil, err
	}

	accumulator := PersonDetailResult{
		ProviderIDs: copyMap(personProviderIDs(*person)),
	}
	photoProviderID := ""
	hasMetadata := false
	// consulted and failed decide the outcome of a lookup that found nothing:
	// a 404 or an empty answer is the provider not knowing the person, while an
	// error, a timeout, or no provider that supports person lookup says nothing
	// about them.
	consulted, failed := 0, false
	rateLimited, retryAfter := false, time.Duration(0)

	for _, provider := range providers {
		personProvider, ok := provider.(PersonProvider)
		if !ok {
			continue
		}

		result, err := personProvider.GetPersonDetail(ctx, PersonDetailRequest{
			ProviderIDs: accumulator.ProviderIDs,
			Language:    "en",
		})
		if errors.Is(err, ErrPersonDetailUnsupported) {
			continue
		}
		consulted++
		if err != nil {
			if !providerDoesNotKnow(err) {
				failed = true
			}
			if class, wait := ClassifyProviderError(err); class == ProviderErrorRateLimited {
				rateLimited = true
				retryAfter = max(retryAfter, wait)
			}
			slog.WarnContext(ctx, "person refresh: provider detail lookup failed", "component", "metadata",
				"provider", provider.Slug(),
				"person_id", id,
				"error", err,
			)
			continue
		}
		if result == nil {
			continue
		}

		hasMetadata = true
		if photoProviderID == "" && strings.TrimSpace(result.PhotoPath) != "" {
			photoProviderID = provider.Slug()
		}
		MergePersonDetail(result, &accumulator, MergeFillEmpty)
		if personDetailComplete(accumulator) {
			// Later providers only fill what is still empty, and nothing the
			// page shows is. Asking them would cost a lookup per person, for
			// every person in the sweep, to learn nothing.
			break
		}
	}

	if !hasMetadata {
		outcome := catalog.PersonRefreshNotFound
		if failed || consulted == 0 {
			outcome = catalog.PersonRefreshFailed
		}
		s.recordRefreshOutcome(ctx, *person, outcome)
		if rateLimited {
			return nil, &PersonLookupRateLimitedError{RetryAfter: retryAfter}
		}
		return nil, ErrPersonMetadataNotFound
	}

	accumulator.PhotoSourcePath = providerImageSourcePath(accumulator.PhotoPath)
	if keepsLocalPhoto(*person) {
		// A cached photo a title's NFO named outranks a provider's, as local
		// artwork does on titles.
		accumulator.PhotoPath = person.PhotoPath
		accumulator.PhotoSourcePath = person.PhotoSourcePath
		accumulator.PhotoThumbhash = person.PhotoThumbhash
	} else if accumulator.PhotoSourcePath != "" {
		accumulator.PhotoPath, accumulator.PhotoThumbhash, accumulator.PhotoSourcePath = preserveCachedArtwork(
			accumulator.PhotoPath,
			accumulator.PhotoThumbhash,
			person.PhotoPath,
			person.PhotoSourcePath,
			person.PhotoThumbhash,
			true,
		)
	}

	existingDetail := personToPersonDetailResult(*person)
	MergePersonDetail(&accumulator, &existingDetail, MergeReplaceUnlocked)
	accumulator = existingDetail

	// A provider answer that can't be stored records a failure, so a
	// deterministic error (an unparseable date) backs off like any other
	// failure instead of coming back every time the attempt's lease runs out.
	refreshed, err := mergePersonIntoRecord(*person, accumulator)
	if err != nil {
		s.recordRefreshOutcome(ctx, *person, catalog.PersonRefreshFailed)
		return nil, err
	}

	stored, err := s.repo.UpdateRefreshed(ctx, refreshed, catalog.PersonIdentityOf(*person))
	if errors.Is(err, catalog.ErrPersonIdentityChanged) {
		// An admin corrected the person's ids during the lookup. The answer is
		// about the old ones, so neither it nor an outcome is stored; the
		// correction already made the person due under the new ids.
		slog.InfoContext(ctx, "person refresh: person's ids changed during the lookup; answer not stored", "component", "metadata",
			"person_id", id,
		)
		current, getErr := s.repo.Get(ctx, id)
		if errors.Is(getErr, pgx.ErrNoRows) || (getErr == nil && current == nil) {
			return nil, ErrPersonNotFound
		}
		if getErr != nil {
			return nil, fmt.Errorf("load person %d: %w", id, getErr)
		}
		if rateLimited {
			// The sweep still needs to hear about the limit.
			return current, &PersonAnsweredRateLimitedError{RetryAfter: retryAfter}
		}
		return current, nil
	}
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			// The row was merged into another person concurrently; there is no
			// longer anything to refresh under this id.
			return nil, ErrPersonNotFound
		}
		s.recordRefreshOutcome(ctx, *person, catalog.PersonRefreshFailed)
		return nil, fmt.Errorf("update person %d: %w", id, err)
	}
	// The answer is about the ids just stored: a provider can extend them,
	// and resolving an id conflict can restore one or fold in a merged
	// person's.
	refreshed.TmdbID, refreshed.ImdbID, refreshed.TvdbID = stored.TmdbID, stored.ImdbID, stored.TvdbID
	s.recordRefreshOutcome(ctx, refreshed, catalog.PersonRefreshAnswered)
	s.enqueuePersonPhoto(ctx, refreshed, accumulator.ProviderIDs, photoProviderID)

	if rateLimited {
		return &refreshed, &PersonAnsweredRateLimitedError{RetryAfter: retryAfter}
	}
	return &refreshed, nil
}

// personDetailComplete reports whether the providers asked so far filled every
// field a person lookup gathers that a person usually has: name, biography,
// birth date and photo. A person missing any of them, such as one with no
// known birth date, still consults the remaining providers.
func personDetailComplete(detail PersonDetailResult) bool {
	return strings.TrimSpace(detail.Name) != "" &&
		strings.TrimSpace(detail.Bio) != "" &&
		strings.TrimSpace(detail.BirthDate) != "" &&
		strings.TrimSpace(detail.PhotoPath) != ""
}

// recordRefreshOutcome stores a finished lookup's outcome, which decides when
// the sweep looks the person up again. Like the attempt mark it is
// bookkeeping: a failed write is logged, and the attempt's short lease then
// brings the person back. It runs even when the refresh ran out of time.
func (s *PersonRefreshService) recordRefreshOutcome(ctx context.Context, person models.Person, outcome catalog.PersonRefreshOutcome) {
	recordCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
	defer cancel()
	err := s.repo.RecordRefreshOutcome(recordCtx, person.ID, catalog.PersonIdentityOf(person), outcome)
	if errors.Is(err, pgx.ErrNoRows) {
		// The person's ids changed during the lookup, or the person is gone;
		// the outcome is about an identity they no longer have.
		slog.InfoContext(ctx, "person refresh: person changed during the lookup; outcome not recorded", "component", "metadata",
			"person_id", person.ID,
			"outcome", outcome,
		)
		return
	}
	if err != nil {
		slog.WarnContext(ctx, "person refresh: failed to record refresh outcome", "component", "metadata",
			"person_id", person.ID,
			"outcome", outcome,
			"error", err,
		)
	}
}

func (s *PersonRefreshService) enqueuePersonPhoto(ctx context.Context, person models.Person, providerIDs map[string]string, photoProviderID string) {
	if s == nil || s.imageCacheJobs == nil || !isRemoteImageSourcePath(person.PhotoSourcePath) {
		return
	}
	providerID := providerIDFromPluginURL(person.PhotoSourcePath)
	if providerID == "" {
		providerID = photoProviderID
	}
	if providerID == "" {
		providerID = primaryPersonProviderID(providerIDs)
	}
	if providerID == "" {
		providerID = "remote"
	}
	contentID := personCacheContentID(person, providerIDs, providerID)
	enqueueCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	if err := s.imageCacheJobs.Enqueue(enqueueCtx, EnqueueImageCacheJobInput{
		TargetType:        ImageCacheTargetPerson,
		TargetContentID:   strconv.FormatInt(person.ID, 10),
		SourcePath:        person.PhotoSourcePath,
		ProviderID:        providerID,
		ProviderContentID: contentID,
		ContentType:       "people",
		ImageType:         ImageCacheImageProfile,
	}); err != nil {
		slog.WarnContext(ctx, "person refresh: failed to enqueue photo cache job", "component", "metadata",
			"person_id", person.ID,
			"provider", providerID,
			"error", err,
		)
	}
}

func (s *PersonRefreshService) cachePersonPhoto(
	ctx context.Context,
	person models.Person,
	detail PersonDetailResult,
	photoProviderID string,
) (string, string, error) {
	if s.imageCacher == nil {
		return detail.PhotoPath, detail.PhotoThumbhash, nil
	}
	if strings.TrimSpace(detail.PhotoPath) == "" || detail.PhotoPath == "-" {
		return detail.PhotoPath, detail.PhotoThumbhash, nil
	}
	if !strings.Contains(detail.PhotoPath, "://") {
		return detail.PhotoPath, detail.PhotoThumbhash, nil
	}

	downloadURL := detail.PhotoPath
	if !strings.HasPrefix(downloadURL, "http://") && !strings.HasPrefix(downloadURL, "https://") {
		if s.imageResolver == nil {
			return "", "", fmt.Errorf("plugin image resolver is not configured")
		}
		downloadURL = s.imageResolver.ResolveImageURL(ctx, detail.PhotoPath, "original")
		if downloadURL == "" {
			return "", "", fmt.Errorf("resolved empty URL for %q", detail.PhotoPath)
		}
	}

	providerID := photoProviderID
	if providerID == "" {
		providerID = primaryPersonProviderID(detail.ProviderIDs)
	}
	if providerID == "" {
		providerID = "unknown"
	}

	contentID := personCacheContentID(person, detail.ProviderIDs, providerID)
	result, err := s.imageCacher.CacheImage(ctx, CacheImageRequest{
		SourceURL:   downloadURL,
		ProviderID:  providerID,
		ContentType: "people",
		ContentID:   contentID,
		ImageType:   ImagePoster,
	})
	if err != nil {
		return "", "", err
	}

	return CachedImageOriginalPath(result), result.Thumbhash, nil
}

func personProviderIDs(person models.Person) map[string]string {
	ids := map[string]string{}
	if person.TmdbID != "" {
		ids["tmdb"] = person.TmdbID
	}
	if person.ImdbID != "" {
		ids["imdb"] = person.ImdbID
	}
	if person.TvdbID != "" {
		ids["tvdb"] = person.TvdbID
	}
	if person.PlexGUID != "" {
		ids["plex"] = person.PlexGUID
	}
	return ids
}

func personToPersonDetailResult(person models.Person) PersonDetailResult {
	result := PersonDetailResult{
		Name:            person.Name,
		SortName:        person.SortName,
		Bio:             person.Bio,
		Birthplace:      person.Birthplace,
		Homepage:        person.Homepage,
		PhotoPath:       person.PhotoPath,
		PhotoSourcePath: person.PhotoSourcePath,
		PhotoThumbhash:  person.PhotoThumbhash,
		ProviderIDs:     copyMap(personProviderIDs(person)),
	}
	if person.BirthDate != nil {
		result.BirthDate = person.BirthDate.Format("2006-01-02")
	}
	if person.DeathDate != nil {
		result.DeathDate = person.DeathDate.Format("2006-01-02")
	}
	return result
}

func mergePersonIntoRecord(person models.Person, detail PersonDetailResult) (models.Person, error) {
	birthDate, err := parseOptionalPersonDate(detail.BirthDate)
	if err != nil {
		return person, fmt.Errorf("parse birth date for person %d: %w", person.ID, err)
	}
	deathDate, err := parseOptionalPersonDate(detail.DeathDate)
	if err != nil {
		return person, fmt.Errorf("parse death date for person %d: %w", person.ID, err)
	}

	person.Name = detail.Name
	person.SortName = detail.SortName
	person.Bio = detail.Bio
	person.BirthDate = birthDate
	person.DeathDate = deathDate
	person.Birthplace = detail.Birthplace
	person.Homepage = detail.Homepage
	person.PhotoPath = detail.PhotoPath
	person.PhotoSourcePath = detail.PhotoSourcePath
	person.PhotoThumbhash = detail.PhotoThumbhash
	person.TmdbID = detail.ProviderIDs["tmdb"]
	person.ImdbID = detail.ProviderIDs["imdb"]
	person.TvdbID = detail.ProviderIDs["tvdb"]
	if plexID := detail.ProviderIDs["plex"]; plexID != "" {
		person.PlexGUID = plexID
	}

	return person, nil
}

func parseOptionalPersonDate(value string) (*time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return nil, nil
	}

	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		return nil, err
	}
	return &parsed, nil
}

func primaryPersonProviderID(providerIDs map[string]string) string {
	for _, key := range []string{"tmdb", "tvdb", "imdb", "metadb"} {
		if providerIDs[key] != "" {
			return key
		}
	}
	return ""
}

func personCacheContentID(
	person models.Person,
	providerIDs map[string]string,
	providerID string,
) string {
	if providerID != "" && providerIDs[providerID] != "" {
		return providerIDs[providerID]
	}
	for _, key := range []string{"tmdb", "tvdb", "imdb", "metadb"} {
		if providerIDs[key] != "" {
			return providerIDs[key]
		}
	}
	return strconv.FormatInt(person.ID, 10)
}

// providerDoesNotKnow reports a lookup error that says the provider doesn't
// know the person: a built-in provider's HTTP 404, or a plugin's NotFound
// status, which PluginProvider passes through as is.
func providerDoesNotKnow(err error) bool {
	return isProvider404(err) || status.Code(err) == codes.NotFound
}

// keepsLocalPhoto reports whether a person's photo is a cached copy of one a
// title's NFO named (a local file or a URL), which a provider's photo does
// not replace. One still waiting for its copy gives way, so a photo that
// cannot be copied never leaves the person without one.
func keepsLocalPhoto(person models.Person) bool {
	return isLocalImageSourcePath(person.PhotoSourcePath) && isCachedImagePath(person.PhotoPath)
}
