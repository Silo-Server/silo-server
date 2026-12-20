package metadata

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// Without an explicit order, every provider's episodes are stored by number
// (mergeSeriesByNumber), so a series two providers number differently holds
// both numberings. This file marks the rows the series' numbering provider
// doesn't list as unlisted, which the calendar, upcoming lists and series air
// dates skip; see docs/architecture/episode-ordering.md.

// defaultOrderListing is what a default-order refresh learned about the
// numbering of the provider that numbers the series: the episodes it lists
// (with the local providers', which are numbered like the files), the seasons
// it returned episodes for, and, when its seasons call answered, every season
// it shows (nil otherwise).
type defaultOrderListing struct {
	fallbackChain  []capabilityKey
	pluginVersions map[int]string
	listed         []EpisodeResult
	loadedSeasons  []int32
	shownSeasons   []int32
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

// DefaultEpisodeProvider uses only the rows captured with the catalog order.
// Do not use the refresh cache or skip a provider on a resolution failure.
func (s *MetadataService) DefaultEpisodeProvider(rows []catalog.EpisodeProvider) (string, error) {
	if len(s.staticProviders) != 0 {
		return firstRemoteEpisodeProvider(s.staticProviders), nil
	}
	for _, row := range orderedEpisodeProviders(rows) {
		if !row.Builtin {
			return row.Slug, nil
		}
		provider, ok := builtinProvider(row.Slug)
		if !ok {
			return "", fmt.Errorf("unknown built-in episode provider %q", row.Slug)
		}
		if slug := firstRemoteEpisodeProvider([]Provider{provider}); slug != "" {
			return slug, nil
		}
	}
	return "", nil
}

func orderedEpisodeProviders(rows []catalog.EpisodeProvider) []catalog.EpisodeProvider {
	rows = slices.DeleteFunc(rows, func(row catalog.EpisodeProvider) bool {
		return row.Fallback && !providerEligibleForFallback(row.Metadata, "episode")
	})
	for i, row := range rows {
		if row.Fallback {
			rows[i].Priority = extractDefaultPriority(row.Metadata, "episode")
		}
	}
	// Local tier first, then library ID order. A fallback priority of zero
	// ranks last. Equal priorities keep installation and capability order.
	slices.SortStableFunc(rows, func(a, b catalog.EpisodeProvider) int {
		if a.Builtin != b.Builtin {
			if a.Builtin {
				return -1
			}
			return 1
		}
		if a.Folder != b.Folder {
			return cmp.Compare(a.Folder, b.Folder)
		}
		if a.Fallback && (a.Priority == 0) != (b.Priority == 0) {
			if a.Priority == 0 {
				return 1
			}
			return -1
		}
		return cmp.Compare(a.Priority, b.Priority)
	})
	return rows
}

// Builtins supply local data. Only plugins compete to number the series.
func episodePluginKeys(chain []Provider) []capabilityKey {
	var keys []capabilityKey
	for _, p := range chain {
		if plugin, ok := p.(*PluginProvider); ok {
			keys = append(keys, chainProviderKey(plugin))
		}
	}
	return keys
}

// An upgrade can replace a provider without changing its installation ID.
// Capture versions before the season calls, including episode-only plugins.
func readPluginVersions(ctx context.Context, db rowQuerier) (map[int]string, error) {
	var versions map[int]string
	err := db.QueryRow(ctx, `SELECT jsonb_object_agg(id, version) FROM plugin_installations WHERE kind = 'plugin'`).Scan(&versions)
	return versions, err
}

// Check after marking so we lock episodes before their parent. The parent
// lock fences new memberships through the FK. Existing links, folder chains
// and plugin toggles stay stable through commit, including disabled plugins.
func fallbackChainCurrent(ctx context.Context, tx pgx.Tx, seriesID string, listing defaultOrderListing) (bool, error) {
	if _, err := tx.Exec(ctx, "SELECT content_id FROM media_items WHERE content_id = $1 FOR UPDATE", seriesID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		SELECT f.id FROM media_folders f
		JOIN media_item_libraries mil ON mil.media_folder_id = f.id
		WHERE mil.content_id = $1 ORDER BY f.id FOR SHARE OF f, mil`, seriesID); err != nil {
		return false, err
	}
	if _, err := tx.Exec(ctx, `
		SELECT pi.id FROM plugin_installations pi
		WHERE pi.id IN (
			SELECT plugin_installation_id FROM plugin_capabilities WHERE capability_type = 'metadata_provider.v1'
			UNION ALL
			SELECT c.plugin_installation_id FROM library_provider_chains c
			JOIN media_item_libraries mil ON mil.media_folder_id = c.media_folder_id
			WHERE mil.content_id = $1 AND c.content_level IN ('', 'episode')
		) ORDER BY pi.id FOR SHARE`, seriesID); err != nil {
		return false, err
	}
	versions, err := readPluginVersions(ctx, tx)
	if err != nil {
		return false, err
	}
	for _, key := range listing.fallbackChain {
		if version, ok := versions[key.installationID]; !ok || version != listing.pluginVersions[key.installationID] {
			return false, nil
		}
	}
	rows, err := catalog.ReadEpisodeProviders(ctx, tx, seriesID)
	if err != nil {
		return false, err
	}
	var current []capabilityKey
	for _, row := range orderedEpisodeProviders(rows) {
		if row.Builtin {
			continue
		}
		key := capabilityKey{installationID: row.Installation, capabilityID: row.Slug}
		if !slices.Contains(current, key) {
			current = append(current, key)
		}
	}
	return slices.Equal(current, listing.fallbackChain), nil
}

// A plugin can implement both RPCs just to supply artwork. Skip it only
// when a full refresh got no seasons or episodes from it. A scoped refresh
// cannot tell whether it numbers other seasons. TVDB and TMDB can be empty
// in one language even when they number the series in another.
func (full *providerStructures) emptyPlugin(slug string) bool {
	if isEpisodeOrderProvider(slug) || !numberingProviderAnswered(full, slug) {
		return false
	}
	i, ok := full.index[slug]
	if !ok {
		return false
	}
	p := &full.list[i]
	return p.seasonsAuthoritative && len(p.seasons) == 0 && len(p.episodes) == 0 &&
		full.episodeSeasonCount > 0 && p.episodeResponses == full.episodeSeasonCount
}

func remoteEpisodeProvider(p Provider) bool {
	_, local := p.(IdentityHintProvider)
	_, episodes := p.(EpisodeProvider)
	return !local && episodes
}

func firstRemoteEpisodeProvider(chain []Provider) string {
	for _, p := range chain {
		if remoteEpisodeProvider(p) {
			return p.Slug()
		}
	}
	return ""
}

// Results are merged by slug. If different installations share a slug,
// their answers cannot establish that a provider was empty or that the
// fallback listing came from the installation selected across libraries.
func (full *providerStructures) fallbackProvider(chain, seasons, episodes []Provider) string {
	for _, p := range chain {
		if !remoteEpisodeProvider(p) {
			continue
		}
		key := chainProviderKey(p)
		conflicts := func(other Provider) bool {
			return other.Slug() == p.Slug() && chainProviderKey(other) != key
		}
		if slices.ContainsFunc(chain, conflicts) || slices.ContainsFunc(seasons, conflicts) || slices.ContainsFunc(episodes, conflicts) {
			return ""
		}
		if !full.emptyPlugin(p.Slug()) {
			return p.Slug()
		}
	}
	return ""
}

// defaultOrderMarking decides what a full refresh of a series without an
// explicit order marks, from what its numbering provider (preferred)
// answered. Episodes are fetched for the seasons the Seasons chain and the
// files name, so only when the provider's own seasons call answered are its
// seasons known; otherwise its other seasons may never have been fetched, and
// hiding another numbering's rows could hide those episodes entirely. Then:
//
//   - seasons known and episodes listed: the full listing;
//   - episodes listed, seasons unknown: the rows at its numbers are listed
//     and nothing is unlisted;
//   - no series ID, or seasons known but no episodes in this language:
//     a localization pass unlists the rows it created (unlistCreatedEpisodes);
//   - neither, or the provider wasn't asked for episodes or a call of it
//     failed: nothing is marked (marks is false), since then its silence
//     says nothing about the episodes it would have listed.
func defaultOrderMarking(structures *providerStructures, preferred string) (marks bool, listing *defaultOrderListing) {
	if !numberingProviderAnswered(structures, preferred) {
		return false, nil
	}
	// An unqueried plugin cannot authorize a fallback. A translation
	// must still hide new rows supplied only by lower-priority providers.
	if i, ok := structures.index[preferred]; ok && structures.list[i].missingSeriesID {
		return true, nil
	}
	seasonsKnown := false
	for i := range structures.list {
		if p := &structures.list[i]; !p.local && p.slug == preferred && p.seasonsAuthoritative {
			seasonsKnown = true
		}
	}
	found, ok := defaultOrderListingFor(structures, preferred)
	switch {
	case ok && !seasonsKnown:
		found.loadedSeasons, found.shownSeasons = nil, nil
		return true, &found
	case ok:
		return true, &found
	default:
		return seasonsKnown, nil
	}
}

// numberingProviderAnswered reports whether the refresh asked the series'
// numbering provider for episodes (it is in the Episodes chain) and none of
// its calls failed. Only then does an empty answer mean it has no episodes.
func numberingProviderAnswered(structures *providerStructures, preferred string) bool {
	if preferred == "" || !slices.Contains(structures.episodeChain, preferred) {
		return false
	}
	for i := range structures.list {
		if p := &structures.list[i]; !p.local && p.slug == preferred && p.failed {
			return false
		}
	}
	return true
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
	// A localization pass doesn't hold the episode order writes lock, so
	// this takes it and leaves the rows alone once an order was saved
	// since the pass read it.
	if err := lockEpisodeOrderWritesTx(ctx, tx, seriesID); err != nil {
		return err
	}
	if current, err := episodeOrderRevision(ctx, tx, seriesID); err != nil || current != episodeStructureOf(ctx).order.Revision {
		return err
	}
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

// Select providers in the same library order even when only one of the
// series' libraries requested the refresh.
func (s *MetadataService) seriesDefaultStructureChain(ctx context.Context, contentID string, chain []Provider) ([]Provider, error) {
	if s == nil || s.libraryRepo == nil || contentID == "" {
		return chain, nil
	}
	folderIDs, err := s.libraryRepo.GetFolderIDsForItem(ctx, contentID)
	if err != nil {
		return nil, fmt.Errorf("loading libraries for the default structure provider: %w", err)
	}
	folderIDs, err = s.enabledChainScopeFolders(ctx, folderIDs)
	if err != nil {
		return nil, err
	}
	if len(folderIDs) <= 1 {
		return chain, nil
	}
	combined, err := s.resolveLibrariesChain(ctx, folderIDs, "episode")
	if err != nil {
		return nil, fmt.Errorf("resolving the combined episode chain: %w", err)
	}
	if firstRemoteEpisodeProvider(combined) != "" {
		return combined, nil
	}
	return chain, nil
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
	chain, err = s.seriesDefaultStructureChain(ctx, seriesID, chain)
	if err != nil {
		return scopedDefaultOrder{}, err
	}
	preferred := firstRemoteEpisodeProvider(chain)
	// Without the provider in the Seasons chain, a full refresh may never
	// have fetched its other seasons, so hiding another numbering's rows
	// could hide episodes it has under seasons not stored.
	seasonChain, err := s.resolveChainCached(ctx, folderID, "season")
	if err != nil {
		return scopedDefaultOrder{}, err
	}
	if !slices.ContainsFunc(seasonChain, func(p Provider) bool { return p != nil && p.Slug() == preferred }) {
		return scopedDefaultOrder{}, nil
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
	if structures == nil || !numberingProviderAnswered(structures, scoped.preferred) {
		return episodeStructure{}
	}
	structure := episodeStructure{defaultOrder: true, order: scoped.order}
	if listing, ok := defaultOrderListingFor(structures, scoped.preferred); ok {
		structure.defaultListing = &listing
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
	if len(listing.fallbackChain) != 0 {
		current, err := fallbackChainCurrent(ctx, tx, seriesID, listing)
		if err != nil {
			return fmt.Errorf("checking fallback episode providers: %w", err)
		}
		if !current {
			return nil
		}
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
// The check runs before the transaction, so it never waits for a second
// pool connection while holding one. Under the episode order writes lock the
// transaction then confirms the order's revision is the one checked, so an
// order saved in between leaves the row parked. No caller holds that lock: a
// full refresh releases it before its link pass runs.
func (s *MetadataService) relistDefaultOrderEpisodeSlot(ctx context.Context, seriesID, contentID string, folderID int) error {
	if s == nil || s.dbPool == nil {
		return nil
	}
	order, err := s.seriesEpisodeOrder(ctx, seriesID)
	if err != nil {
		return err
	}
	chain, err := s.resolveChainCached(ctx, folderID, "episode")
	if err != nil {
		return err
	}
	explicit, err := s.seriesShowsOtherNumberingFor(ctx, seriesID, order, firstEpisodeOrderProvider(chain))
	if err != nil || explicit {
		return err
	}
	tx, err := s.dbPool.Begin(ctx)
	if err != nil {
		return fmt.Errorf("relisting default-order episode %s: %w", contentID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := lockEpisodeOrderWritesTx(ctx, tx, seriesID); err != nil {
		return err
	}
	if revision, err := episodeOrderRevision(ctx, tx, seriesID); err != nil || revision != order.Revision {
		return err
	}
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

// episodeOrderRevision reads the series' episode order revision inside tx,
// 0 when it has no order row.
func episodeOrderRevision(ctx context.Context, tx pgx.Tx, seriesID string) (int64, error) {
	var revision int64
	if err := tx.QueryRow(ctx, `
		SELECT COALESCE((SELECT revision FROM series_episode_orders WHERE series_id = $1), 0)`, seriesID).
		Scan(&revision); err != nil {
		return 0, fmt.Errorf("reading the episode order of %s: %w", seriesID, err)
	}
	return revision, nil
}
