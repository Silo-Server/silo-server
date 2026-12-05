package metadata

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Episode order layouts (series_episode_orders.layout).
const (
	// episodeLayoutSeasons keeps the seasons of the show's order.
	episodeLayoutSeasons = "seasons"
	// episodeLayoutAbsolute numbers every regular episode in one season, in
	// the order's sequence; specials keep season 0.
	episodeLayoutAbsolute = "absolute"
)

// applyAbsoluteLayout renumbers the regular episodes 1…N in one season 1, in
// the order's season and episode sequence. Specials keep their numbers.
// Season 1 keeps the first regular season's artwork and air date under a
// plain "Season 1" title, since its provider title names only part of the run.
func applyAbsoluteLayout(seasons []SeasonResult, episodes []EpisodeResult) ([]SeasonResult, []EpisodeResult) {
	out := make([]EpisodeResult, len(episodes))
	copy(out, episodes)
	regular := make([]int, 0, len(out))
	for i := range out {
		if out[i].SeasonNumber > 0 {
			regular = append(regular, i)
		}
	}
	sort.SliceStable(regular, func(a, b int) bool { return episodeBefore(&out[regular[a]], &out[regular[b]]) })
	for n, i := range regular {
		out[i].SeasonNumber = 1
		out[i].EpisodeNumber = n + 1
	}

	var first *SeasonResult
	keptSeasons := make([]SeasonResult, 0, 2)
	for i := range seasons {
		season := seasons[i]
		if season.SeasonNumber == 0 {
			keptSeasons = append(keptSeasons, season)
			continue
		}
		if first == nil || season.SeasonNumber < first.SeasonNumber {
			first = &seasons[i]
		}
	}
	if len(regular) > 0 {
		one := SeasonResult{SeasonNumber: 1, Title: fallbackSeasonTitle(1)}
		if first != nil {
			one.ContentID = first.ContentID
			one.AirDate = first.AirDate
			one.PosterPath = first.PosterPath
			one.BackdropPath = first.BackdropPath
		}
		keptSeasons = append(keptSeasons, one)
	}
	return keptSeasons, out
}

// episodeFileOrderChosen is the file order of files named in the order the
// series follows (its order_id), before any layout renumbers it. Without an
// order_id it reads as the empty file order.
const episodeFileOrderChosen = "order"

// assignFileNumbers gives each structure episode the numbers its file name
// carries. Files are named in the chosen order itself (episodeFileOrderChosen:
// the episode's own numbers, before the layout) or in one provider's default
// order: fileOrder, or the structure provider's when fileOrder is empty. For
// the structure provider that is the episode's default-order place (its own
// numbers unless it was fetched in another order). For the other provider,
// the episode bridges to that provider's episode (bridgeEpisodes) and takes
// its numbers; an episode with no counterpart there has no file numbers.
//
// It runs before a layout renumbers the episodes, and reports false when the
// file order's provider returned nothing to bridge to: stored file numbers
// then stay as they are.
func assignFileNumbers(episodes []EpisodeResult, structureSlug, fileOrder string, providers []providerStructure) bool {
	if fileOrder == episodeFileOrderChosen {
		for i := range episodes {
			ep := &episodes[i]
			ep.FileSeasonNumber, ep.FileEpisodeNumber, ep.FileNumbered = ep.SeasonNumber, ep.EpisodeNumber, true
		}
		return true
	}
	if fileOrder == "" || fileOrder == structureSlug {
		for i := range episodes {
			ep := &episodes[i]
			ep.FileSeasonNumber, ep.FileEpisodeNumber = defaultPlace(*ep)
			ep.FileNumbered = true
		}
		return true
	}
	for i := range episodes {
		episodes[i].FileSeasonNumber, episodes[i].FileEpisodeNumber, episodes[i].FileNumbered = 0, 0, false
	}
	for _, p := range providers {
		if p.slug != fileOrder || p.local || p.failed || len(p.episodes) == 0 {
			continue
		}
		pointers := make([]*EpisodeResult, len(episodes))
		for i := range episodes {
			pointers[i] = &episodes[i]
		}
		for j, target := range bridgeEpisodes(pointers, p.episodes) {
			target.FileSeasonNumber, target.FileEpisodeNumber, target.FileNumbered =
				p.episodes[j].SeasonNumber, p.episodes[j].EpisodeNumber, true
		}
		return true
	}
	return false
}

// defaultPlace is the episode's place in its provider's default order: the
// default numbers the provider gave when it was fetched in another order,
// else its own numbers.
func defaultPlace(ep EpisodeResult) (int, int) {
	if ep.DefaultSeasonNumber != nil && ep.DefaultEpisodeNumber != nil {
		return *ep.DefaultSeasonNumber, *ep.DefaultEpisodeNumber
	}
	return ep.SeasonNumber, ep.EpisodeNumber
}

// seasonBefore orders season numbers as series pages list them: regular
// seasons in order, then Specials.
func seasonBefore(a, b int) bool {
	if (a == 0) != (b == 0) {
		return b == 0
	}
	return a < b
}

// episodeOrderSettings is how a series' episodes are ordered, resolved for a
// refresh: the series' settings with its library's provider filled in, and
// the arrangement of a custom layout.
type episodeOrderSettings struct {
	EpisodeOrderSettings
	// Custom is the arrangement of a custom layout.
	Custom *customLayout
	// Override is true when an admin chose the series' order.
	Override bool
	// Revision is the order row's revision when it was read; 0 without one.
	Revision int64
	// FollowsLibrary is true when the series has no provider of its own, so
	// Provider is its libraries' setting (empty for chain order).
	FollowsLibrary bool
}

// applyEpisodeOrder numbers the merged structure as the order lays it out:
// provider and file numbers first, from the order's own numbering, then the
// local providers' episodes by those file numbers (mergeLocalEpisodes), then
// the layout. It reports whether the file numbers are known
// (assignFileNumbers). Refresh uses it.
func applyEpisodeOrder(order episodeOrderSettings, seasons []SeasonResult, episodes []EpisodeResult, structureSlug string, providers []providerStructure, language string) ([]SeasonResult, []EpisodeResult, bool) {
	assignProviderNumbers(episodes)
	known := assignFileNumbers(episodes, structureSlug, order.FileOrder, providers)
	relayout := order.Layout == episodeLayoutAbsolute || (order.Layout == episodeLayoutCustom && order.Custom != nil)
	episodes = mergeLocalEpisodes(episodes, providers, structureSlug, language, !relayout && filesReadAsShown(episodes))
	switch {
	case order.Layout == episodeLayoutAbsolute:
		seasons, episodes = applyAbsoluteLayout(seasons, episodes)
	case order.Layout == episodeLayoutCustom && order.Custom != nil:
		seasons, episodes = applyCustomLayout(seasons, episodes, structureSlug, *order.Custom)
	}
	return seasons, episodes, known
}

// orderingFor is the ordering to request from the provider slug.
func (o episodeOrderSettings) orderingFor(slug string) string {
	if o.OrderID != "" && slug == o.Provider {
		return o.OrderID
	}
	return ""
}

// seriesEpisodeOrder resolves the series' episode order: its own override
// when an admin set one, else its library's provider with the default order
// and layout.
func (s *MetadataService) seriesEpisodeOrder(ctx context.Context, contentID string) (episodeOrderSettings, error) {
	settings := episodeOrderSettings{EpisodeOrderSettings: EpisodeOrderSettings{Layout: episodeLayoutSeasons}}
	if s != nil && s.dbPool != nil && contentID != "" {
		var stored EpisodeOrderSettings
		err := s.dbPool.QueryRow(ctx, `
			SELECT provider, order_id, file_order, layout, revision
			FROM series_episode_orders WHERE series_id = $1`, contentID).
			Scan(&stored.Provider, &stored.OrderID, &stored.FileOrder, &stored.Layout, &settings.Revision)
		switch {
		case errors.Is(err, pgx.ErrNoRows):
		case err != nil:
			return settings, fmt.Errorf("loading the series episode order: %w", err)
		default:
			if stored.Layout == "" {
				stored.Layout = episodeLayoutSeasons
			}
			settings.EpisodeOrderSettings, settings.Override = stored, !stored.isDefault()
		}
	}
	// Only a series without its own provider follows its library's.
	if settings.Provider == "" {
		provider, err := s.seriesEpisodeOrderProvider(ctx, contentID)
		if err != nil {
			return settings, err
		}
		settings.Provider, settings.FollowsLibrary = provider, true
	}
	if settings.Layout == episodeLayoutCustom {
		layout, ok, err := loadCustomLayout(ctx, s.dbPool, contentID)
		if err != nil {
			return settings, err
		}
		if ok {
			settings.Custom = &layout
		} else {
			settings.Layout = episodeLayoutSeasons
		}
	}
	return settings, nil
}

// errEpisodeOrderSuperseded stops a renumber whose refresh fetched an episode
// order the series no longer has: a save (or a library change) landed after
// the refresh read it, and the refresh that save queued applies the newer
// order. Applying the older one would move the rows back.
var errEpisodeOrderSuperseded = errors.New("renumber: the episode order changed since this refresh read it")

// rowQuerier is a pool or a transaction.
type rowQuerier interface {
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
}

// errEpisodeOrderProviderUnavailable fails the refresh of a series with its
// own episode order when the provider that numbers it failed: the refresh
// keeps the stored episodes, so it did not apply the order.
var errEpisodeOrderProviderUnavailable = errors.New("metadata: episode order provider unavailable")

// episodeOrderWritesLock names the session advisory lock that orders a
// series' episode order saves against a full refresh's season and episode
// writes. A save takes it in its transaction before the series row lock
// (storeSeriesOrder); a refresh holds it from its revision check until its
// writes are done (lockEpisodeOrderWrites), so a save waits for those writes
// instead of landing between the check and them.
func episodeOrderWritesLock(seriesID string) string {
	return "silo:episode-order-writes:" + seriesID
}

// lockEpisodeOrderWritesTx takes the series' episode order writes lock for
// tx's lifetime. Call it before the series row lock.
func lockEpisodeOrderWritesTx(ctx context.Context, tx pgx.Tx, seriesID string) error {
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`, episodeOrderWritesLock(seriesID)); err != nil {
		return fmt.Errorf("lock the episode order writes of %s: %w", seriesID, err)
	}
	return nil
}

// lockEpisodeOrderWrites holds the series' episode order writes lock on a
// connection of its own until release is called. The writes it guards run on
// other connections and transactions; none of them takes this lock, so they
// cannot wait on it.
func (s *MetadataService) lockEpisodeOrderWrites(ctx context.Context, seriesID string) (release func(), err error) {
	conn, err := s.dbPool.Acquire(ctx)
	if err != nil {
		return nil, fmt.Errorf("lock the episode order writes of %s: %w", seriesID, err)
	}
	key := episodeOrderWritesLock(seriesID)
	if _, err := conn.Exec(ctx, `SELECT pg_advisory_lock(hashtextextended($1, 0))`, key); err != nil {
		conn.Release()
		return nil, fmt.Errorf("lock the episode order writes of %s: %w", seriesID, err)
	}
	return func() {
		unlockCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var unlocked bool
		if err := conn.QueryRow(unlockCtx, `SELECT pg_advisory_unlock(hashtextextended($1, 0))`, key).Scan(&unlocked); err != nil || !unlocked {
			// Closing the session releases the lock.
			_ = conn.Hijack().Close(unlockCtx)
			return
		}
		conn.Release()
	}, nil
}

// checkEpisodeOrderCurrent returns errEpisodeOrderSuperseded when the order
// the refresh in ctx fetched (episodeStructure.order) is no longer the
// series': the order row's revision moved on, or, for a series that follows
// its libraries, their provider changed. The renumber calls it in its
// transaction under the series row lock, which storeSeriesOrder takes too, so
// a save cannot land between the check and the renumber's commit. A library
// change takes no such lock, so its window stays open until the renumber
// commits. Persisting a refresh's seasons and episodes also calls it before
// it writes anything, holding the episode order writes lock until those
// writes are done, so a save cannot land between that check and them either.
func (s *MetadataService) checkEpisodeOrderCurrent(ctx context.Context, db rowQuerier, seriesID string) error {
	order := episodeStructureOf(ctx).order
	var revision int64
	if err := db.QueryRow(ctx, `
		SELECT COALESCE((SELECT revision FROM series_episode_orders WHERE series_id = $1), 0)`, seriesID).
		Scan(&revision); err != nil {
		return fmt.Errorf("renumber: read the episode order of %s: %w", seriesID, err)
	}
	if revision != order.Revision {
		return errEpisodeOrderSuperseded
	}
	if order.FollowsLibrary {
		provider, err := s.seriesEpisodeOrderProvider(ctx, seriesID)
		if err != nil {
			return err
		}
		if provider != order.Provider {
			return errEpisodeOrderSuperseded
		}
	}
	return nil
}

// rowIsStructureEpisode reports whether the stored row at ep's numbers is ep:
// it exists and holds ep's structureKey ID. A pass that does not renumber (a
// localization pass) writes only such rows, since a row the renumber has not
// moved yet still holds another episode of an earlier order. A row without
// the ID is not ep either: writing ep's IDs onto it would take them from the
// row that holds them, and the localization would land on the wrong episode.
func rowIsStructureEpisode(row *models.Episode, ep EpisodeResult, structureKey string) bool {
	if row == nil {
		return false
	}
	var stored string
	switch structureKey {
	case contentid.ProviderTVDB:
		stored = row.TvdbID
	case contentid.ProviderTMDB:
		stored = row.TmdbID
	case contentid.ProviderIMDB:
		stored = row.ImdbID
	}
	return stored != "" && stored == ep.ProviderIDs[structureKey]
}

// noFileNumber is the file number of an episode the file order lacks.
var noFileNumber int32 = -1

// writeEpisodeFileNumbers stores each target's file numbers and provider
// numbers on the row at its numbers inside tx: NULL when they equal the row's
// own numbers, and -1 file numbers when the file order lacks the episode.
// structureSlug names the provider the provider numbers belong to.
func writeEpisodeFileNumbers(ctx context.Context, tx pgx.Tx, seriesID, structureSlug string, targets []EpisodeResult) error {
	n := len(targets)
	seasons, numbers := make([]int32, 0, n), make([]int32, 0, n)
	fileSeasons, fileNumbers := make([]*int32, 0, n), make([]*int32, 0, n)
	providerSeasons, providerNumbers := make([]*int32, 0, n), make([]*int32, 0, n)
	// pair is nil when (s, e) equals the row's own numbers or does not fit.
	pair := func(ok bool, s, e int, own EpisodeResult) (*int32, *int32) {
		if !ok || (s == own.SeasonNumber && e == own.EpisodeNumber) ||
			!catalog.FitsPostgresInteger(s) || !catalog.FitsPostgresInteger(e) {
			return nil, nil
		}
		a, b := int32(s), int32(e) //nolint:gosec // FitsPostgresInteger checked the range
		return &a, &b
	}
	for _, ep := range targets {
		if !catalog.FitsPostgresInteger(ep.SeasonNumber) || !catalog.FitsPostgresInteger(ep.EpisodeNumber) {
			continue
		}
		seasons = append(seasons, int32(ep.SeasonNumber))  //nolint:gosec // FitsPostgresInteger checked the range
		numbers = append(numbers, int32(ep.EpisodeNumber)) //nolint:gosec // FitsPostgresInteger checked the range
		fs, fe := pair(ep.FileNumbered, ep.FileSeasonNumber, ep.FileEpisodeNumber, ep)
		if !ep.FileNumbered {
			// The file order lacks the episode: no file name names it, and
			// -1 matches no parsed number where NULL would mean its own.
			fs, fe = &noFileNumber, &noFileNumber
		}
		fileSeasons, fileNumbers = append(fileSeasons, fs), append(fileNumbers, fe)
		ps, pe := pair(ep.ProviderEpisodeNumber > 0 || ep.ProviderSeasonNumber > 0, ep.ProviderSeasonNumber, ep.ProviderEpisodeNumber, ep)
		providerSeasons, providerNumbers = append(providerSeasons, ps), append(providerNumbers, pe)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE episodes e
		SET file_season_number = v.fs, file_episode_number = v.fe,
		    provider_season_number = v.ps, provider_episode_number = v.pe,
		    provider_numbering = NULLIF($8, '')
		FROM unnest($2::int[], $3::int[], $4::int[], $5::int[], $6::int[], $7::int[]) AS v(s, n, fs, fe, ps, pe)
		WHERE e.series_id = $1 AND e.season_number = v.s AND e.episode_number = v.n
		  AND (e.file_season_number IS DISTINCT FROM v.fs OR e.file_episode_number IS DISTINCT FROM v.fe
		    OR e.provider_season_number IS DISTINCT FROM v.ps OR e.provider_episode_number IS DISTINCT FROM v.pe
		    OR e.provider_numbering IS DISTINCT FROM NULLIF($8, ''))`,
		seriesID, seasons, numbers, fileSeasons, fileNumbers, providerSeasons, providerNumbers, structureSlug); err != nil {
		return fmt.Errorf("writing episode file numbers of %s: %w", seriesID, err)
	}
	return nil
}

// markListedEpisodes records inside tx which rows the series' order lists
// (episodesOfCurrentNumbering). The rows at the targets' numbers are listed.
// In each provider season targets has episodes in, the other rows, which
// the order lacks, are not; a provider season targets has none of keeps its
// marks, since a refresh that could not load a season says nothing about its
// episodes. Seasons are the structure provider's default ones (its provider
// numbers, else the shown ones), since the absolute layout shows every
// season as one; a row another provider numbered goes by its shown season.
// A row in a season the refresh does not show at all (shownSeasons, the
// order's seasons and the targets') is not listed either: the order has no
// such season. It runs before this refresh's provider numbers are written.
// It returns how many rows changed.
func markListedEpisodes(ctx context.Context, tx pgx.Tx, seriesID, structureSlug string, shownSeasons []int32, targets []EpisodeResult) (int64, error) {
	n := len(targets)
	seasons, numbers, providerSeasons := make([]int32, 0, n), make([]int32, 0, n), make([]int32, 0, n)
	for _, target := range targets {
		providerSeason := target.SeasonNumber
		if target.ProviderSeasonNumber > 0 || target.ProviderEpisodeNumber > 0 {
			providerSeason = target.ProviderSeasonNumber
		}
		if catalog.FitsPostgresInteger(target.SeasonNumber) && catalog.FitsPostgresInteger(target.EpisodeNumber) &&
			catalog.FitsPostgresInteger(providerSeason) {
			seasons = append(seasons, int32(target.SeasonNumber))            //nolint:gosec // FitsPostgresInteger checked the range
			numbers = append(numbers, int32(target.EpisodeNumber))           //nolint:gosec // FitsPostgresInteger checked the range
			providerSeasons = append(providerSeasons, int32(providerSeason)) //nolint:gosec // FitsPostgresInteger checked the range
		}
	}
	tag, err := tx.Exec(ctx, `
		WITH listed AS (SELECT s, n, ps FROM unnest($2::int[], $3::int[], $4::int[]) AS v(s, n, ps)),
		marks AS (
			SELECT e.content_id,
			       t.s IS NOT NULL AS at_target,
			       CASE WHEN e.provider_numbering = $5 THEN COALESCE(e.provider_season_number, e.season_number)
			            ELSE e.season_number END IN (SELECT ps FROM listed)
			       OR NOT (e.season_number = ANY($6::int[])) AS loaded
			FROM episodes e
			LEFT JOIN (SELECT DISTINCT s, n FROM listed) t ON t.s = e.season_number AND t.n = e.episode_number
			WHERE e.series_id = $1)
		UPDATE episodes e SET unlisted = NOT m.at_target
		FROM marks m
		WHERE e.content_id = m.content_id AND (m.at_target OR m.loaded) AND e.unlisted = m.at_target`,
		seriesID, seasons, numbers, providerSeasons, structureSlug, shownSeasons)
	if err != nil {
		return 0, fmt.Errorf("marking the listed episodes of %s: %w", seriesID, err)
	}
	return tag.RowsAffected(), nil
}

// defaultOrderListing is what a default-order refresh learned about the
// numbering of the provider that numbers the series: the episodes it lists
// (with the local providers', which are numbered like the files), the seasons
// it returned episodes for, and, when its seasons call answered, every season
// it shows (nil otherwise).
type defaultOrderListing struct {
	listed        []EpisodeResult
	loadedSeasons []int32
	shownSeasons  []int32
}

// defaultOrderListingFor finds the provider that numbers a default-order
// series, as structureProvider would, and returns its listing. Without an
// explicit order every provider's episodes are still stored by number; the
// listing only decides which of them a calendar shows. It reports false when
// nothing can be listed: the search stopped at a provider that failed, no
// remote provider has episodes, or the one found isn't preferred, since a
// library whose chain lacks the series' provider would list another
// numbering than the series' other refreshes do.
func defaultOrderListingFor(structures *providerStructures, preferred string) (defaultOrderListing, bool) {
	structure, failed := searchStructureProvider(structures.list, structures.episodeChain, preferred)
	if failed || structure == nil || (preferred != "" && structure.slug != preferred) {
		return defaultOrderListing{}, false
	}
	listing := defaultOrderListing{loadedSeasons: targetSeasonNumbers(nil, structure.episodes)}
	var seasons []SeasonResult
	for i := range structures.list {
		if p := &structures.list[i]; p.local || p == structure {
			listing.listed = append(listing.listed, p.episodes...)
			seasons = append(seasons, p.seasons...)
		}
	}
	if structure.seasonsAuthoritative {
		listing.shownSeasons = targetSeasonNumbers(seasons, listing.listed)
	}
	return listing, true
}

// firstRemoteEpisodeProvider is the first remote episode provider of chain,
// or empty. Unlike firstEpisodeOrderProvider it counts any provider, a plugin
// included: the merge by number puts the first one's episodes first.
func firstRemoteEpisodeProvider(chain []Provider) string {
	for _, p := range chain {
		if _, local := p.(IdentityHintProvider); local {
			continue
		}
		if _, ok := p.(EpisodeProvider); ok {
			return p.Slug()
		}
	}
	return ""
}

// numbers returns the listed episodes' season and episode numbers and the
// loaded seasons as query arguments.
func (listing defaultOrderListing) numbers() (seasons, numbers, loaded []int32) {
	seasons, numbers = make([]int32, 0, len(listing.listed)), make([]int32, 0, len(listing.listed))
	for _, ep := range listing.listed {
		if catalog.FitsPostgresInteger(ep.SeasonNumber) && catalog.FitsPostgresInteger(ep.EpisodeNumber) {
			seasons = append(seasons, int32(ep.SeasonNumber))  //nolint:gosec // FitsPostgresInteger checked the range
			numbers = append(numbers, int32(ep.EpisodeNumber)) //nolint:gosec // FitsPostgresInteger checked the range
		}
	}
	loaded = listing.loadedSeasons
	if loaded == nil {
		loaded = []int32{}
	}
	return seasons, numbers, loaded
}

// unlistCreatedEpisodes marks the rows a localization pass created unlisted
// unless the series' numbering provider, as that pass read it (listing), lists
// them, by the rule markDefaultListedEpisodes applies; a row with a file stays
// listed. When the pass has no listing (the provider had nothing in that
// language), every row it created came from another provider and starts
// unlisted. Only the canonical pass marks the series' other rows, and it
// lists any of these its numbering provider has.
func (s *MetadataService) unlistCreatedEpisodes(ctx context.Context, seriesID string, created []string, listing *defaultOrderListing) error {
	if s == nil || s.dbPool == nil || len(created) == 0 {
		return nil
	}
	known := listing != nil
	if listing == nil {
		listing = &defaultOrderListing{}
	}
	seasons, numbers, loaded := listing.numbers()
	tx, err := s.dbPool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("default listing: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `
		UPDATE episodes e SET unlisted = true, updated_at = NOW()
		WHERE e.series_id = $1
		  AND e.content_id = ANY($2::text[])
		  AND NOT e.unlisted
		  AND NOT EXISTS (SELECT 1 FROM unnest($3::int[], $4::int[]) AS v(s, n)
		                  WHERE v.s = e.season_number AND v.n = e.episode_number)
		  AND NOT EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = e.content_id)
		  AND (NOT $7::bool
		       OR e.season_number = ANY($5::int[])
		       OR ($6::int[] IS NOT NULL AND NOT (e.season_number = ANY($6::int[]))))`,
		seriesID, created, seasons, numbers, loaded, listing.shownSeasons, known)
	if err != nil {
		return fmt.Errorf("unlisting created episodes of %s: %w", seriesID, err)
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	if err := catalog.RefreshSeriesAirDates(ctx, tx, []string{seriesID}); err != nil {
		return fmt.Errorf("default listing: refresh series air dates: %w", err)
	}
	return tx.Commit(ctx)
}

// seriesDefaultStructureProvider is the provider that numbers a series
// without an explicit order: the first remote episode provider of the
// combined chain of its enabled libraries, in library order (as
// resolveLibrariesChain merges them), so refreshes through each of its
// libraries agree. A series in one library uses chain, that library's.
func (s *MetadataService) seriesDefaultStructureProvider(ctx context.Context, contentID string, chain []Provider) (string, error) {
	if s == nil || s.libraryRepo == nil || contentID == "" {
		return firstRemoteEpisodeProvider(chain), nil
	}
	folderIDs, err := s.libraryRepo.GetFolderIDsForItem(ctx, contentID)
	if err != nil {
		return "", fmt.Errorf("loading libraries for the default structure provider: %w", err)
	}
	folderIDs, err = s.enabledChainScopeFolders(ctx, folderIDs)
	if err != nil {
		return "", err
	}
	if len(folderIDs) <= 1 {
		return firstRemoteEpisodeProvider(chain), nil
	}
	combined, err := s.resolveLibrariesChain(ctx, folderIDs, "episode")
	if err != nil {
		return "", fmt.Errorf("resolving the combined episode chain: %w", err)
	}
	if slug := firstRemoteEpisodeProvider(combined); slug != "" {
		return slug, nil
	}
	return firstRemoteEpisodeProvider(chain), nil
}

// scopedDefaultOrder is what a season or episode refresh needs to mark the
// listing of a series without an explicit order: the series' order (for
// checkEpisodeOrderCurrent) and its numbering provider. ok is false for a
// series with an explicit order.
type scopedDefaultOrder struct {
	order     episodeOrderSettings
	preferred string
	ok        bool
}

func (s *MetadataService) scopedDefaultOrderFor(ctx context.Context, seriesID string, folderID int) (scopedDefaultOrder, error) {
	if s == nil || s.dbPool == nil {
		return scopedDefaultOrder{}, nil
	}
	order, err := s.seriesEpisodeOrder(ctx, seriesID)
	if err != nil {
		return scopedDefaultOrder{}, err
	}
	chain, err := s.resolveChainCached(ctx, folderID, "episode")
	if err != nil {
		return scopedDefaultOrder{}, err
	}
	explicit, err := s.seriesShowsOtherNumberingFor(ctx, seriesID, order, firstEpisodeOrderProvider(chain))
	if err != nil || explicit {
		return scopedDefaultOrder{}, err
	}
	preferred, err := s.seriesDefaultStructureProvider(ctx, seriesID, chain)
	if err != nil {
		return scopedDefaultOrder{}, err
	}
	return scopedDefaultOrder{order: order, preferred: preferred, ok: true}, nil
}

// listScoped marks the episodes of the season a canonical scoped refresh
// wrote by what the series' numbering provider returned for that season
// (structures, from fetchTargetEpisodeResults). A full refresh marks the
// whole series.
func (s *MetadataService) listScoped(ctx context.Context, seriesID string, scoped scopedDefaultOrder, structures *providerStructures) error {
	if !scoped.ok || structures == nil {
		return nil
	}
	listing, ok := defaultOrderListingFor(structures, scoped.preferred)
	if !ok {
		return nil
	}
	return s.reconcileDefaultOrderListing(withEpisodeStructure(ctx, episodeStructure{order: scoped.order}), seriesID, listing, true)
}

// localizationStructure is the episodeStructure a scoped localization write
// persists under, so the rows it creates are marked as a full refresh's
// localization writes mark theirs (unlistCreatedEpisodes).
func (scoped scopedDefaultOrder) localizationStructure(structures *providerStructures) episodeStructure {
	structure := episodeStructure{defaultOrder: true}
	if structures != nil {
		if listing, ok := defaultOrderListingFor(structures, scoped.preferred); ok {
			structure.defaultListing = &listing
		}
	}
	return structure
}

// reconcileDefaultOrderListing marks a default-order series' episodes listed
// or unlisted by listing (markDefaultListedEpisodes) and refreshes the
// series' air dates when a mark changed. Unlisted rows stay stored, so their
// text, IDs and files are kept; the calendar, upcoming lists and air dates
// skip them. Like other episode writers, it updates the episodes before
// RefreshSeriesAirDates locks the series row. It does nothing once an episode
// order saved since the refresh read it (checkEpisodeOrderCurrent) applies: a
// full refresh holds the episode order writes lock across its writes and this
// pass, and lockOrder takes that lock in the pass's own transaction for a
// refresh that doesn't hold it.
func (s *MetadataService) reconcileDefaultOrderListing(ctx context.Context, seriesID string, listing defaultOrderListing, lockOrder bool) error {
	if s == nil || s.dbPool == nil {
		return nil
	}
	tx, err := s.dbPool.BeginTx(ctx, catalog.MetadataCurationTxOptions(ctx))
	if err != nil {
		return fmt.Errorf("default listing: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if lockOrder {
		if err := lockEpisodeOrderWritesTx(ctx, tx, seriesID); err != nil {
			return err
		}
	}
	if err := s.checkEpisodeOrderCurrent(ctx, tx, seriesID); err != nil {
		if errors.Is(err, errEpisodeOrderSuperseded) {
			return nil
		}
		return err
	}
	marked, err := markDefaultListedEpisodes(ctx, tx, seriesID, listing)
	if err != nil || marked == 0 {
		return err
	}
	if err := catalog.RefreshSeriesAirDates(ctx, tx, []string{seriesID}); err != nil {
		return fmt.Errorf("default listing: refresh series air dates: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("default listing: commit: %w", err)
	}
	return nil
}

// markDefaultListedEpisodes updates episodes.unlisted for a default-order
// series inside tx. A row at a listed episode's numbers is listed, and so is
// a row with a file link, which a link that landed after an earlier pass
// read the table relists. Another row is unlisted when the numbering
// provider returned episodes for its season, or listed seasons and not its
// season; a season it says nothing about keeps its marks. It returns how many
// rows changed.
func markDefaultListedEpisodes(ctx context.Context, tx pgx.Tx, seriesID string, listing defaultOrderListing) (int64, error) {
	seasons, numbers, loaded := listing.numbers()
	tag, err := tx.Exec(ctx, `
		WITH listed AS (SELECT DISTINCT s, n FROM unnest($2::int[], $3::int[]) AS v(s, n)),
		marks AS (
			SELECT e.content_id,
			       EXISTS (SELECT 1 FROM listed t WHERE t.s = e.season_number AND t.n = e.episode_number)
			         OR EXISTS (SELECT 1 FROM episode_libraries el WHERE el.episode_id = e.content_id) AS keep,
			       (e.season_number = ANY($4::int[])
			        OR ($5::int[] IS NOT NULL AND NOT (e.season_number = ANY($5::int[])))) AS loaded
			FROM episodes e
			WHERE e.series_id = $1)
		UPDATE episodes e SET unlisted = NOT m.keep, updated_at = NOW()
		FROM marks m
		WHERE e.content_id = m.content_id
		  AND (m.keep OR m.loaded)
		  AND e.unlisted = m.keep`,
		seriesID, seasons, numbers, loaded, listing.shownSeasons)
	if err != nil {
		return 0, fmt.Errorf("marking default-order listed episodes of %s: %w", seriesID, err)
	}
	return tag.RowsAffected(), nil
}

// relistDefaultOrderEpisodeSlot clears unlisted on the row at a file's
// numbers when the series has no explicit order, so the file link pass
// attaches the file to it. A series with an explicit order parks rows its
// order lacks, whatever their numbering columns hold, so they stay parked.
func (s *MetadataService) relistDefaultOrderEpisodeSlot(ctx context.Context, seriesID, contentID string, folderID int) error {
	if s == nil || s.dbPool == nil {
		return nil
	}
	explicit, err := s.seriesShowsOtherNumbering(ctx, seriesID, folderID)
	if err != nil || explicit {
		return err
	}
	tx, err := s.dbPool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("relisting default-order episode %s: %w", contentID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	tag, err := tx.Exec(ctx, `
		UPDATE episodes
		SET unlisted = false, updated_at = NOW()
		WHERE content_id = $1 AND series_id = $2
		  AND unlisted
		  AND file_season_number IS NULL
		  AND provider_numbering IS NULL`, contentID, seriesID)
	if err != nil {
		return fmt.Errorf("relisting default-order episode %s: %w", contentID, err)
	}
	if tag.RowsAffected() == 0 {
		return nil
	}
	if err := catalog.RefreshSeriesAirDates(ctx, tx, []string{seriesID}); err != nil {
		return fmt.Errorf("relisting default-order episode %s: %w", contentID, err)
	}
	return tx.Commit(ctx)
}

// episodesOfCurrentNumbering drops the episodes the series' order does not
// list (episodes.unlisted, markListedEpisodes), which would otherwise shift
// every later bare episode number.
func (s *MetadataService) episodesOfCurrentNumbering(ctx context.Context, seriesID string, episodes []*models.Episode) ([]*models.Episode, error) {
	rows, err := s.dbPool.Query(ctx, `SELECT content_id FROM episodes WHERE series_id = $1 AND unlisted`, seriesID)
	if err != nil {
		return nil, fmt.Errorf("loading the unlisted episodes of %s: %w", seriesID, err)
	}
	unlisted, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("loading the unlisted episodes of %s: %w", seriesID, err)
	}
	if len(unlisted) == 0 {
		return episodes, nil
	}
	skip := make(map[string]bool, len(unlisted))
	for _, id := range unlisted {
		skip[id] = true
	}
	kept := make([]*models.Episode, 0, len(episodes))
	for _, episode := range episodes {
		if episode != nil && !skip[episode.ContentID] {
			kept = append(kept, episode)
		}
	}
	return kept, nil
}

// storeEpisodeFileNumbers is writeEpisodeFileNumbers in a transaction of its
// own. With relink (the refresh created episode rows after the renumber
// relinked the series' files), it then relinks them again under the series
// lock the renumber takes: a file whose episode is one of the new rows stayed
// where it was, since that relink found no row at its numbers.
func (s *MetadataService) storeEpisodeFileNumbers(ctx context.Context, seriesID string, targets []EpisodeResult, relink bool) error {
	if s.dbPool == nil {
		return nil
	}
	return pgx.BeginTxFunc(ctx, s.dbPool, catalog.MetadataCurationTxOptions(ctx), func(tx pgx.Tx) error {
		if relink {
			if _, err := tx.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, seriesID); err != nil {
				return fmt.Errorf("lock series %s: %w", seriesID, err)
			}
		}
		if err := writeEpisodeFileNumbers(ctx, tx, seriesID, episodeStructureOf(ctx).provider, targets); err != nil {
			return err
		}
		if !relink {
			return nil
		}
		_, _, err := s.relinkSeriesFiles(ctx, tx, seriesID)
		return err
	})
}

// episodeLayoutCustom places episodes in admin-arranged seasons
// (series_custom_seasons, series_custom_episode_slots).
const episodeLayoutCustom = "custom"

// customSeason is one admin-arranged season. Empty Title and Overview take
// the provider season with the same number's.
type customSeason struct {
	Number   int
	Title    string
	Overview string
	Poster   CustomSeasonPoster
}

// CustomSeasonPoster is a poster an admin uploaded for an arranged season:
// the artwork storage path, its upload:// source and thumbhash.
type CustomSeasonPoster struct {
	Path, Source, Thumbhash string
}

// customLayout is a series' arranged seasons and where each episode sits,
// keyed by "<provider>:<provider episode id>" of the structure provider.
type customLayout struct {
	Seasons []customSeason
	Slots   map[string]episodeSlot
}

// customEpisodeKey identifies an episode across refreshes: its structure
// provider's episode ID.
func customEpisodeKey(ep EpisodeResult, structureSlug string) string {
	if id := ep.ProviderIDs[structureSlug]; id != "" {
		return structureSlug + ":" + id
	}
	return ""
}

// applyCustomLayout numbers the episodes as the layout places them. An
// episode the layout does not place (new since it was saved) goes after the
// last episode of the last custom season, or of Specials for a special, in
// the order's sequence. Each custom season takes the admin's title and
// overview, else those of the order's season with the same number, and that
// season's artwork and air date.
func applyCustomLayout(seasons []SeasonResult, episodes []EpisodeResult, structureSlug string, layout customLayout) ([]SeasonResult, []EpisodeResult) {
	// An arrangement of another provider's episodes (the series fell back
	// to the other provider) places none of these; the order's own seasons
	// stand rather than every episode piling into the last season.
	placesAny := false
	for _, ep := range episodes {
		if _, ok := layout.Slots[customEpisodeKey(ep, structureSlug)]; ok {
			placesAny = true
			break
		}
	}
	if !placesAny {
		return seasons, episodes
	}
	out := make([]EpisodeResult, len(episodes))
	copy(out, episodes)
	lastSeason := 1
	for _, season := range layout.Seasons {
		lastSeason = max(lastSeason, season.Number)
	}
	next := map[int]int{}
	for _, slot := range layout.Slots {
		next[slot.season] = max(next[slot.season], slot.episode)
	}
	order := make([]int, len(out))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool {
		x, y := out[order[a]], out[order[b]]
		if x.SeasonNumber != y.SeasonNumber {
			return seasonBefore(x.SeasonNumber, y.SeasonNumber)
		}
		return x.EpisodeNumber < y.EpisodeNumber
	})
	for _, i := range order {
		ep := &out[i]
		if slot, ok := layout.Slots[customEpisodeKey(*ep, structureSlug)]; ok {
			ep.SeasonNumber, ep.EpisodeNumber = slot.season, slot.episode
			continue
		}
		season := lastSeason
		if ep.SeasonNumber == 0 {
			season = 0
		}
		next[season]++
		ep.SeasonNumber, ep.EpisodeNumber = season, next[season]
	}

	provider := make(map[int]SeasonResult, len(seasons))
	for _, season := range seasons {
		provider[season.SeasonNumber] = season
	}
	arranged := make([]SeasonResult, 0, len(layout.Seasons)+1)
	if specials, ok := provider[0]; ok {
		arranged = append(arranged, specials)
	}
	numbers := map[int]customSeason{}
	for _, season := range layout.Seasons {
		numbers[season.Number] = season
	}
	if len(numbers) == 0 {
		numbers[1] = customSeason{Number: 1}
	}
	for _, custom := range numbers {
		season := provider[custom.Number]
		season.SeasonNumber = custom.Number
		if custom.Title != "" {
			season.Title = custom.Title
		}
		if strings.TrimSpace(season.Title) == "" {
			season.Title = fallbackSeasonTitle(custom.Number)
		}
		if custom.Overview != "" {
			season.Overview = custom.Overview
		}
		if custom.Poster.Path != "" {
			poster := custom.Poster
			season.customPoster = &poster
		}
		arranged = append(arranged, season)
	}
	sort.Slice(arranged, func(i, j int) bool { return arranged[i].SeasonNumber < arranged[j].SeasonNumber })
	return arranged, out
}

// assignProviderNumbers records each structure episode's place in its
// provider's default order: the default numbers the provider gave when it was
// fetched in another order, else its own numbers. It runs before a layout
// renumbers the episodes.
func assignProviderNumbers(episodes []EpisodeResult) {
	for i := range episodes {
		episodes[i].ProviderSeasonNumber, episodes[i].ProviderEpisodeNumber = defaultPlace(episodes[i])
	}
}

// seriesShowsOtherNumbering reports whether the series' shown numbers may
// differ from those its episode providers number it by in their default
// order (seriesShowsOtherNumberingFor), resolving its order and the episode
// chain of folderID.
func (s *MetadataService) seriesShowsOtherNumbering(ctx context.Context, seriesID string, folderID int) (bool, error) {
	order, err := s.seriesEpisodeOrder(ctx, seriesID)
	if err != nil {
		return false, err
	}
	if order.Override {
		return true, nil
	}
	chain, err := s.resolveChainCached(ctx, folderID, "episode")
	if err != nil {
		return false, err
	}
	return s.seriesShowsOtherNumberingFor(ctx, seriesID, order, firstEpisodeOrderProvider(chain))
}

// seriesShowsOtherNumberingFor reports whether the series has an explicit
// episode order: an admin chose its order, its library follows a provider
// other than chainFirst (the first remote provider of its episode chain), or
// its listed episodes still record numbers an earlier order gave them (file or
// provider numbers, or another provider's numbering). Only such a series is
// numbered by one structure provider and renumbered; any other merges its
// providers by number. A series returned to the default order stays explicit
// for the one refresh that clears those numbers.
func (s *MetadataService) seriesShowsOtherNumberingFor(ctx context.Context, seriesID string, order episodeOrderSettings, chainFirst string) (bool, error) {
	if order.Override || (order.Provider != "" && chainFirst != "" && order.Provider != chainFirst) {
		return true, nil
	}
	if s == nil || s.dbPool == nil {
		return false, nil
	}
	var renumbered bool
	if err := s.dbPool.QueryRow(ctx, `
		SELECT EXISTS (SELECT 1 FROM episodes WHERE series_id = $1 AND NOT unlisted
		  AND (provider_season_number IS NOT NULL OR file_season_number IS NOT NULL
		    OR ($2 <> '' AND provider_numbering IS NOT NULL AND provider_numbering <> $2)))`, seriesID, chainFirst).
		Scan(&renumbered); err != nil {
		return false, fmt.Errorf("checking the series' episode numbering: %w", err)
	}
	return renumbered, nil
}

// mergeSeriesByNumber merges every provider's seasons and episodes by number,
// in chain order: the merge of a series without an explicit order, whose
// providers all number it in their default order.
func mergeSeriesByNumber(structures *providerStructures, language string) ([]SeasonResult, []EpisodeResult) {
	seasonResults := make(map[int]*SeasonResult)
	for _, p := range structures.list {
		accumulateSeasonResults(seasonResults, p.seasons, language)
	}
	episodeResults := make(map[episodeResultKey]*EpisodeResult)
	for _, slug := range structures.episodeChain {
		if i, ok := structures.index[slug]; ok {
			accumulateEpisodeResults(episodeResults, structures.list[i].episodes, language)
		}
	}
	return flattenSeasonResults(seasonResults), flattenEpisodeResults(episodeResults)
}
