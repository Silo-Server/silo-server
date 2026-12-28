package metadata

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"slices"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/catalog/reattribute"
	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/naming"
	"github.com/Silo-Server/silo-server/internal/notifications"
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
// it shows (nil otherwise). provider is that provider's slug and own the
// episodes it lists itself: a local provider answers at the numbers a file is
// linked at now, so its answer can't tell that a file is on the wrong episode.
type defaultOrderListing struct {
	provider      string
	listed        []EpisodeResult
	own           []EpisodeResult
	loadedSeasons []int32
	shownSeasons  []int32
}

// defaultOrderListingFor finds the provider that numbers a default-order
// series, as structureProvider would, and returns its listing. Without an
// explicit order every provider's episodes are still stored by number; the
// listing only decides which of them a calendar shows. It reports false when
// nothing can be listed: the search stopped at a provider that failed, no
// remote provider has episodes, the one found isn't preferred, since a
// library whose chain lacks the series' provider would list another
// numbering than the series' other refreshes do, or it only has artwork.
func defaultOrderListingFor(structures *providerStructures, preferred string) (defaultOrderListing, bool) {
	structure, failed := searchStructureProvider(structures.list, structures.episodeChain, preferred)
	if failed || structure == nil || (preferred != "" && structure.slug != preferred) || structure.artworkOnly() {
		return defaultOrderListing{}, false
	}
	listing := defaultOrderListing{provider: structure.slug, own: structure.episodes, loadedSeasons: targetSeasonNumbers(nil, structure.episodes)}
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

// Keep the remote chain through the numbering installation. A save can
// change its priority or replace it without changing the series order.
func episodeDateChain(chain []Provider, slug string) []capabilityKey {
	var keys []capabilityKey
	for _, p := range chain {
		key := chainProviderKey(p)
		if key.installationID == 0 {
			continue
		}
		keys = append(keys, key)
		if p.Slug() == slug {
			return keys
		}
	}
	return nil
}

func (s episodeStructure) dateChainCurrent() func([]catalog.EpisodeProvider) bool {
	if len(s.dateChain) == 0 {
		return nil
	}
	return func(rows []catalog.EpisodeProvider) bool {
		// Like resolveLibrariesChain, keep each installation's first position.
		var keys []capabilityKey
		for _, row := range orderedEpisodeProviders(rows) {
			key := capabilityKey{row.Installation, row.Slug}
			if row.Builtin || slices.Contains(keys, key) {
				continue
			}
			keys = append(keys, key)
			if len(keys) == len(s.dateChain) {
				return slices.Equal(keys, s.dateChain)
			}
		}
		return false
	}
}

// artworkOnly reports whether p's seasons and episodes, if any, are only
// numbers to hang posters and stills on. An artwork plugin (AURA) returns the
// ones it has images for, which says nothing about the ones the series has.
func (p *providerStructure) artworkOnly() bool {
	return !slices.ContainsFunc(p.seasons, func(s SeasonResult) bool {
		return (s.PosterPath == "" && s.BackdropPath == "") ||
			s.ContentID != "" || s.Title != "" || s.Overview != "" || s.AirDate != ""
	}) && !slices.ContainsFunc(p.episodes, func(e EpisodeResult) bool {
		return e.StillPath == "" || e.ContentID != "" || len(e.ProviderIDs) != 0 || e.Title != "" ||
			e.Overview != "" || e.AirDate != "" || e.Runtime != 0 || e.Ratings != (Ratings{})
	})
}

// A plugin can implement both RPCs just to supply artwork. Skip it only
// when a full refresh got nothing but artwork from it. A scoped refresh
// cannot tell whether it numbers other seasons. TVDB and TMDB can be empty
// in one language even when they number the series in another.
func (full *providerStructures) artworkPlugin(slug string) bool {
	if isEpisodeOrderProvider(slug) || !numberingProviderAnswered(full, slug) {
		return false
	}
	i, ok := full.index[slug]
	if !ok {
		return false
	}
	p := &full.list[i]
	return p.seasonsAuthoritative && p.artworkOnly() &&
		full.episodeSeasonCount > 0 && p.episodeResponses == full.episodeSeasonCount
}

func remoteEpisodeProvider(p Provider) bool {
	_, local := p.(IdentityHintProvider)
	_, episodes := p.(EpisodeProvider)
	return !local && episodes
}

// firstRemoteEpisodeProvider is the first remote episode provider of chain,
// or empty. Unlike firstEpisodeOrderProvider it counts any provider, a plugin
// included: the merge by number puts the first one's episodes first.
func firstRemoteEpisodeProvider(chain []Provider) string {
	for _, p := range chain {
		if remoteEpisodeProvider(p) {
			return p.Slug()
		}
	}
	return ""
}

// Results are merged by slug. If different installations share a slug,
// their answers cannot establish that a provider only had artwork or that the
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
		if !full.artworkPlugin(p.Slug()) {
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
	// A localization pass doesn't hold the episode order writes lock, so
	// this takes it and leaves the rows alone once an order was saved
	// since the pass read it.
	tx, err := s.beginEpisodeOrderWrites(ctx, seriesID)
	if err != nil {
		return fmt.Errorf("default listing: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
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
// checkEpisodeOrderCurrent) and its numbering provider. ok is false when the
// refresh can't mark the listing. preferred is empty for a series with an
// explicit order.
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
		return scopedDefaultOrder{preferred: preferred}, nil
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
	var tx pgx.Tx
	var err error
	if lockOrder {
		tx, err = s.beginEpisodeOrderWrites(ctx, seriesID)
	} else {
		tx, err = s.dbPool.BeginTx(ctx, episodeOrderTxOptions)
	}
	if err != nil {
		return fmt.Errorf("default listing: begin: %w", err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if err := s.checkEpisodeOrderCurrent(ctx, tx, seriesID); err != nil {
		if errors.Is(err, errEpisodeOrderSuperseded) {
			return nil
		}
		return err
	}
	marked, err := markDefaultListedEpisodes(ctx, tx, seriesID, listing)
	if err != nil {
		return err
	}
	moved := 0
	// Only a full refresh knows the provider's seasons. Without them another
	// episode of the same day can't be ruled out.
	if listing.shownSeasons != nil {
		// In a savepoint, so a move that fails doesn't undo the marks.
		if err := pgx.BeginFunc(ctx, tx, func(tx pgx.Tx) error {
			var err error
			moved, err = s.moveFilesOffDisabledProviders(ctx, tx, seriesID, listing.own)
			return err
		}); err != nil {
			moved = 0
			slog.WarnContext(ctx, "metadata: moving by-date files off a switched-off provider's episodes failed", "component", "metadata",
				"series_id", seriesID, "error", err)
		}
	}
	if marked == 0 && moved == 0 {
		return nil
	}
	if err := catalog.RefreshSeriesAirDates(ctx, tx, []string{seriesID}); err != nil {
		return fmt.Errorf("default listing: refresh series air dates: %w", err)
	}
	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("default listing: commit: %w", err)
	}
	if moved > 0 {
		s.enqueueOwnedEpisodeStills(ctx, seriesID)
		slog.InfoContext(ctx, "metadata: moved by-date files off a switched-off provider's episodes", "component", "metadata",
			"series_id", seriesID, "provider", listing.provider, "episodes", moved)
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

// disabledEpisodeProviders returns which of TVDB and TMDB every library of
// the series has switched off for episodes. It reads the saved chains and
// needs an entry that is off in each: a provider that is down, disabled as a
// plugin, or uninstalled (which deletes its entries) is not switched off. A
// library with nothing switched on for episodes counts as asking both.
func disabledEpisodeProviders(ctx context.Context, tx pgx.Tx, seriesID string) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `
		WITH folders AS (
			SELECT media_folder_id AS id FROM media_item_libraries WHERE content_id = $1
		), entries AS (
			SELECT c.media_folder_id, c.capability_id, c.enabled
			FROM library_provider_chains c JOIN folders f ON f.id = c.media_folder_id
			WHERE c.capability_type = 'metadata_provider.v1'
			  AND c.content_level = CASE WHEN EXISTS (
				SELECT 1 FROM library_provider_chains l WHERE l.media_folder_id = f.id AND l.content_level = 'episode'
			  ) THEN 'episode' ELSE '' END
		)
		SELECT p.slug FROM unnest($2::text[]) AS p(slug)
		WHERE EXISTS (SELECT 1 FROM folders)
		  AND NOT EXISTS (
			SELECT 1 FROM folders f WHERE NOT COALESCE((
				SELECT bool_or(e.enabled) AND NOT bool_or(e.enabled AND e.capability_id = p.slug) AND bool_or(e.capability_id = p.slug)
				FROM entries e WHERE e.media_folder_id = f.id), false))`,
		seriesID, []string{contentid.ProviderTVDB, contentid.ProviderTMDB})
	if err != nil {
		return nil, fmt.Errorf("reading switched-off episode providers of %s: %w", seriesID, err)
	}
	slugs, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, fmt.Errorf("reading switched-off episode providers of %s: %w", seriesID, err)
	}
	off := make(map[string]bool, len(slugs))
	for _, slug := range slugs {
		off[slug] = true
	}
	return off, nil
}

// datedTitle is an air date and a comparable episode title.
type datedTitle struct{ date, title string }

// datedTitleOf returns the zero datedTitle when the date is missing, or the
// title says nothing ("Episode 5", "TBA") or names an edition, which the
// comparable form drops.
func datedTitleOf(date, title string) datedTitle {
	if date == "" || !airDateTitleIsEvidence(title) || naming.StripComparisonSafeEditionSuffix(title) != title {
		return datedTitle{}
	}
	return datedTitle{date, normalizeTitleForScoring(title)}
}

// videoIDTag is the video ID that download tools put at the end of a name;
// wordTag is a tag of that length made of words and numbers, as in
// "[Documentary]", "[LiveSession]" or "[Part2-Final]".
var (
	videoIDTag = regexp.MustCompile(`\s*\[([\w-]{11}|\d{9,10})\]\s*$`)
	wordTag    = regexp.MustCompile(`^(?:(?:(?:[A-Z][a-z]{2,})+|[A-Z]?[a-z]+|[A-Z]+)\d{0,3}|\d{1,8})(?:[-_]+(?:(?:(?:[A-Z][a-z]{2,})+|[A-Z]?[a-z]+|[A-Z]+)\d{0,3}|\d{1,8}))*$`)
)

// datedFileTitles returns the titles a by-date file name can mean, the most
// exact first: as written, without a video ID, and without release details.
// Unlike extractAirDateMatchTitle it keeps other brackets: "Talk [Part 1]" and
// "Talk [Part 2]" are two videos.
func datedFileTitles(path string) []string {
	written := naming.AirDateTitleSuffix(path)
	title := written
	if tag := videoIDTag.FindStringSubmatchIndex(title); tag != nil && !wordTag.MatchString(title[tag[2]:tag[3]]) {
		title = title[:tag[0]]
	}
	// Same length, so the match's index holds in title.
	spaced := strings.NewReplacer("[", " ", "]", " ", "(", " ", ")", " ").Replace(title)
	short := title
	if release := episodeReleaseSuffixPattern.FindStringIndex(spaced); release != nil {
		short = strings.TrimRight(title[:release[0]], " -._[(")
	}
	return []string{written, title, short}
}

// moveFilesOffDisabledProviders moves by-date files from episodes whose only
// TVDB and TMDB IDs come from switched-off providers to the same episode of
// the series' numbering provider (own, every episode it lists), inside tx,
// with the state MovePairs moves, the provider IDs, and the text an admin
// wrote or AI translated. The link pass reads only unlinked files, so nothing
// else would move them.
//
// Nothing moves a file back, so a date alone is not enough: providers can date
// a show a day apart, or list one of two videos of a day. The new episode must
// also have the title in the file's name or, when the name has none, the old
// episode's. An episode moves whole or not at all: all its files must be
// present and pick the same episode, which must have no file and no ID of a
// switched-off provider (it may have been another video's) and be no other
// episode's pick. The row it leaves stays stored, unlisted. It returns how
// many episodes moved.
func (s *MetadataService) moveFilesOffDisabledProviders(ctx context.Context, tx pgx.Tx, seriesID string, own []EpisodeResult) (int, error) {
	off, err := disabledEpisodeProviders(ctx, tx, seriesID)
	if err != nil || len(off) == 0 {
		return 0, err
	}
	numbered := make(map[episodeSlot]datedTitle, len(own))
	listed := make(map[datedTitle]int)
	for _, ep := range own {
		key := datedTitleOf(ep.AirDate, ep.Title)
		numbered[episodeSlot{ep.SeasonNumber, ep.EpisodeNumber}] = key
		listed[key]++
	}
	rows, err := tx.Query(ctx, `
		SELECT e.content_id, e.season_number, e.episode_number, e.title, COALESCE(e.air_date::text, ''), e.tvdb_id, e.tmdb_id, e.imdb_id,
		       EXISTS (SELECT 1 FROM media_files f WHERE f.episode_id = e.content_id)
		FROM episodes e WHERE e.series_id = $1`, seriesID)
	if err != nil {
		return 0, fmt.Errorf("listing episodes of %s: %w", seriesID, err)
	}
	stale := make(map[string]*models.Episode)
	places := make(map[datedTitle]*models.Episode)
	for rows.Next() {
		ep := &models.Episode{}
		var airDate string
		var hasFile bool
		if err := rows.Scan(&ep.ContentID, &ep.SeasonNumber, &ep.EpisodeNumber, &ep.Title, &airDate, &ep.TvdbID, &ep.TmdbID, &ep.ImdbID, &hasFile); err != nil {
			rows.Close()
			return 0, fmt.Errorf("scanning an episode of %s: %w", seriesID, err)
		}
		tvdbOff := ep.TvdbID != "" && off[contentid.ProviderTVDB]
		tmdbOff := ep.TmdbID != "" && off[contentid.ProviderTMDB]
		if key, ok := numbered[episodeSlot{ep.SeasonNumber, ep.EpisodeNumber}]; ok {
			// A refresh that only fills gaps can leave another provider's
			// episode stored at these numbers.
			if !hasFile && !tvdbOff && !tmdbOff && key != (datedTitle{}) && listed[key] == 1 && key == datedTitleOf(airDate, ep.Title) {
				places[key] = ep
			}
		} else if hasFile && (tvdbOff || ep.TvdbID == "") && (tmdbOff || ep.TmdbID == "") && (tvdbOff || tmdbOff) {
			stale[ep.ContentID] = ep
		}
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return 0, fmt.Errorf("listing episodes of %s: %w", seriesID, err)
	}
	if len(stale) == 0 || len(places) == 0 {
		return 0, nil
	}
	files, err := s.loadSeriesFileLinks(ctx, tx, seriesID)
	if err != nil {
		return 0, err
	}
	target := make(map[string]*models.Episode) // nil: the episode stays
	pickedBy := make(map[string]string)        // "": several episodes pick it
	planned := make(map[int]seriesFileLink)
	for _, file := range files {
		old := stale[file.EpisodeID]
		if old == nil {
			continue
		}
		titles := datedFileTitles(file.Path)
		// The written name can hold a video ID, which is no title.
		if !slices.ContainsFunc(titles[1:], airDateTitleIsEvidence) {
			titles = []string{titles[0], old.Title}
		}
		// The first title the provider lists decides, even when nothing can
		// move there: a shorter one would be another video.
		var to *models.Episode
		for _, title := range titles {
			if key := datedTitleOf(file.AirDate, title); key != (datedTitle{}) && listed[key] > 0 {
				to = places[key]
				break
			}
		}
		if before, seen := target[file.EpisodeID]; seen && before != to {
			to = nil
		}
		target[file.EpisodeID], planned[file.ID] = to, file
		if to != nil {
			if from, picked := pickedBy[to.ContentID]; picked && from != file.EpisodeID {
				pickedBy[to.ContentID] = ""
			} else {
				pickedBy[to.ContentID] = file.EpisodeID
			}
		}
	}
	var checked []string
	for id, to := range target {
		// Two IMDb IDs are two videos.
		if to == nil || pickedBy[to.ContentID] != id || (to.ImdbID != "" && stale[id].ImdbID != "") {
			delete(target, id)
			continue
		}
		checked = append(checked, id, to.ContentID)
	}
	if len(checked) == 0 {
		return 0, nil
	}
	busy, err := episodesWithOtherFiles(ctx, tx, checked, planned)
	if err != nil {
		return 0, fmt.Errorf("checking the files of %s: %w", seriesID, err)
	}
	var pairs []reattribute.IDPair
	var from, into, tvdb, tmdb, imdb []string
	for id, to := range target {
		if busy[id] || busy[to.ContentID] {
			delete(target, id)
			continue
		}
		pairs = append(pairs, reattribute.IDPair{From: id, To: to.ContentID})
		from, into = append(from, id), append(into, to.ContentID)
		tvdb, tmdb, imdb = append(tvdb, stale[id].TvdbID), append(tmdb, stale[id].TmdbID), append(imdb, stale[id].ImdbID)
	}
	if len(from) == 0 {
		return 0, nil
	}
	// The provider IDs move too: watch syncs find an episode by them. The old
	// row gives them up first, since no two rows can hold one.
	if _, err := tx.Exec(ctx, `
		UPDATE episodes SET unlisted = true, tvdb_id = '', tmdb_id = '', imdb_id = '', updated_at = NOW()
		WHERE content_id = ANY($1::text[])`, from); err != nil {
		return 0, fmt.Errorf("unlisting moved episodes of %s: %w", seriesID, err)
	}
	if _, err := tx.Exec(ctx, `
		UPDATE episodes e SET
			tvdb_id = COALESCE(NULLIF(e.tvdb_id, ''), v.tvdb),
			tmdb_id = COALESCE(NULLIF(e.tmdb_id, ''), v.tmdb),
			imdb_id = COALESCE(NULLIF(e.imdb_id, ''), v.imdb), updated_at = NOW()
		FROM unnest($1::text[], $2::text[], $3::text[], $4::text[]) AS v(id, tvdb, tmdb, imdb)
		WHERE e.content_id = v.id`, into, tvdb, tmdb, imdb); err != nil {
		return 0, fmt.Errorf("moving provider ids of %s: %w", seriesID, err)
	}
	if _, err := reattribute.MovePairs(ctx, tx, pairs); err != nil {
		return 0, fmt.Errorf("moving user state of %s: %w", seriesID, err)
	}
	if err := notifications.MoveEpisodeAvailability(ctx, tx, seriesID, from, into); err != nil {
		return 0, err
	}
	for _, pair := range pairs {
		if err := carryEpisodeLocalizations(ctx, tx, pair.From, pair.To); err != nil {
			return 0, err
		}
	}
	var relinks []fileRelink
	for _, file := range files {
		if to := target[file.EpisodeID]; to != nil {
			relinks = append(relinks, fileRelink{FileID: file.ID, From: file.EpisodeID, To: to.ContentID,
				Season: to.SeasonNumber, Episode: to.EpisodeNumber})
		}
	}
	if err := applyFileRelinks(ctx, tx, seriesID, relinks); err != nil {
		return 0, err
	}
	return len(from), nil
}

// episodesWithOtherFiles locks the files of the episodes and returns which
// episodes have other files than planned: one that is missing, or spans them
// from an earlier episode, or that a scan renamed, linked or took away since
// planned was read.
func episodesWithOtherFiles(ctx context.Context, tx pgx.Tx, episodeIDs []string, planned map[int]seriesFileLink) (map[string]bool, error) {
	rows, err := tx.Query(ctx, `
		SELECT id, episode_id, file_path, missing_since IS NOT NULL
		FROM media_files WHERE episode_id = ANY($1::text[])
		ORDER BY id FOR UPDATE`, episodeIDs)
	if err != nil {
		return nil, err
	}
	files, err := pgx.CollectRows(rows, pgx.RowToStructByPos[struct {
		ID              int
		EpisodeID, Path string
		Missing         bool
	}])
	if err != nil {
		return nil, err
	}
	busy := make(map[string]bool)
	kept := make(map[int]bool)
	for _, file := range files {
		if was := planned[file.ID]; file.Missing || was.Path != file.Path || was.EpisodeID != file.EpisodeID {
			busy[file.EpisodeID] = true
		} else {
			kept[file.ID] = true
		}
	}
	for id, file := range planned {
		if !kept[id] {
			busy[file.EpisodeID] = true
		}
	}
	rows, err = tx.Query(ctx, `
		SELECT e.content_id FROM episodes e
		WHERE e.content_id = ANY($1::text[]) AND EXISTS (`+catalog.SpanningFilesSQL("e.content_id")+`)`, episodeIDs)
	if err != nil {
		return nil, err
	}
	spanned, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return nil, err
	}
	for _, id := range spanned {
		busy[id] = true
	}
	return busy, nil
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
	tx, err := s.beginEpisodeOrderWrites(ctx, seriesID)
	if err != nil {
		return fmt.Errorf("relisting default-order episode %s: %w", contentID, err)
	}
	defer func() { _ = tx.Rollback(ctx) }()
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
