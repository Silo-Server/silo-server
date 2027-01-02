package metadata

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ---------------------------------------------------------------------------
// Fake repositories for episode/season testing
// ---------------------------------------------------------------------------

// fakeEpisodeRepo implements metadataEpisodeRepo with an in-memory store keyed
// by (series_id, season_number, episode_number).
type fakeEpisodeRepo struct {
	mu                 sync.Mutex
	episodes           map[string]*models.Episode // key: "seriesID:season:episode"
	listByNumbersErr   error
	bulkUpsertErr      error
	upsertErrors       map[string]error
	getByNumberCalls   int
	listByNumbersCalls int
	upserts            int
	bulkUpserts        int
	// beforeFirstWrite, when set, runs once before the next write is applied.
	beforeFirstWrite func()
}

// runWriteHook runs and clears beforeFirstWrite, outside the lock so the hook
// may read the repository.
func (r *fakeEpisodeRepo) runWriteHook() {
	r.mu.Lock()
	hook := r.beforeFirstWrite
	r.beforeFirstWrite = nil
	r.mu.Unlock()
	if hook != nil {
		hook()
	}
}

func newFakeEpisodeRepo() *fakeEpisodeRepo {
	return &fakeEpisodeRepo{
		episodes:     make(map[string]*models.Episode),
		upsertErrors: make(map[string]error),
	}
}

func episodeKey(seriesID string, season, episode int) string {
	return fmt.Sprintf("%s:%d:%d", seriesID, season, episode)
}

func (r *fakeEpisodeRepo) GetBySeriesAndNumber(_ context.Context, seriesID string, season, episode int) (*models.Episode, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.getByNumberCalls++
	key := episodeKey(seriesID, season, episode)
	if ep, ok := r.episodes[key]; ok {
		cp := *ep
		return &cp, nil
	}
	return nil, catalog.ErrEpisodeNotFound
}

// GetBySeriesAndFileNumber matches by shown numbers: the fake keeps no file
// numbers.
func (r *fakeEpisodeRepo) GetBySeriesAndFileNumber(ctx context.Context, seriesID string, season, episode int) (*models.Episode, error) {
	return r.GetBySeriesAndNumber(ctx, seriesID, season, episode)
}

func (r *fakeEpisodeRepo) GetByID(_ context.Context, contentID string) (*models.Episode, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ep := range r.episodes {
		if ep.ContentID == contentID {
			cp := *ep
			return &cp, nil
		}
	}
	return nil, catalog.ErrEpisodeNotFound
}

func (r *fakeEpisodeRepo) ListBySeriesAndAirDates(_ context.Context, seriesID string, airDates []string) (map[string][]*models.Episode, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	dateSet := make(map[string]struct{}, len(airDates))
	for _, airDate := range airDates {
		dateSet[airDate] = struct{}{}
	}
	result := make(map[string][]*models.Episode, len(dateSet))
	for _, ep := range r.episodes {
		if ep.SeriesID != seriesID || ep.AirDate == nil {
			continue
		}
		key := ep.AirDate.Format("2006-01-02")
		if _, ok := dateSet[key]; !ok {
			continue
		}
		cp := *ep
		result[key] = append(result[key], &cp)
	}
	for key := range result {
		sort.Slice(result[key], func(i, j int) bool {
			left := result[key][i]
			right := result[key][j]
			if left.SeasonNumber != right.SeasonNumber {
				return left.SeasonNumber < right.SeasonNumber
			}
			return left.EpisodeNumber < right.EpisodeNumber
		})
	}
	return result, nil
}

func (r *fakeEpisodeRepo) ListBySeries(_ context.Context, seriesID string) ([]*models.Episode, error) {
	return r.listBySeries(seriesID), nil
}

func (r *fakeEpisodeRepo) ListAllBySeries(_ context.Context, seriesID string) ([]*models.Episode, error) {
	return r.listBySeries(seriesID), nil
}

func (r *fakeEpisodeRepo) ListBySeriesAndNumbers(
	_ context.Context,
	seriesID string,
	seasonNumbers []int32,
	episodeNumbers []int32,
) ([]*models.Episode, error) {
	r.mu.Lock()
	r.listByNumbersCalls++
	err := r.listByNumbersErr
	r.mu.Unlock()
	if err != nil {
		return nil, err
	}
	requested := make(map[string]struct{}, len(seasonNumbers))
	for i := range seasonNumbers {
		requested[episodeKey(seriesID, int(seasonNumbers[i]), int(episodeNumbers[i]))] = struct{}{}
	}
	all := r.listBySeries(seriesID)
	result := make([]*models.Episode, 0, len(all))
	for _, episode := range all {
		if _, ok := requested[episodeKey(seriesID, episode.SeasonNumber, episode.EpisodeNumber)]; ok {
			result = append(result, episode)
		}
	}
	return result, nil
}

func (r *fakeEpisodeRepo) ListBySeasonID(_ context.Context, seasonID string) ([]*models.Episode, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var result []*models.Episode
	for _, ep := range r.episodes {
		if ep.SeasonID == seasonID {
			cp := *ep
			result = append(result, &cp)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		left := result[i]
		right := result[j]
		if left.SeasonNumber != right.SeasonNumber {
			return left.SeasonNumber < right.SeasonNumber
		}
		return left.EpisodeNumber < right.EpisodeNumber
	})
	return result, nil
}

func (r *fakeEpisodeRepo) Upsert(_ context.Context, ep *models.Episode) error {
	r.runWriteHook()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.upserts++
	if err := r.upsertErrors[episodeKey(ep.SeriesID, ep.SeasonNumber, ep.EpisodeNumber)]; err != nil {
		return err
	}
	r.applyUpsertLocked(ep)
	return nil
}

func (r *fakeEpisodeRepo) applyUpsertLocked(ep *models.Episode) {
	key := episodeKey(ep.SeriesID, ep.SeasonNumber, ep.EpisodeNumber)
	if existing, ok := r.episodes[key]; ok {
		// Preserve the existing content_id (mirrors the ON CONFLICT behavior).
		ep.ContentID = existing.ContentID
		// Update fields in place.
		cp := *ep
		r.episodes[key] = &cp
	} else {
		cp := *ep
		r.episodes[key] = &cp
	}
}

func (r *fakeEpisodeRepo) BulkUpsert(_ context.Context, seriesID string, episodes []*models.Episode) error {
	r.runWriteHook()
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bulkUpserts++
	for i, ep := range episodes {
		if ep == nil {
			return fmt.Errorf("episode %d is nil", i)
		}
		if ep.SeriesID != seriesID {
			return fmt.Errorf("episode %d belongs to series %q, want %q", i, ep.SeriesID, seriesID)
		}
		if !catalog.FitsPostgresInteger(ep.SeasonNumber) || !catalog.FitsPostgresInteger(ep.EpisodeNumber) || !catalog.FitsPostgresInteger(ep.Runtime) {
			return fmt.Errorf("episode %d has a value outside the PostgreSQL integer range", i)
		}
	}
	if r.bulkUpsertErr != nil {
		return r.bulkUpsertErr
	}
	for _, ep := range episodes {
		r.applyUpsertLocked(ep)
	}
	return nil
}

func (r *fakeEpisodeRepo) UpsertCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.upserts
}

func (r *fakeEpisodeRepo) BulkUpsertCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bulkUpserts
}

func (r *fakeEpisodeRepo) GetByNumberCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.getByNumberCalls
}

func (r *fakeEpisodeRepo) ListByNumbersCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listByNumbersCalls
}

// listBySeries returns all episodes for a series, for test assertions.
func (r *fakeEpisodeRepo) listBySeries(seriesID string) []*models.Episode {
	r.mu.Lock()
	defer r.mu.Unlock()
	var result []*models.Episode
	for _, ep := range r.episodes {
		if ep.SeriesID == seriesID {
			cp := *ep
			result = append(result, &cp)
		}
	}
	return result
}

// fakeSeasonRepo implements metadataSeasonRepo with an in-memory store keyed
// by (series_id, season_number).
type fakeSeasonRepo struct {
	mu               sync.Mutex
	seasons          map[string]*models.Season // key: "seriesID:seasonNum"
	listErr          error
	bulkUpsertErr    error
	upsertErrors     map[string]error
	getByNumberCalls int
	listCalls        int
	upserts          int
	bulkUpserts      int
}

func newFakeSeasonRepo() *fakeSeasonRepo {
	return &fakeSeasonRepo{
		seasons:      make(map[string]*models.Season),
		upsertErrors: make(map[string]error),
	}
}

func seasonKey(seriesID string, seasonNum int) string {
	return fmt.Sprintf("%s:%d", seriesID, seasonNum)
}

func (r *fakeSeasonRepo) GetBySeriesAndNumber(_ context.Context, seriesID string, seasonNum int) (*models.Season, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.getByNumberCalls++
	key := seasonKey(seriesID, seasonNum)
	if s, ok := r.seasons[key]; ok {
		cp := *s
		return &cp, nil
	}
	return nil, catalog.ErrSeasonNotFound
}

func (r *fakeSeasonRepo) GetByID(_ context.Context, contentID string) (*models.Season, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, season := range r.seasons {
		if season.ContentID == contentID {
			cp := *season
			return &cp, nil
		}
	}
	return nil, catalog.ErrSeasonNotFound
}

func (r *fakeSeasonRepo) Upsert(_ context.Context, s *models.Season) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.upserts++
	if err := r.upsertErrors[seasonKey(s.SeriesID, s.SeasonNumber)]; err != nil {
		return err
	}
	r.applyUpsertLocked(s)
	return nil
}

func (r *fakeSeasonRepo) applyUpsertLocked(s *models.Season) {
	key := seasonKey(s.SeriesID, s.SeasonNumber)
	existing, ok := r.seasons[key]
	if ok {
		// Preserve existing content_id (mirrors ON CONFLICT behavior).
		s.ContentID = existing.ContentID
	}
	cp := *s
	if ok && cp.AirDate == nil {
		cp.AirDate = existing.AirDate
	}
	cp.WriteBackdrop, cp.BackdropFillOnly = false, false
	// Like SeasonRepository, only a write marked WriteBackdrop changes the
	// stored backdrop.
	if !s.WriteBackdrop || (s.BackdropFillOnly && ok && existing.BackdropPath != "") {
		cp.BackdropPath, cp.BackdropSourcePath, cp.BackdropThumbhash = "", "", ""
		if ok {
			cp.BackdropPath, cp.BackdropSourcePath, cp.BackdropThumbhash = existing.BackdropPath, existing.BackdropSourcePath, existing.BackdropThumbhash
		}
	}
	r.seasons[key] = &cp
}

func (r *fakeSeasonRepo) BulkUpsert(_ context.Context, seasons []*models.Season) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bulkUpserts++
	if r.bulkUpsertErr != nil {
		return r.bulkUpsertErr
	}
	for _, s := range seasons {
		r.applyUpsertLocked(s)
	}
	return nil
}

func (r *fakeSeasonRepo) ClearBackdropsExcept(_ context.Context, seriesID string, keep []int32) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.seasons {
		if s.SeriesID == seriesID && !slices.Contains(keep, int32(s.SeasonNumber)) {
			s.BackdropPath, s.BackdropSourcePath, s.BackdropThumbhash = "", "", ""
		}
	}
	return nil
}

func (r *fakeSeasonRepo) ListBySeriesAndNumbers(_ context.Context, seriesID string, seasonNumbers []int32) ([]*models.Season, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.listCalls++
	if r.listErr != nil {
		return nil, r.listErr
	}
	requested := make(map[int]struct{}, len(seasonNumbers))
	for _, seasonNumber := range seasonNumbers {
		requested[int(seasonNumber)] = struct{}{}
	}
	var result []*models.Season
	for _, season := range r.seasons {
		if season.SeriesID == seriesID {
			if _, ok := requested[season.SeasonNumber]; !ok {
				continue
			}
			cp := *season
			result = append(result, &cp)
		}
	}
	sort.Slice(result, func(i, j int) bool {
		return result[i].SeasonNumber < result[j].SeasonNumber
	})
	return result, nil
}

func (r *fakeSeasonRepo) UpsertCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.upserts
}

func (r *fakeSeasonRepo) BulkUpsertCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.bulkUpserts
}

func (r *fakeSeasonRepo) GetByNumberCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.getByNumberCalls
}

func (r *fakeSeasonRepo) ListCalls() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.listCalls
}

// fakeLocalizationRepo stores localization rows of one kind in memory, keyed
// by content ID and language, and counts each call.
type fakeLocalizationRepo[T any] struct {
	localizations   map[string]*T
	keyOf           func(*T) string
	bulkGetErr      error
	bulkUpsertErr   error
	upsertErrors    map[string]error
	getCalls        int
	bulkGetCalls    int
	upsertCalls     int
	bulkUpsertCalls int
}

func newFakeLocalizationRepo[T any](keyOf func(*T) string) fakeLocalizationRepo[T] {
	return fakeLocalizationRepo[T]{
		localizations: make(map[string]*T),
		keyOf:         keyOf,
		upsertErrors:  make(map[string]error),
	}
}

// seasonLocalizationKey keys every localization row, episode rows included.
func seasonLocalizationKey(contentID, language string) string {
	return contentID + ":" + language
}

func (r *fakeLocalizationRepo[T]) Get(_ context.Context, contentID, language string) (*T, error) {
	r.getCalls++
	loc := r.localizations[seasonLocalizationKey(contentID, language)]
	if loc == nil {
		return nil, nil
	}
	cp := *loc
	return &cp, nil
}

func (r *fakeLocalizationRepo[T]) getByIDs(contentIDs []string, language string) (map[string]*T, error) {
	r.bulkGetCalls++
	if r.bulkGetErr != nil {
		return nil, r.bulkGetErr
	}
	result := make(map[string]*T, len(contentIDs))
	for _, contentID := range contentIDs {
		if loc := r.localizations[seasonLocalizationKey(contentID, language)]; loc != nil {
			cp := *loc
			result[contentID] = &cp
		}
	}
	return result, nil
}

func (r *fakeLocalizationRepo[T]) Upsert(_ context.Context, loc *T) error {
	r.upsertCalls++
	if err := r.upsertErrors[r.keyOf(loc)]; err != nil {
		return err
	}
	r.store(loc)
	return nil
}

func (r *fakeLocalizationRepo[T]) BulkUpsert(_ context.Context, localizations []*T) error {
	r.bulkUpsertCalls++
	if r.bulkUpsertErr != nil {
		return r.bulkUpsertErr
	}
	for _, loc := range localizations {
		r.store(loc)
	}
	return nil
}

func (r *fakeLocalizationRepo[T]) store(loc *T) {
	cp := *loc
	r.localizations[r.keyOf(loc)] = &cp
}

type fakeSeasonLocalizationRepo struct {
	fakeLocalizationRepo[models.SeasonLocalization]
}

func newFakeSeasonLocalizationRepo() *fakeSeasonLocalizationRepo {
	return &fakeSeasonLocalizationRepo{newFakeLocalizationRepo(func(loc *models.SeasonLocalization) string {
		return seasonLocalizationKey(loc.SeasonContentID, loc.Language)
	})}
}

func (r *fakeSeasonLocalizationRepo) GetBySeasonIDs(_ context.Context, contentIDs []string, language string) (map[string]*models.SeasonLocalization, error) {
	return r.getByIDs(contentIDs, language)
}

type fakeEpisodeLocalizationRepo struct {
	fakeLocalizationRepo[models.EpisodeLocalization]
}

func newFakeEpisodeLocalizationRepo() *fakeEpisodeLocalizationRepo {
	return &fakeEpisodeLocalizationRepo{newFakeLocalizationRepo(func(loc *models.EpisodeLocalization) string {
		return seasonLocalizationKey(loc.EpisodeContentID, loc.Language)
	})}
}

func (r *fakeEpisodeLocalizationRepo) GetByEpisodeIDs(_ context.Context, contentIDs []string, language string) (map[string]*models.EpisodeLocalization, error) {
	return r.getByIDs(contentIDs, language)
}

// fakeEpisodeLinkerFileRepo extends fakeFileRepo with EpisodeLinker methods,
// allowing the fallback synthesis to list unlinked files and link them.
type fakeEpisodeLinkerFileRepo struct {
	fakeFileRepo
	files        map[int]*models.MediaFile // fileID -> file
	episodeLinks map[int]string            // fileID -> episodeID
}

func newFakeEpisodeLinkerFileRepo() *fakeEpisodeLinkerFileRepo {
	return &fakeEpisodeLinkerFileRepo{
		fakeFileRepo: *newFakeFileRepo(),
		files:        make(map[int]*models.MediaFile),
		episodeLinks: make(map[int]string),
	}
}

func (r *fakeEpisodeLinkerFileRepo) addFile(file *models.MediaFile) {
	r.fakeFileRepo.mu.Lock()
	defer r.fakeFileRepo.mu.Unlock()
	cp := *file
	r.files[file.ID] = &cp
}

func (r *fakeEpisodeLinkerFileRepo) UpdateEpisodeLink(_ context.Context, fileID int, _ string, episodeID string, seasonNum, episodeNum int) error {
	r.fakeFileRepo.mu.Lock()
	defer r.fakeFileRepo.mu.Unlock()
	r.episodeLinks[fileID] = episodeID
	if file, ok := r.files[fileID]; ok {
		file.EpisodeID = episodeID
		file.SeasonNumber = seasonNum
		file.EpisodeNumber = episodeNum
	}
	return nil
}

func (r *fakeEpisodeLinkerFileRepo) ListBySeriesUnlinked(_ context.Context, seriesContentID string) ([]*models.MediaFile, error) {
	r.fakeFileRepo.mu.Lock()
	defer r.fakeFileRepo.mu.Unlock()
	var result []*models.MediaFile
	for _, file := range r.files {
		cid := r.fakeFileRepo.contentIDs[file.ID]
		if cid != seriesContentID {
			continue
		}
		if _, linked := r.episodeLinks[file.ID]; linked {
			continue
		}
		cp := *file
		result = append(result, &cp)
	}
	return result, nil
}

// ---------------------------------------------------------------------------
// Test helpers
// ---------------------------------------------------------------------------

type fallbackTestHarness struct {
	service     *MetadataService
	itemRepo    *fakeItemRepo
	fileRepo    *fakeEpisodeLinkerFileRepo
	episodeRepo *fakeEpisodeRepo
	seasonRepo  *fakeSeasonRepo
	libraryRepo *fakeLibraryRepo
}

func newFallbackTestHarness() *fallbackTestHarness {
	h := &fallbackTestHarness{
		itemRepo:    newFakeItemRepo(),
		fileRepo:    newFakeEpisodeLinkerFileRepo(),
		episodeRepo: newFakeEpisodeRepo(),
		seasonRepo:  newFakeSeasonRepo(),
		libraryRepo: newFakeLibraryRepo(),
	}
	h.service = &MetadataService{
		itemRepo:    h.itemRepo,
		fileRepo:    h.fileRepo,
		episodeRepo: h.episodeRepo,
		seasonRepo:  h.seasonRepo,
		libraryRepo: h.libraryRepo,
	}
	return h
}

// ---------------------------------------------------------------------------
// Tests
// ---------------------------------------------------------------------------

// Fansub files give an episode number and no season. Linking one to the wrong
// episode plays the wrong video, so a name that could mean a later season, an
// extra, or another order's numbering stays unlinked.
func TestEnsureSeriesEpisodeLinks_UnseasonedNumbers(t *testing.T) {
	const unlisted, fallback = -1, -2 // season 1 rows that are no evidence
	for _, tt := range []struct {
		name    string
		path    string // under /tv/
		seasons []int  // seasons with an episode 2
		wantID  string
	}{
		{"number every season has", "Example Show/[Group] Example Show - 02 (1080p) [ABCD1234].mkv", []int{0, 1, 2}, "s1"},
		{"release tag without a resolution first", "Example Show/[Group] Example Show - 02 (BD 1080p HEVC).mkv", []int{1}, "s1"},
		{"no show title in the name", "Example Show/02.mkv", []int{1, 2}, "s1"},
		{"release folder", "[Group] Example Show (01-12) (1080p) [Batch]/[Group] Example Show - 02 (1080p).mkv", []int{1, 2}, "s1"},
		{"season label", "Example Show/[Group] Example Show S2 - 02 (1080p).mkv", []int{1, 2}, "s2"},
		{"special", "Example Show/Example Show - 02.mkv", []int{0}, ""},
		{"number only a later season has", "Example Show/Example Show - 02.mkv", []int{2}, ""},
		{"sequel title", "Example Show/Example Show II - 02.mkv", []int{1}, ""},
		{"sequel title after the year", "Example Show (2019)/Example Show (2019) II - 02.mkv", []int{1}, ""},
		{"remake", "Example Show (2019)/Example Show (2024) - 02.mkv", []int{1}, ""},
		{"sequel folder", "Example Show II/Example Show II - 02.mkv", []int{1}, ""},
		{"sequel folder without a show title in the name", "Example Show II/02.mkv", []int{1}, ""},
		{"sequel folder with the plain show title", "Example Show 第2期/Example Show - 02.mkv", []int{1}, ""},
		{"sequel folder labeled in brackets", "Example Show [Part 2]/Example Show - 02.mkv", []int{1}, ""},
		{"remake in a folder without a year", "Example Show/Example Show (2024) - 02.mkv", []int{1}, ""},
		{"release folder with a year", "Example Show (2019) (01-12) [1080p]/02.mkv", []int{1}, "s1"},
		{"sequel title without a show folder", "Example Show Zoku - 02.mkv", []int{1}, ""},
		{"creditless opening", "Example Show/Example Show - NCOP 2.mkv", []int{1}, ""},
		{"extra labeled after the number", "Example Show/Example Show - 02 [OVA][1080p].mkv", []int{1}, ""},
		{"extra labeled in a release tag", "Example Show/Example Show - 02 (1080p OVA).mkv", []int{1}, ""},
		{"recap between two episodes", "Example Show/02.5.mkv", []int{1}, ""},
		{"other-language title with one reading", "Rei no Bangumi/[Group] Rei no Bangumi - 02 (1080p).mkv", []int{1}, "s1"},
		{"other-language title with two readings", "Rei no Bangumi/Rei no Bangumi - 02.mkv", []int{1, 2}, ""},
		{"other-language sequel", "Rei no Bangumi 2/Rei no Bangumi 2 - 02.mkv", []int{1}, ""},
		{"episode title must agree", "Example Show/Example Show - 02 - Reborn.mkv", []int{1, 2}, ""},
		{"another order's numbering", "Example Show/Example Show - 02.mkv", []int{unlisted}, ""},
		{"scanner fallback", "Example Show/Example Show - 02.mkv", []int{fallback}, ""},
	} {
		t.Run(tt.name, func(t *testing.T) {
			h := newFallbackTestHarness()
			const seriesID = "unseasoned-series"
			if err := h.itemRepo.Upsert(t.Context(), &models.MediaItem{ContentID: seriesID, Title: "Example Show (2019)", Year: 2019, Type: "series", Status: "matched"}); err != nil {
				t.Fatal(err)
			}
			for _, season := range tt.seasons {
				episode := &models.Episode{ContentID: fmt.Sprintf("s%d", season), SeriesID: seriesID, SeasonNumber: season, EpisodeNumber: 2, Title: "The Arrival", MetadataSource: "provider"}
				switch season {
				case unlisted:
					episode.SeasonNumber, episode.Unlisted = 1, true
				case fallback:
					episode.SeasonNumber, episode.MetadataSource = 1, "scanner_fallback"
				}
				if err := h.episodeRepo.Upsert(t.Context(), episode); err != nil {
					t.Fatal(err)
				}
			}
			file := &models.MediaFile{ID: 1, MediaFolderID: 1, FilePath: "/tv/" + tt.path}
			h.fileRepo.addFile(file)
			h.fileRepo.contentIDs[file.ID] = seriesID
			if err := h.service.ensureSeriesEpisodeLinks(t.Context(), seriesID); err != nil {
				t.Fatal(err)
			}
			if got := h.fileRepo.episodeLinks[file.ID]; got != tt.wantID {
				t.Fatalf("episode link = %q, want %q", got, tt.wantID)
			}
		})
	}
}

// TestFallbackEpisode_PartialProviderCoverageKeepsScannerEpisodes verifies that
// when a provider supplies metadata for some episodes but not all, the
// scanner-derived fallback rows are preserved for the missing episodes.
func TestFallbackEpisode_PartialProviderCoverageKeepsScannerEpisodes(t *testing.T) {
	h := newFallbackTestHarness()
	ctx := context.Background()

	seriesID := "series-partial-1"

	// Create the series item (already matched).
	h.itemRepo.Upsert(ctx, &models.MediaItem{
		ContentID: seriesID,
		Title:     "Partial Show",
		Type:      "series",
		Status:    "matched",
		Studios:   []string{},
		Networks:  []string{},
		Countries: []string{},
		Genres:    []string{},
	})

	// Provider supplied S01E01 only.
	h.seasonRepo.Upsert(ctx, &models.Season{
		ContentID:      "season-provider-1",
		SeriesID:       seriesID,
		SeasonNumber:   1,
		Title:          "Season 1",
		MetadataSource: "provider",
	})
	h.episodeRepo.Upsert(ctx, &models.Episode{
		ContentID:      "ep-provider-s01e01",
		SeriesID:       seriesID,
		SeasonID:       "season-provider-1",
		SeasonNumber:   1,
		EpisodeNumber:  1,
		Title:          "Pilot",
		MetadataSource: "provider",
	})

	// But there are also files for S01E02 and S01E03 that the provider didn't
	// know about.
	files := []*models.MediaFile{
		{ID: 10, MediaFolderID: 10, FilePath: "/media/tv/Partial Show/Season 01/Partial.Show.S01E02.mkv", SeasonNumber: 1, EpisodeNumber: 2},
		{ID: 11, MediaFolderID: 10, FilePath: "/media/tv/Partial Show/Season 01/Partial.Show.S01E03.mkv", SeasonNumber: 1, EpisodeNumber: 3},
	}
	for _, f := range files {
		h.fileRepo.addFile(f)
		h.fileRepo.contentIDs[f.ID] = seriesID
	}

	// Synthesize fallback episodes for the gaps.
	if err := h.service.SynthesizeFallbackEpisodes(ctx, seriesID); err != nil {
		t.Fatalf("SynthesizeFallbackEpisodes failed: %v", err)
	}

	// Scanner-derived episodes should exist for the gaps.
	ep2, err := h.episodeRepo.GetBySeriesAndNumber(ctx, seriesID, 1, 2)
	if err != nil {
		t.Fatalf("S01E02 not created: %v", err)
	}
	if ep2.MetadataSource != "scanner_fallback" {
		t.Errorf("S01E02 metadata_source: want scanner_fallback, got %q", ep2.MetadataSource)
	}

	ep3, err := h.episodeRepo.GetBySeriesAndNumber(ctx, seriesID, 1, 3)
	if err != nil {
		t.Fatalf("S01E03 not created: %v", err)
	}
	if ep3.MetadataSource != "scanner_fallback" {
		t.Errorf("S01E03 metadata_source: want scanner_fallback, got %q", ep3.MetadataSource)
	}

	// Total episodes should be 3.
	allEpisodes := h.episodeRepo.listBySeries(seriesID)
	if len(allEpisodes) != 3 {
		t.Errorf("expected 3 total episodes, got %d", len(allEpisodes))
	}
}

// ResetEdits empties a stored season's lockable fields and locks, as
// catalog.SeasonRepository.ResetEdits does.
func (r *fakeSeasonRepo) ResetEdits(_ context.Context, contentID string, keepText bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range r.seasons {
		if s.ContentID == contentID {
			if !keepText {
				s.Title, s.Overview = "", ""
			}
			s.AirDate, s.LockedFields = nil, []int{}
			return nil
		}
	}
	return fmt.Errorf("season %s not found", contentID)
}

// ResetEdits empties a stored episode's lockable fields and locks, as
// catalog.EpisodeRepository.ResetEdits does.
func (r *fakeEpisodeRepo) ResetEdits(_ context.Context, contentID string, keepText bool) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, ep := range r.episodes {
		if ep.ContentID == contentID {
			if !keepText {
				ep.Title, ep.Overview = "", ""
			}
			ep.AirDate, ep.Runtime, ep.LockedFields = nil, 0, []int{}
			return nil
		}
	}
	return fmt.Errorf("episode %s not found", contentID)
}
