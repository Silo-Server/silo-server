package watchlist

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/metadata/tmdb"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// Media types a watchlist title can have, as TMDB details report them.
const (
	mediaTypeMovie  = "movie"
	mediaTypeSeries = "series"
)

// TitleState is a watchlist title's standing on TMDB.
type TitleState string

const (
	// TitleActive is a title TMDB lists under its current ID.
	TitleActive TitleState = "active"
	// TitleNeedsReview is a title whose TMDB ID was deleted and whose other
	// IDs led to several candidates. The user picks one.
	TitleNeedsReview TitleState = "needs_review"
	// TitleRemoved is a title whose TMDB ID was deleted and whose other IDs
	// led nowhere. The entry stays until the user removes it.
	TitleRemoved TitleState = "removed"
)

// Title is a movie or series some profile watchlisted before the library had
// it, with the display snapshot from its last TMDB check.
type Title struct {
	ID             int64
	MediaType      string // "movie" or "series"
	TMDBID         int
	IMDbID         string
	TVDBID         int
	Title          string
	Year           int
	ReleaseDate    *time.Time
	PosterPath     string
	Certification  string // US certification
	VoteAverage    *float64
	State          TitleState
	NotFoundCount  int
	LastNotFoundAt *time.Time
	CheckedAt      *time.Time
	NextCheckAt    time.Time
	CreatedAt      time.Time
	UpdatedAt      time.Time
	// FormerTMDBIDs are the TMDB IDs the title held before TMDB repointed
	// it. Requests made under one of them still belong to the title.
	FormerTMDBIDs []int
}

// Key returns the title's current TMDB identity.
func (t Title) Key() TitleKey { return TitleKey{MediaType: t.MediaType, TMDBID: t.TMDBID} }

// Snapshot returns the title's stored IDs and display fields, as a TMDB
// detail last reported them.
func (t Title) Snapshot() Snapshot {
	return Snapshot{
		MediaType:     t.MediaType,
		TMDBID:        t.TMDBID,
		IMDbID:        t.IMDbID,
		TVDBID:        t.TVDBID,
		Title:         t.Title,
		Year:          t.Year,
		ReleaseDate:   t.ReleaseDate,
		PosterPath:    t.PosterPath,
		Certification: t.Certification,
		VoteAverage:   t.VoteAverage,
		FormerTMDBIDs: t.FormerTMDBIDs,
	}
}

// Entry is one profile's watchlist entry for a title.
type Entry struct {
	Title   Title
	AddedAt time.Time
}

// PageKey is the keyset position of an entry in a profile's list, which is
// ordered by added_at then title id, both descending.
func (e Entry) PageKey() PageKey { return PageKey{AddedAt: e.AddedAt, TitleID: e.Title.ID} }

// PageKey is a keyset cursor position. TitleID is internal and must be
// wrapped in an opaque cursor before it reaches a client.
type PageKey struct {
	AddedAt time.Time
	TitleID int64
}

// TitleKey names a title by media type and a TMDB ID it has held.
type TitleKey struct {
	MediaType string
	TMDBID    int
}

// TitleIDs is a title with the external IDs TMDB has for it, which can match a
// library item that carries no TMDB ID.
type TitleIDs struct {
	TitleKey
	IMDbID string
	TVDBID int
}

// Key returns the snapshot's TMDB identity.
func (s Snapshot) Key() TitleKey { return TitleKey{MediaType: s.MediaType, TMDBID: s.TMDBID} }

// Snapshot is what a TMDB detail says about a title: its current IDs and the
// fields a watchlist page displays.
type Snapshot struct {
	MediaType     string
	TMDBID        int
	IMDbID        string
	TVDBID        int
	Title         string
	Year          int
	ReleaseDate   *time.Time
	PosterPath    string
	Certification string
	VoteAverage   *float64
	// FormerTMDBIDs is filled from a stored title; a TMDB detail has none.
	FormerTMDBIDs []int
}

// SnapshotFromDetail converts a TMDB movie or series detail. A title without
// votes has no rating rather than a zero one.
func SnapshotFromDetail(d *tmdb.MediaDetail) (Snapshot, error) {
	if d == nil {
		return Snapshot{}, errors.New("watchlist: nil tmdb detail")
	}
	if d.MediaType != mediaTypeMovie && d.MediaType != mediaTypeSeries {
		return Snapshot{}, fmt.Errorf("watchlist: unsupported media type %q", d.MediaType)
	}
	if d.ID <= 0 {
		return Snapshot{}, fmt.Errorf("watchlist: invalid tmdb id %d", d.ID)
	}
	snap := Snapshot{
		MediaType:     d.MediaType,
		TMDBID:        d.ID,
		IMDbID:        strings.TrimSpace(d.IMDbID),
		TVDBID:        max(d.TVDBID, 0),
		Title:         d.Title,
		Year:          d.Year,
		PosterPath:    d.PosterPath,
		Certification: d.USCertification,
	}
	date := d.ReleaseDate
	if date == "" {
		date = d.FirstAirDate
	}
	if parsed, err := time.Parse(time.DateOnly, date); err == nil {
		snap.ReleaseDate = &parsed
	}
	if d.VoteCount > 0 {
		vote := d.VoteAverage
		snap.VoteAverage = &vote
	}
	return snap, nil
}

// Viewer is the profile a watchlist call acts for, with the access filter
// that decides which library items it can see.
type Viewer struct {
	UserID    int
	ProfileID string
	Access    catalog.AccessFilter
}

// Effects runs the side effects of a manual watchlist add when promotion moves
// an entry onto the library watchlist: the provider export event, the
// recommendations refresh and the realtime user_state.changed event.
// handlers.PersonalDataHandler implements it.
type Effects interface {
	WatchlistPromoted(ctx context.Context, userID int, profileID, contentID string)
}

// TitleCatalog is the slice of the catalog titles need.
type TitleCatalog interface {
	ResolveProviderAliases(ctx context.Context, aliases []catalog.ProviderAlias) (map[int64][]string, error)
	ItemProviderAliasesForIDs(ctx context.Context, contentIDs []string) ([]catalog.ProviderAlias, error)
	HasItemWithoutTMDBID(ctx context.Context, mediaType string, contentIDs []string) (bool, error)
	EnsureAccessibleIDs(ctx context.Context, contentIDs []string, filter catalog.AccessFilter) (map[string]bool, error)
}

// TitleTMDB is the slice of the TMDB client ID repair needs.
type TitleTMDB interface {
	GetMediaDetail(ctx context.Context, mediaType string, id int) (*tmdb.MediaDetail, error)
	FindByExternalID(ctx context.Context, source, externalID string) ([]tmdb.MediaResult, error)
}

// promotionStore is the slice of the user store promotion writes through.
// Pass the notification-wrapped provider so a promoted series queues an
// interest recompute.
type promotionStore interface {
	AddPromotedWatchlistEntry(ctx context.Context, profileID, mediaItemID string, addedAt time.Time, source string) (bool, error)
	GetWatchlistEntry(ctx context.Context, profileID, mediaItemID string) (*userstore.WatchlistEntry, error)
	ListWatchlistByMediaItems(ctx context.Context, profileID string, mediaItemIDs []string) (map[string]bool, error)
}

const (
	// maxChecksPerRead bounds the TMDB checks one list read starts.
	maxChecksPerRead = 3
	// maxConcurrentChecks bounds the checks running on this node.
	maxConcurrentChecks = 4
	// maxConcurrentPromotions bounds the promotions on this node that hold a
	// title lock while writing to the library watchlist.
	maxConcurrentPromotions = 4
	checkTimeout            = 30 * time.Second
	// claimLease is how long a claimed check is reserved for its node; a node
	// that dies mid-check releases it by letting it expire.
	claimLease = time.Hour
	// notFoundConfirmGap separates the two 404s that confirm a deletion.
	notFoundConfirmGap = 24 * time.Hour
	errorBackoff       = 6 * time.Hour
	recentRelease      = 180 * 24 * time.Hour
	checkRecent        = 24 * time.Hour
	checkSettled       = 30 * 24 * time.Hour
)

// nextCheckAfterSuccess is the cadence for a title TMDB answered for: daily
// while its release is unknown, upcoming or recent (IDs still settle), then
// monthly.
func nextCheckAfterSuccess(now time.Time, releaseDate *time.Time) time.Time {
	if releaseDate == nil || releaseDate.After(now) || now.Sub(*releaseDate) <= recentRelease {
		return now.Add(checkRecent)
	}
	return now.Add(checkSettled)
}

// Titles keeps profiles' watchlist entries for titles the library doesn't
// have: adding and removing them, moving them onto the library watchlist once
// the library has the title (promotion), and keeping their TMDB IDs current
// (repair). Repair has no scheduled task: detail views and list reads drive
// it.
type Titles struct {
	repo     *titlesRepo
	catalog  TitleCatalog
	storeFor func(ctx context.Context, userID int) (promotionStore, error)
	tmdb     TitleTMDB
	effects  Effects
	now      func() time.Time

	checkSlots   chan struct{}
	checks       sync.WaitGroup
	binder       userstore.SessionBinder
	promoteSlots chan struct{}
}

// NewTitles builds the service. stores should be the notification-wrapped
// provider. tmdbClient may be nil, which disables repair; effects may be nil.
func NewTitles(pool *pgxpool.Pool, items TitleCatalog, stores userstore.UserStoreProvider, tmdbClient TitleTMDB, effects Effects) *Titles {
	t := &Titles{
		repo:         &titlesRepo{pool: pool},
		catalog:      items,
		tmdb:         tmdbClient,
		effects:      effects,
		now:          func() time.Time { return time.Now().UTC() },
		checkSlots:   make(chan struct{}, maxConcurrentChecks),
		promoteSlots: make(chan struct{}, maxConcurrentPromotions),
	}
	t.binder, _ = stores.(userstore.SessionBinder)
	if stores != nil {
		t.storeFor = func(ctx context.Context, userID int) (promotionStore, error) {
			return stores.ForUser(ctx, userID)
		}
	}
	return t
}

// SetEffects wires the promotion side effects after construction, for callers
// whose Effects implementation is built later.
func (s *Titles) SetEffects(effects Effects) {
	if s != nil {
		s.effects = effects
	}
}

// Add puts the title from a TMDB detail on the viewer's watchlist. Adding a
// title already there keeps its original added_at; inserted reports whether
// this call created the entry.
func (s *Titles) Add(ctx context.Context, v Viewer, detail *tmdb.MediaDetail) (Entry, bool, error) {
	snap, err := SnapshotFromDetail(detail)
	if err != nil {
		return Entry{}, false, err
	}
	now := s.now()
	return s.repo.add(ctx, v.UserID, v.ProfileID, snap, now, now)
}

// AddSnapshot is Add for callers that already hold a snapshot, such as an
// import that keeps the source's added_at.
func (s *Titles) AddSnapshot(ctx context.Context, v Viewer, snap Snapshot, addedAt time.Time) (Entry, bool, error) {
	if snap.MediaType != mediaTypeMovie && snap.MediaType != mediaTypeSeries || snap.TMDBID <= 0 {
		return Entry{}, false, fmt.Errorf("watchlist: invalid title %s/%d", snap.MediaType, snap.TMDBID)
	}
	return s.repo.add(ctx, v.UserID, v.ProfileID, snap, addedAt, s.now())
}

// Remove takes the title holding the TMDB ID, current or former, off the
// viewer's watchlist. It returns the title (nil when no title holds the ID)
// and whether an entry was removed.
func (s *Titles) Remove(ctx context.Context, v Viewer, mediaType string, tmdbID int) (*Title, bool, error) {
	return s.repo.removeByTMDB(ctx, v.UserID, v.ProfileID, mediaType, tmdbID, nil)
}

// Observation holds a shared title and the version of the viewer's entry.
// EntryVersion is empty when only other profiles have the title. It is
// valid only for the duration of the current removal request.
type Observation struct {
	Title        Title
	EntryVersion string
	// Library is the viewer's library watchlist entry for the title, or nil.
	Library *userstore.WatchlistEntry
}

// Listed reports whether the title was on the viewer's watchlist in either
// form.
func (o *Observation) Listed() bool {
	return o != nil && (o.EntryVersion != "" || o.Library != nil)
}

// PromotionSource identifies the library entry created from this exact title
// entry, even if a replacement import preserves the same added_at.
func (o *Observation) PromotionSource() string {
	return promotionSource(o.Title.ID, o.EntryVersion)
}

const promotionSourcePrefix = "title:"

func promotionSource(titleID int64, version string) string {
	return fmt.Sprintf(promotionSourcePrefix+"%d:%s", titleID, version)
}

// Observe returns nil when no watchlist tracks this title.
func (s *Titles) Observe(ctx context.Context, v Viewer, mediaType string, tmdbID int) (*Observation, error) {
	return s.repo.observe(ctx, v, mediaType, tmdbID)
}

// RemoveObserved removes only the entry the caller saw before any requests
// were withdrawn. It leaves a subsequent add in place.
func (s *Titles) RemoveObserved(ctx context.Context, v Viewer, observed *Observation) (bool, error) {
	if observed == nil || observed.EntryVersion == "" {
		return false, nil
	}
	_, removed, err := s.repo.removeByTMDB(ctx, v.UserID, v.ProfileID, observed.Title.MediaType, observed.Title.TMDBID, observed)
	return removed, err
}

// Find returns the title holding the TMDB ID, current or former, or nil.
func (s *Titles) Find(ctx context.Context, mediaType string, tmdbID int) (*Title, error) {
	return s.repo.titleByTMDB(ctx, mediaType, tmdbID)
}

// ListPage returns up to limit of the viewer's entries after the cursor,
// newest first, from stored snapshots. It starts background checks for a few
// overdue titles on the page and never waits for them. Call PromoteProfile
// first so titles the library now has leave the list.
func (s *Titles) ListPage(ctx context.Context, v Viewer, after *PageKey, limit int) ([]Entry, error) {
	if limit <= 0 {
		return nil, nil
	}
	entries, err := s.repo.listPage(ctx, v.UserID, v.ProfileID, after, limit)
	if err != nil {
		return nil, err
	}
	titles := make([]Title, len(entries))
	for i, e := range entries {
		titles[i] = e.Title
	}
	s.ScheduleChecks(ctx, titles)
	return entries, nil
}

// OnWatchlist reports which keys the viewer has an entry for, matching any
// TMDB ID the entry's title has held. Discover uses it to mark results.
func (s *Titles) OnWatchlist(ctx context.Context, v Viewer, keys []TitleKey) (map[TitleKey]bool, error) {
	return s.repo.onWatchlist(ctx, v.UserID, v.ProfileID, keys)
}

// PurgeProfile removes a deleted profile's entries and the titles left with
// none. It implements the profile handler's purge hook.
func (s *Titles) PurgeProfile(ctx context.Context, userID int, profileID string) error {
	return s.repo.purgeProfile(ctx, userID, profileID)
}

// LibraryMatches returns every library item (enabled folders, same media
// type) that carries or once carried any of the IDs. The add path uses it to
// send a title the library already has to the library watchlist instead.
// The IDs a stored title holding one of the TMDB IDs has kept count too, so
// add and remove find the item promotion would move the title onto.
func (s *Titles) LibraryMatches(ctx context.Context, mediaType string, tmdbIDs []int, imdbID string, tvdbID int) ([]string, error) {
	ids := make([]string, 0, len(tmdbIDs)+2)
	for _, id := range tmdbIDs {
		ids = append(ids, contentid.ProviderTMDB+":"+strconv.Itoa(id))
	}
	if imdbID != "" {
		ids = append(ids, contentid.ProviderIMDB+":"+imdbID)
	}
	if tvdbID > 0 {
		ids = append(ids, contentid.ProviderTVDB+":"+strconv.Itoa(tvdbID))
	}
	return s.libraryMatchesIDs(ctx, mediaType, ids)
}

// libraryMatchesIDs is LibraryMatches for prefixed provider IDs ("tmdb:550",
// "imdb:tt0137523", "tvdb:121361"), any number of each.
func (s *Titles) libraryMatchesIDs(ctx context.Context, mediaType string, ids []string) ([]string, error) {
	aliases := make([]catalog.ProviderAlias, 0, len(ids))
	for _, id := range ids {
		// ResolveProviderAliases skips empty IDs and other providers.
		provider, providerID, _ := strings.Cut(id, ":")
		aliases = append(aliases, catalog.ProviderAlias{MediaType: mediaType, Provider: provider, ProviderID: providerID})
	}
	matches, err := s.resolveTitleAliases(ctx, aliases)
	return matches[0], err
}

// resolveTitleAliases resolves titles' provider IDs to library items, by alias
// key. The IDs kept by a stored title holding one of a key's TMDB IDs count
// for that key too.
func (s *Titles) resolveTitleAliases(ctx context.Context, aliases []catalog.ProviderAlias) (map[int64][]string, error) {
	keysOf := map[string]map[string][]int64{} // media type, TMDB ID
	for _, a := range aliases {
		if a.Provider != contentid.ProviderTMDB || a.ProviderID == "" {
			continue
		}
		if keysOf[a.MediaType] == nil {
			keysOf[a.MediaType] = map[string][]int64{}
		}
		keysOf[a.MediaType][a.ProviderID] = append(keysOf[a.MediaType][a.ProviderID], a.Key)
	}
	for mediaType, byTMDB := range keysOf {
		stored, err := s.repo.aliasesOfTMDBOwners(ctx, mediaType, slices.Collect(maps.Keys(byTMDB)))
		if err != nil {
			return nil, err
		}
		owners := map[int64][]int64{}
		for _, a := range stored {
			if a.Provider == contentid.ProviderTMDB {
				owners[a.TitleID] = append(owners[a.TitleID], byTMDB[a.ProviderID]...)
			}
		}
		for _, a := range stored {
			for _, key := range owners[a.TitleID] {
				aliases = append(aliases, catalog.ProviderAlias{Key: key, MediaType: a.MediaType, Provider: a.Provider, ProviderID: a.ProviderID})
			}
		}
	}
	if len(aliases) == 0 {
		return nil, nil
	}
	return s.catalog.ResolveProviderAliases(ctx, aliases)
}

// PromoteProfile moves every entry of the viewer whose title the library now
// has onto the library watchlist, keeping its added_at. It returns the
// content IDs this call put on the library watchlist, the ones it ran the
// side effects for. A profile with no entries costs one index
// probe.
func (s *Titles) PromoteProfile(ctx context.Context, v Viewer) ([]string, error) {
	versions, aliases, err := s.repo.profileEntries(ctx, v.UserID, v.ProfileID)
	if err != nil || len(versions) == 0 {
		return nil, err
	}
	return s.promote(ctx, v, versions, aliases, nil)
}

func visibleMatches(ids []string, accessible map[string]bool) []string {
	var visible []string
	for _, id := range ids {
		if accessible[id] {
			visible = append(visible, id)
		}
	}
	return visible
}

// OnLibraryWatchlist reports which titles have a library item on the viewer's
// library watchlist, matched as the add matches one (LibraryMatches). A request
// card for a title held only above the viewer's playback quality limit carries
// no library item, so it learns its membership this way. Only items the viewer
// may open count. It makes at most five reads whatever the number of titles.
func (s *Titles) OnLibraryWatchlist(ctx context.Context, v Viewer, titles []TitleIDs) (map[TitleKey]bool, error) {
	out := map[TitleKey]bool{}
	if s.catalog == nil || s.storeFor == nil || len(titles) == 0 {
		return out, nil
	}
	aliases := make([]catalog.ProviderAlias, 0, len(titles))
	for i, t := range titles {
		add := func(provider, id string) {
			aliases = append(aliases, catalog.ProviderAlias{Key: int64(i), MediaType: t.MediaType, Provider: provider, ProviderID: id})
		}
		add(contentid.ProviderTMDB, strconv.Itoa(t.TMDBID))
		if t.IMDbID != "" {
			add(contentid.ProviderIMDB, t.IMDbID)
		}
		if t.TVDBID > 0 {
			add(contentid.ProviderTVDB, strconv.Itoa(t.TVDBID))
		}
	}
	matches, err := s.resolveTitleAliases(ctx, aliases)
	if err != nil || len(matches) == 0 {
		return out, err
	}
	var itemIDs []string
	for _, ids := range matches {
		itemIDs = append(itemIDs, ids...)
	}
	slices.Sort(itemIDs)
	itemIDs = slices.Compact(itemIDs)
	store, err := s.storeFor(ctx, v.UserID)
	if err != nil {
		return nil, fmt.Errorf("opening user store for watchlist membership: %w", err)
	}
	onItems, err := store.ListWatchlistByMediaItems(ctx, v.ProfileID, itemIDs)
	if err != nil || len(onItems) == 0 {
		return out, err
	}
	// A title delete can remove only a unique visible match. Count all
	// visible copies, including those the viewer has not listed.
	accessible, err := s.catalog.EnsureAccessibleIDs(ctx, itemIDs, v.Access)
	if err != nil {
		return nil, fmt.Errorf("checking access to watchlisted library items: %w", err)
	}
	for i, t := range titles {
		visible := visibleMatches(matches[int64(i)], accessible)
		if len(visible) == 1 && onItems[visible[0]] {
			out[t.TitleKey] = true
		}
	}
	return out, nil
}

// HasItemWithoutTMDBID reports whether any of the library items of the media
// type is known only by its IMDb or TVDB ID.
func (s *Titles) HasItemWithoutTMDBID(ctx context.Context, mediaType string, contentIDs []string) (bool, error) {
	if s.catalog == nil || len(contentIDs) == 0 {
		return false, nil
	}
	return s.catalog.HasItemWithoutTMDBID(ctx, mediaType, contentIDs)
}

// ItemTMDBIDs returns a library movie or series' media type and every TMDB
// ID it carries or once carried; nothing for any other item.
func (s *Titles) ItemTMDBIDs(ctx context.Context, contentID string) (string, []int, error) {
	if s.catalog == nil {
		return "", nil, nil
	}
	aliases, err := s.catalog.ItemProviderAliasesForIDs(ctx, []string{contentID})
	if err != nil || len(aliases) == 0 {
		return "", nil, err
	}
	var ids []int
	for _, a := range aliases {
		if a.Provider != contentid.ProviderTMDB {
			continue
		}
		if id, err := strconv.Atoi(a.ProviderID); err == nil && id > 0 && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	return aliases[0].MediaType, ids, nil
}

// PromoteItem promotes the viewer's entries whose title carries any of the
// catalog item's current or former provider IDs. Item detail calls it before
// reporting in_watchlist.
func (s *Titles) PromoteItem(ctx context.Context, v Viewer, contentID string) ([]string, error) {
	versions, aliases, err := s.matchingEntries(ctx, v, []string{contentID})
	if err != nil || len(versions) == 0 {
		return nil, err
	}
	return s.promote(ctx, v, versions, aliases, nil)
}

func (s *Titles) matchingEntries(ctx context.Context, v Viewer, contentIDs []string) (map[int64]string, []titleAlias, error) {
	items, err := s.catalog.ItemProviderAliasesForIDs(ctx, contentIDs)
	if err != nil || len(items) == 0 {
		return nil, nil, err
	}
	return s.repo.profileEntriesMatching(ctx, v.UserID, v.ProfileID, items)
}

// PromoteWatchlistItems reconciles a batch of visible cards before the
// caller reads membership. Profiles with no pending titles cost one probe.
func (s *Titles) PromoteWatchlistItems(ctx context.Context, access catalog.AccessFilter, contentIDs []string) {
	v, ok := viewerFromAccess(access)
	if s == nil || !ok || len(contentIDs) == 0 {
		return
	}
	if err := s.promoteCards(ctx, v, contentIDs); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "watchlist promotion failed; the read continues without it",
			"component", "watchlist", "user_id", v.UserID, "profile_id", v.ProfileID, "error", err)
	}
}

func (s *Titles) promoteCards(ctx context.Context, v Viewer, contentIDs []string) error {
	var pending bool
	if err := s.repo.pool.QueryRow(ctx, profileHasEntriesSQL, v.UserID, v.ProfileID).Scan(&pending); err != nil || !pending {
		return err
	}
	versions, aliases, err := s.matchingEntries(ctx, v, contentIDs)
	if err != nil || len(versions) == 0 {
		return err
	}
	_, err = s.promote(ctx, v, versions, aliases, contentIDs)
	return err
}

// promote moves each resolved entry onto the library watchlist. Under the
// title lock, and only while the entry still exists, it adds the item to the
// library watchlist and then deletes the entry, so a concurrent remove either
// runs first (and nothing is added) or finds the library entry to remove. Only
// the caller whose delete removed the entry runs the side effects, and only
// when it inserted the library entry or finished a prior attempt for this
// exact source. An independent add can have the same added_at.
func (s *Titles) promote(ctx context.Context, v Viewer, versions map[int64]string, aliases []titleAlias, onlyIDs []string) ([]string, error) {
	if s.catalog == nil || s.storeFor == nil {
		return nil, nil
	}
	requested := make([]catalog.ProviderAlias, len(aliases))
	for i, a := range aliases {
		requested[i] = catalog.ProviderAlias{Key: a.TitleID, MediaType: a.MediaType, Provider: a.Provider, ProviderID: a.ProviderID}
	}
	matches, err := s.catalog.ResolveProviderAliases(ctx, requested)
	if err != nil || len(matches) == 0 {
		return nil, err
	}
	titleIDs := make([]int64, 0, len(matches))
	for id := range matches {
		titleIDs = append(titleIDs, id)
	}
	slices.Sort(titleIDs)

	// One access check for every matched copy, rather than one per copy.
	var candidates []string
	for _, ids := range matches {
		for _, id := range ids {
			if !slices.Contains(candidates, id) {
				candidates = append(candidates, id)
			}
		}
	}
	accessible, err := s.catalog.EnsureAccessibleIDs(ctx, candidates, v.Access)
	if err != nil {
		return nil, fmt.Errorf("checking access to watchlist titles' library items: %w", err)
	}

	store, err := s.storeFor(ctx, v.UserID)
	if err != nil {
		return nil, fmt.Errorf("opening user store for watchlist promotion: %w", err)
	}
	var promoted []string
	var errs []error
	for _, titleID := range titleIDs {
		// Only the copies this viewer may see count: duplicates in libraries
		// the viewer can't open don't make the title ambiguous for them.
		contentIDs := visibleMatches(matches[titleID], accessible)
		if len(contentIDs) == 0 {
			continue
		}
		if len(contentIDs) > 1 {
			slog.WarnContext(ctx, "watchlist title matches several library items; not promoting until they are merged",
				"component", "watchlist", "title_id", titleID, "content_ids", contentIDs)
			continue
		}
		contentID := contentIDs[0]
		// Resolve ambiguity across all visible copies before restricting a
		// batch to its requested cards. A shared alias can resolve elsewhere.
		if onlyIDs != nil && !slices.Contains(onlyIDs, contentID) {
			continue
		}
		moved, newToUser, err := s.promoteOne(ctx, store, v, titleID, contentID, versions[titleID])
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if !moved || !newToUser || slices.Contains(promoted, contentID) {
			continue
		}
		promoted = append(promoted, contentID)
		if s.effects != nil {
			s.effects.WatchlistPromoted(ctx, v.UserID, v.ProfileID, contentID)
		}
	}
	return promoted, errors.Join(errs...)
}

// promoteOne moves one entry under its title lock. moved reports that this
// call deleted the entry; newToUser that the library entry is the promotion's
// own rather than one the profile already had.
func (s *Titles) promoteOne(ctx context.Context, store promotionStore, v Viewer, titleID int64, contentID, version string) (moved, newToUser bool, err error) {
	select {
	case s.promoteSlots <- struct{}{}:
	case <-ctx.Done():
		return false, false, ctx.Err()
	}
	defer func() { <-s.promoteSlots }()
	source := promotionSource(titleID, version)
	addToLibrary := func(conn *pgx.Conn, addedAt time.Time) (bool, error) {
		// Reuse the title transaction for stores on this pool. Acquiring a
		// second connection here would block forever on a pool of one.
		shared := false
		if s.binder != nil {
			if bound, ok := s.binder.BindSession(s.repo.pool, conn, v.UserID); ok {
				store = bound
				shared = true
			}
		}
		if !shared {
			// Different pending titles can resolve to the same item. Order
			// their promotions even if a SQLite removal separates the inserts.
			if _, err := conn.Exec(ctx, `SELECT pg_advisory_xact_lock($1::integer,
				hashtext('watchlist-promotion:' || $2 || ':' || $3))`, v.UserID, v.ProfileID, contentID); err != nil {
				return false, fmt.Errorf("locking watchlist promotion: %w", err)
			}
		}
		inserted, err := store.AddPromotedWatchlistEntry(ctx, v.ProfileID, contentID, addedAt, source)
		if err != nil {
			return false, fmt.Errorf("adding promoted watchlist item: %w", err)
		}
		if !inserted {
			existing, err := store.GetWatchlistEntry(ctx, v.ProfileID, contentID)
			if err != nil {
				return false, fmt.Errorf("reading promoted watchlist item: %w", err)
			}
			if existing == nil || existing.Version != source {
				return false, nil
			}
		}
		if !shared {
			// A SQLite batch may have removed an earlier entry. Replace its
			// date and aliases in this promotion's transaction, also on retry.
			if err := ForgetPromotion(ctx, conn, v.UserID, v.ProfileID, contentID); err != nil {
				return false, err
			}
		}
		return true, nil
	}
	return s.repo.promoteEntry(ctx, v.UserID, v.ProfileID, titleID, contentID, version, addToLibrary)
}

// PromoteWatchlist runs PromoteProfile ahead of a library watchlist read for
// the profile the access filter names. A failure is logged, not returned: the
// read is still right about the entries it has, and the next read retries.
// It implements catalog.WatchlistPromoter.
func (s *Titles) PromoteWatchlist(ctx context.Context, access catalog.AccessFilter) {
	v, ok := viewerFromAccess(access)
	if s == nil || !ok {
		return
	}
	if _, err := s.PromoteProfile(ctx, v); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "watchlist promotion failed; the read continues without it",
			"component", "watchlist", "user_id", v.UserID, "profile_id", v.ProfileID, "error", err)
	}
}

// PromoteWatchlistItem runs PromoteItem ahead of a read that reports whether
// the item is on the profile's watchlist, logging a failure like
// PromoteWatchlist.
func (s *Titles) PromoteWatchlistItem(ctx context.Context, access catalog.AccessFilter, contentID string) {
	v, ok := viewerFromAccess(access)
	if s == nil || !ok || contentID == "" {
		return
	}
	if _, err := s.PromoteItem(ctx, v, contentID); err != nil && ctx.Err() == nil {
		slog.WarnContext(ctx, "watchlist promotion failed; the read continues without it",
			"component", "watchlist", "user_id", v.UserID, "profile_id", v.ProfileID, "content_id", contentID, "error", err)
	}
}

// QueuePromotable queues on b whether the access filter's profile has any
// watchlist title entry. PromoteWatchlistItem can only promote one it has,
// so a caller batching this with its own reads can skip the promotion's
// queries for the many profiles without any. Closing the sent batch's results
// without error sets *promotable.
func (s *Titles) QueuePromotable(b *pgx.Batch, access catalog.AccessFilter, promotable *bool) {
	*promotable = false
	v, ok := viewerFromAccess(access)
	if s == nil || !ok {
		return
	}
	b.Queue(profileHasEntriesSQL, v.UserID, v.ProfileID).QueryRow(func(row pgx.Row) error { return row.Scan(promotable) })
}

func viewerFromAccess(access catalog.AccessFilter) (Viewer, bool) {
	profileID := strings.TrimSpace(access.ProfileID)
	if access.UserID <= 0 || profileID == "" {
		return Viewer{}, false
	}
	return Viewer{UserID: access.UserID, ProfileID: profileID, Access: access}, true
}

// SweepOrphanTitles deletes up to a batch of titles no entry references. User
// deletion removes entries through the users foreign key without the title
// lock; the admin delete paths call this afterwards.
func (s *Titles) SweepOrphanTitles(ctx context.Context) error {
	if s == nil {
		return nil
	}
	return s.repo.sweepOrphans(ctx)
}
