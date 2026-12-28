package metadata

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"sync"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/contentid"
	"github.com/Silo-Server/silo-server/internal/models"
)

// EpisodeOrderSettings is a series' episode order as an admin sets it
// (series_episode_orders). Empty Provider follows the library; empty OrderID
// is the provider's default order; empty FileOrder reads file names in the
// show's provider's default order, and "order" in the order OrderID names.
type EpisodeOrderSettings struct {
	Provider  string
	OrderID   string
	FileOrder string
	Layout    string
}

// Episode order errors the admin API answers with a client error.
var (
	ErrEpisodeOrderNotSeries = errors.New("episode order: the item is not a series")
	ErrEpisodeOrderInvalid   = errors.New("episode order: invalid settings")
	ErrEpisodeOrderConflict  = errors.New("episode order: changed since it was read")
	// ErrResetReorderedChild refuses Reset to Provider for one season or
	// episode of a series shown in another order than its provider's
	// default; resetting the whole series works.
	ErrResetReorderedChild = errors.New("reset to provider: this series uses its own episode order, so reset the whole series instead of one season or episode")
)

// CheckChildReset answers ErrResetReorderedChild when Reset to Provider for
// one season or episode of seriesID, refreshed through folderID (0 for the
// series' own libraries), would fail in its job because the series shows its
// own episode order. The admin API checks it before queueing the job, so the
// request fails instead of queueing a job that cannot succeed.
func (s *MetadataService) CheckChildReset(ctx context.Context, seriesID string, folderID int) error {
	ctx, err := s.withItemChainScope(ctx, seriesID, folderID)
	if err != nil {
		return err
	}
	reordered, err := s.seriesShowsOtherNumbering(ctx, seriesID, folderID)
	if err != nil {
		return err
	}
	if reordered {
		return ErrResetReorderedChild
	}
	return nil
}

// Validate checks the settings' vocabulary.
func (o EpisodeOrderSettings) Validate() error {
	switch {
	case !models.ValidEpisodeOrderProvider(o.Provider):
		return fmt.Errorf("%w: provider must be tvdb, tmdb or empty", ErrEpisodeOrderInvalid)
	case !validFileOrder(o.FileOrder):
		return fmt.Errorf("%w: file_order must be tvdb, tmdb, order or empty", ErrEpisodeOrderInvalid)
	case o.Layout != episodeLayoutSeasons && o.Layout != episodeLayoutAbsolute && o.Layout != episodeLayoutCustom:
		return fmt.Errorf("%w: layout must be seasons, absolute or custom", ErrEpisodeOrderInvalid)
	case o.OrderID != "" && o.Provider == "":
		return fmt.Errorf("%w: order_id needs a provider", ErrEpisodeOrderInvalid)
	case len(o.OrderID) > 200:
		return fmt.Errorf("%w: order_id is too long", ErrEpisodeOrderInvalid)
	}
	return nil
}

// validFileOrder reports whether v is a file order: a provider's default
// order, the chosen order (episodeFileOrderChosen), or empty.
func validFileOrder(v string) bool {
	return models.ValidEpisodeOrderProvider(v) || v == episodeFileOrderChosen
}

// normalized stores the chosen-order file order as empty when there is no
// order_id: both then read the provider's default order.
func (o EpisodeOrderSettings) normalized() EpisodeOrderSettings {
	if o.FileOrder == episodeFileOrderChosen && o.OrderID == "" {
		o.FileOrder = ""
	}
	return o
}

func (o EpisodeOrderSettings) isDefault() bool {
	return o.Provider == "" && o.OrderID == "" && o.FileOrder == "" && o.Layout == episodeLayoutSeasons
}

// EpisodeOrderProviderOrders lists one provider's episode orders for a series.
type EpisodeOrderProviderOrders struct {
	Provider string
	// Supported is false for a provider that serves only its default order.
	Supported bool
	Orders    []EpisodeOrder
	// Failed is set when listing the orders failed.
	Failed bool
}

// EpisodeOrderState is a series' episode order and the choices it has.
type EpisodeOrderState struct {
	// Override is true when the series has its own settings.
	Override bool
	Settings EpisodeOrderSettings
	// OrderName names Settings.OrderID as the provider did when it was saved.
	OrderName string
	Revision  int64
	// LibraryProvider is the provider the series follows without an
	// override: its library's setting, else the first remote provider of the
	// episode chain.
	LibraryProvider string
	Providers       []EpisodeOrderProviderOrders
}

// EpisodeOrderFileFit is how many files one file order places, and how many
// of those carry a title that agrees with their episode's.
type EpisodeOrderFileFit struct {
	FileOrder    string
	MatchedFiles int
	TitledFiles  int
	TitleMatches int
}

// placedFiles is how a series' number-named files fit an order's episodes.
type placedFiles struct {
	Files, Placed int
	// Titled counts the placed files whose name and episode both carry a
	// title that is not generic ("Episode 5"); TitleMatches those whose
	// titles agree. Numbers can fit an order the files are not named in, so
	// titles are the better hint when the files carry them.
	Titled, TitleMatches int
	// Unmatched names the files the order does not place, at most 50.
	Unmatched []string
}

// add counts one number-named file, placed on ep or not placed (nil).
func (p *placedFiles) add(file seriesFileLink, ep *EpisodeResult) {
	p.Files++
	if ep == nil {
		if len(p.Unmatched) < 50 {
			p.Unmatched = append(p.Unmatched, path.Base(file.Path))
		}
		return
	}
	p.Placed++
	if isGenericEpisodeMatchTitle(file.Title) || isGenericEpisodeMatchTitle(ep.Title) {
		return
	}
	p.Titled++
	if fileTitleMatchesEpisode(file.Title, ep.Title) {
		p.TitleMatches++
	}
}

// titlePartMarker is a trailing part number on a two-part episode's title:
// "Politics (1)", "Politics (Part 1)", "Politics, Part 1", "Politics Pt. 1".
var titlePartMarker = regexp.MustCompile(`(?i)(?:\s*\(\s*(?:(?:part|pt\.?)\s*)?(?:\d{1,2}|[ivx]{1,4})\s*\)|,?\s+(?:part|pt\.?)\s*(?:\d{1,2}|[ivx]{1,4}|one|two|three))\s*$`)

// fileTitleMatchesEpisode reports whether a file's title names ep. Providers
// and file names disagree on whether a two-part episode's title carries its
// part number, so a part marker on one side only is ignored; two different
// part numbers still disagree.
func fileTitleMatchesEpisode(fileTitle, episodeTitle string) bool {
	if episodeTitleSimilarity(fileTitle, episodeTitle) >= 0.8 {
		return true
	}
	fileBase := titlePartMarker.ReplaceAllString(fileTitle, "")
	episodeBase := titlePartMarker.ReplaceAllString(episodeTitle, "")
	if (fileBase == fileTitle) == (episodeBase == episodeTitle) {
		return false
	}
	return episodeTitleSimilarity(fileBase, episodeBase) >= 0.8
}

// episodeOrderListerProvider is a provider that lists a series' episode orders.
type episodeOrderListerProvider interface {
	Provider
	ListEpisodeOrders(ctx context.Context, providerIDs map[string]string, language string) ([]EpisodeOrder, error)
}

// requireSeries loads the item an episode order operation names, which must
// be a series.
func (s *MetadataService) requireSeries(ctx context.Context, seriesID string) (*models.MediaItem, error) {
	item, err := s.itemRepo.GetByID(ctx, seriesID)
	if err != nil {
		return nil, err
	}
	if item.Type != anchoredItemTypeSeries {
		return nil, ErrEpisodeOrderNotSeries
	}
	return item, nil
}

// seriesForEpisodeOrder loads a series with its identity IDs and scopes ctx to
// its libraries' provider chains.
func (s *MetadataService) seriesForEpisodeOrder(ctx context.Context, seriesID string) (context.Context, map[string]string, string, error) {
	item, err := s.requireSeries(ctx, seriesID)
	if err != nil {
		return ctx, nil, "", err
	}
	ctx, err = s.withItemChainScope(ctx, seriesID, 0)
	if err != nil {
		return ctx, nil, "", err
	}
	language := item.DefaultMetadataLanguage
	if language == "" {
		language = "en"
	}
	return ctx, storedIdentityProviderIDs(item), language, nil
}

// EpisodeOrderState returns the series' episode order settings and, with
// withOrders, every remote episode provider's orders for it.
func (s *MetadataService) EpisodeOrderState(ctx context.Context, seriesID string, withOrders bool) (EpisodeOrderState, error) {
	state := EpisodeOrderState{Settings: EpisodeOrderSettings{Layout: episodeLayoutSeasons}}
	ctx, ids, language, err := s.seriesForEpisodeOrder(ctx, seriesID)
	if err != nil {
		return state, err
	}
	if s.dbPool != nil {
		err := s.dbPool.QueryRow(ctx, `
			SELECT provider, order_id, order_name, file_order, layout, revision
			FROM series_episode_orders WHERE series_id = $1`, seriesID).
			Scan(&state.Settings.Provider, &state.Settings.OrderID, &state.OrderName, &state.Settings.FileOrder, &state.Settings.Layout, &state.Revision)
		switch {
		case err == nil:
			state.Override = !state.Settings.isDefault()
		case !errors.Is(err, pgx.ErrNoRows):
			return state, fmt.Errorf("loading the series episode order: %w", err)
		}
	}
	chain, err := s.resolveChainCached(ctx, 0, "episode")
	if err != nil {
		return state, err
	}
	state.LibraryProvider, err = s.seriesEpisodeOrderProvider(ctx, seriesID)
	if err != nil {
		return state, err
	}
	if state.LibraryProvider == "" {
		state.LibraryProvider = firstEpisodeOrderProvider(chain)
	}
	for _, p := range chain {
		slug := p.Slug()
		if !isEpisodeOrderProvider(slug) {
			continue
		}
		entry := EpisodeOrderProviderOrders{Provider: slug}
		if lister, ok := p.(episodeOrderListerProvider); ok && withOrders {
			orders, err := lister.ListEpisodeOrders(ctx, ids, language)
			switch {
			case errors.Is(err, ErrEpisodeOrdersUnsupported):
			case err != nil:
				entry.Supported, entry.Failed = true, true
			default:
				entry.Supported, entry.Orders = true, orders
			}
		}
		state.Providers = append(state.Providers, entry)
	}
	return state, nil
}

// SaveEpisodeOrder stores the series' settings and returns the new revision.
// Default settings make the series follow its library again. A non-nil revision must match the stored one (zero when the series
// has none), or the save fails with ErrEpisodeOrderConflict.
func (s *MetadataService) SaveEpisodeOrder(ctx context.Context, seriesID string, settings EpisodeOrderSettings, revision *int64, userID int) (int64, error) {
	if err := settings.Validate(); err != nil {
		return 0, err
	}
	settings = settings.normalized()
	if _, err := s.requireSeries(ctx, seriesID); err != nil {
		return 0, err
	}
	if settings.Layout == episodeLayoutCustom {
		// Seasons are arranged in the arranger (SaveCustomSeasons); this
		// switches back to an arrangement already stored, on the provider its
		// episode keys belong to (any of that provider's orders shares them).
		base, arranged, err := s.customLayoutBase(ctx, seriesID)
		switch {
		case err != nil:
			return 0, err
		case !arranged:
			return 0, fmt.Errorf("%w: arrange the seasons first", ErrEpisodeOrderInvalid)
		case settings.Provider == "":
			settings.Provider = base.Provider
		case settings.Provider != base.Provider:
			return 0, fmt.Errorf("%w: the seasons were arranged from %s episodes", ErrEpisodeOrderInvalid, base.Provider)
		}
	}
	orderName := s.episodeOrderName(ctx, seriesID, settings)
	var saved int64
	err := s.withEpisodeOrderWrites(ctx, seriesID, func(tx pgx.Tx) error {
		var err error
		saved, err = storeSeriesOrder(ctx, tx, seriesID, settings, orderName, revision, userID)
		return err
	})
	if err != nil {
		if errors.Is(err, ErrEpisodeOrderConflict) {
			return 0, err
		}
		return 0, fmt.Errorf("saving the series episode order: %w", err)
	}
	return saved, nil
}

// storeSeriesOrder writes the series' order row inside tx and returns its new
// revision. The series row lock serializes saves, including the first one,
// so two admins saving at once cannot both pass the revision check. A
// non-nil revision must equal the stored one (0 before the first save). The
// row is kept when the settings return to the defaults, so its revision
// never starts over and the custom arrangement stays stored.
func storeSeriesOrder(ctx context.Context, tx pgx.Tx, seriesID string, settings EpisodeOrderSettings, orderName string, revision *int64, userID int) (int64, error) {
	// A full refresh writing this series' seasons and episodes finishes first.
	// The saves already hold this lock (withEpisodeOrderWrites).
	if err := lockEpisodeOrderWritesTx(ctx, tx, seriesID); err != nil {
		return 0, err
	}
	if _, err := tx.Exec(ctx, `SELECT 1 FROM media_items WHERE content_id = $1 FOR UPDATE`, seriesID); err != nil {
		return 0, err
	}
	var stored int64
	if err := tx.QueryRow(ctx, `SELECT revision FROM series_episode_orders WHERE series_id = $1`, seriesID).
		Scan(&stored); err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return 0, err
	}
	if revision != nil && *revision != stored {
		return 0, ErrEpisodeOrderConflict
	}
	var updatedBy any
	if userID > 0 {
		updatedBy = userID
	}
	var saved int64
	err := tx.QueryRow(ctx, `
		INSERT INTO series_episode_orders (series_id, provider, order_id, order_name, file_order, layout, updated_by)
		VALUES ($1, $2, $3, $4, $5, $6, $7)
		ON CONFLICT (series_id) DO UPDATE SET
			provider = EXCLUDED.provider, order_id = EXCLUDED.order_id, order_name = EXCLUDED.order_name,
			file_order = EXCLUDED.file_order, layout = EXCLUDED.layout,
			updated_by = EXCLUDED.updated_by, updated_at = now(),
			revision = series_episode_orders.revision + 1
		RETURNING revision`,
		seriesID, settings.Provider, settings.OrderID, orderName, settings.FileOrder, settings.Layout, updatedBy).Scan(&saved)
	return saved, err
}

// fileOrderFits reports how many of files each file order other than the
// structure provider's own would place; chosen adds the chosen order
// (episodeFileOrderChosen), which reads apart only when an order_id numbered
// the episodes. File numbers do not depend on the layout, so each file order
// is tried on the order's own numbering.
func fileOrderFits(files []seriesFileLink, episodes []EpisodeResult, structureSlug string, chosen bool, providers []providerStructure) []EpisodeOrderFileFit {
	candidates := []string{"", contentid.ProviderTVDB, contentid.ProviderTMDB}
	if chosen {
		candidates = append(candidates, episodeFileOrderChosen)
	}
	var fits []EpisodeOrderFileFit
	for _, fileOrder := range candidates {
		if fileOrder == structureSlug {
			continue
		}
		trial := append([]EpisodeResult(nil), episodes...)
		if !assignFileNumbers(trial, structureSlug, fileOrder, providers) {
			continue
		}
		placed := countPlacedFiles(files, trial)
		fits = append(fits, EpisodeOrderFileFit{
			FileOrder: fileOrder, MatchedFiles: placed.Placed, TitledFiles: placed.Titled, TitleMatches: placed.TitleMatches,
		})
	}
	return fits
}

// chosenOrderReadsApart reports whether the chosen file order
// (episodeFileOrderChosen) reads file names apart from the empty one: an
// order_id numbered the episodes, and its provider is the one that did.
func (o episodeOrderSettings) chosenOrderReadsApart(structureSlug string) bool {
	return o.OrderID != "" && o.Provider == structureSlug
}

// fetchRemoteStructures asks every remote season and episode provider of the
// scoped chain for the series' seasons and episodes, the order's provider in
// the chosen order. A provider that does not know the series is left out; one
// that fails is marked failed (mergeSeriesStructure).
func (s *MetadataService) fetchRemoteStructures(ctx context.Context, ids map[string]string, language string, order episodeOrderSettings) (*providerStructures, error) {
	remote := func(chain []Provider) []EpisodeProvider {
		var out []EpisodeProvider
		for _, p := range chain {
			ep, ok := p.(EpisodeProvider)
			if _, local := p.(IdentityHintProvider); ok && !local {
				out = append(out, ep)
			}
		}
		return out
	}
	seasonChain, err := s.resolveChainCached(ctx, 0, "season")
	if err != nil {
		return nil, err
	}
	episodeChain, err := s.resolveChainCached(ctx, 0, "episode")
	if err != nil {
		return nil, err
	}

	// Every provider call is independent, so they run at once (a few at a
	// time); results land in their own slots and merge in chain and season
	// order afterwards, as a sequential fetch would have merged them.
	type answer struct {
		seasons  []SeasonResult
		episodes []EpisodeResult
		err      error
	}
	// A canceled request (the client left, or the server's deadline passed)
	// starts no further calls; the caller then returns ctx's error rather
	// than structures that would read as failed providers.
	run := func(calls []func() answer) []answer {
		out := make([]answer, len(calls))
		sem := make(chan struct{}, 6)
		var wg sync.WaitGroup
	schedule:
		for i, call := range calls {
			// select picks at random when both cases are ready, so a
			// canceled ctx is checked first.
			if ctx.Err() != nil {
				break
			}
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				break schedule
			}
			wg.Add(1)
			go func() {
				defer func() { <-sem; wg.Done() }()
				out[i] = call()
			}()
		}
		wg.Wait()
		return out
	}
	record := func(structures *providerStructures, slug string, a answer) {
		structure := structures.of(slug, false)
		if a.err != nil {
			structure.failed = structure.failed || !isProvider404(a.err)
			return
		}
		structure.seasons = append(structure.seasons, a.seasons...)
		structure.episodes = append(structure.episodes, a.episodes...)
	}

	structures := newProviderStructures()
	seasonProviders := remote(seasonChain)
	seasonCalls := make([]func() answer, len(seasonProviders))
	for i, ep := range seasonProviders {
		seasonCalls[i] = func() answer {
			seasons, err := ep.GetSeasons(ctx, SeasonsRequest{
				ProviderIDs: ids, ContentType: anchoredItemTypeSeries, Language: language, Ordering: order.orderingFor(ep.Slug()),
			})
			return answer{seasons: seasons, err: err}
		}
	}
	for i, a := range run(seasonCalls) {
		record(structures, seasonProviders[i].Slug(), a)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	episodeProviders := remote(episodeChain)
	for _, ep := range episodeProviders {
		structures.episodeChain = append(structures.episodeChain, ep.Slug())
	}
	numbers := structures.seasonNumbers()
	episodeCalls := make([]func() answer, 0, len(numbers)*len(episodeProviders))
	for _, seasonNumber := range numbers {
		for _, ep := range episodeProviders {
			episodeCalls = append(episodeCalls, func() answer {
				episodes, err := ep.GetEpisodes(ctx, EpisodesRequest{
					ProviderIDs: ids, SeasonNumber: seasonNumber, Language: language, Ordering: order.orderingFor(ep.Slug()),
				})
				return answer{episodes: episodes, err: err}
			})
		}
	}
	for i, a := range run(episodeCalls) {
		record(structures, episodeProviders[i%len(episodeProviders)].Slug(), a)
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return structures, nil
}

// countPlacedFiles counts the number-named files whose numbers name one of
// episodes in its file order, and compares their titles (placedFiles).
func countPlacedFiles(files []seriesFileLink, episodes []EpisodeResult) placedFiles {
	slots := make(map[episodeSlot]int, len(episodes))
	for i, ep := range episodes {
		if ep.FileNumbered {
			slots[episodeSlot{ep.FileSeasonNumber, ep.FileEpisodeNumber}] = i
		}
	}
	var placed placedFiles
	for _, file := range files {
		if !file.Numbered {
			continue
		}
		if i, ok := slots[episodeSlot{file.Season, file.Episode}]; ok {
			placed.add(file, &episodes[i])
		} else {
			placed.add(file, nil)
		}
	}
	return placed
}

// episodeOrderName asks the order's provider for its name; empty for the
// default order, and the ID when the provider cannot say.
func (s *MetadataService) episodeOrderName(ctx context.Context, seriesID string, settings EpisodeOrderSettings) string {
	if settings.OrderID == "" {
		return ""
	}
	ctx, ids, language, err := s.seriesForEpisodeOrder(ctx, seriesID)
	if err != nil {
		return settings.OrderID
	}
	chain, err := s.resolveChainCached(ctx, 0, "episode")
	if err != nil {
		return settings.OrderID
	}
	for _, p := range chain {
		lister, ok := p.(episodeOrderListerProvider)
		if !ok || p.Slug() != settings.Provider {
			continue
		}
		orders, err := lister.ListEpisodeOrders(ctx, ids, language)
		if err != nil {
			break
		}
		for _, order := range orders {
			if order.ID == settings.OrderID {
				return order.Name
			}
		}
	}
	return settings.OrderID
}
