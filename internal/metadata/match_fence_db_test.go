package metadata

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// showsProvider answers for a series by its TVDB ID, with that ID in every
// title, so a test can tell which match a stored row describes. before, when
// set, runs once ahead of the answer to the first request it accepts.
type showsProvider struct {
	unknown string

	mu     sync.Mutex
	before func(call string) func()
}

func (p *showsProvider) Slug() string { return "tvdb" }
func (p *showsProvider) Name() string { return "tvdb" }

func (p *showsProvider) reached(call string) {
	p.mu.Lock()
	var run func()
	if p.before != nil {
		if run = p.before(call); run != nil {
			p.before = nil
		}
	}
	p.mu.Unlock()
	if run != nil {
		run()
	}
}

func (p *showsProvider) GetMetadata(_ context.Context, req MetadataRequest) (*MetadataResult, error) {
	id := req.ProviderIDs["tvdb"]
	p.reached("item " + req.Language)
	if id == p.unknown {
		return &MetadataResult{}, nil
	}
	return &MetadataResult{
		HasMetadata: true, Title: "Show " + id + " " + req.Language, Overview: "Overview " + id,
		ProviderIDs: map[string]string{"tvdb": id},
	}, nil
}

func (p *showsProvider) GetSeasons(_ context.Context, req SeasonsRequest) ([]SeasonResult, error) {
	id := req.ProviderIDs["tvdb"]
	p.reached("seasons " + req.Language)
	if id == p.unknown {
		return nil, nil
	}
	return []SeasonResult{{SeasonNumber: 1, Title: "Season of " + id, Overview: "Overview " + id}}, nil
}

func (p *showsProvider) GetEpisodes(_ context.Context, req EpisodesRequest) ([]EpisodeResult, error) {
	id := req.ProviderIDs["tvdb"]
	p.reached("episodes " + req.Language)
	if id == p.unknown || req.SeasonNumber != 1 {
		return nil, nil
	}
	return []EpisodeResult{{SeasonNumber: 1, EpisodeNumber: 1, Title: "Episode of " + id, Overview: "Overview " + id}}, nil
}

// identifyingVideoRepo runs before ahead of the first video write, which comes
// after a refresh stored the title and before it stores seasons and episodes.
type identifyingVideoRepo struct {
	metadataVideoRepo
	once   sync.Once
	before func()
}

func (r *identifyingVideoRepo) ReplaceByContentID(ctx context.Context, contentID string, videos []models.ItemVideo) error {
	r.once.Do(r.before)
	return r.metadataVideoRepo.ReplaceByContentID(ctx, contentID, videos)
}

type overlapFixture struct {
	*identifyLockFixture
	provider     *showsProvider
	wrong, right string
	seriesID     string
}

// newOverlapFixture stores a series matched to the wrong show under seriesID,
// or under the wrong show's own anchor when seriesID is empty, without the
// edits and locks identifyLockFixture seeds.
func newOverlapFixture(t *testing.T, pool *pgxpool.Pool, seriesID string) *overlapFixture {
	t.Helper()
	nonce := time.Now().UnixNano() % 100_000_000
	f := &overlapFixture{
		identifyLockFixture: newIdentifyLockFixture(pool),
		provider:            &showsProvider{},
		wrong:               strconv.FormatInt(310_000_000+nonce, 10),
		right:               strconv.FormatInt(410_000_000+nonce, 10),
	}
	f.seriesID = "series-tvdb-" + f.wrong
	if seriesID != "" {
		f.seriesID = seriesID + "-" + f.wrong
	}
	f.seedAt(t, f.seriesID, f.wrong)
	f.service.staticProviders = []Provider{f.provider}
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM media_items WHERE content_id = ANY($1)`,
			[]string{f.seriesID, "series-tvdb-" + f.wrong, "series-tvdb-" + f.right})
	})
	for _, table := range []string{"seasons", "episodes"} {
		if _, err := pool.Exec(t.Context(), `UPDATE `+table+` SET locked_fields = '{}' WHERE series_id = $1`, f.seriesID); err != nil {
			t.Fatal(err)
		}
	}
	return f
}

// identify corrects the series to the right show, as an admin's request on
// another connection would. It returns the ID the series then has.
func (f *overlapFixture) identify(t *testing.T) string {
	t.Helper()
	admin := newIdentifyLockFixture(f.pool).service
	admin.staticProviders = []Provider{&showsProvider{}}
	result, err := admin.Process(t.Context(), ProcessRequest{
		ContentID: f.seriesID, ProviderIDs: map[string]string{"tvdb": f.right}, Mode: ModeIdentify,
	})
	if err != nil {
		t.Errorf("identify: %v", err)
		return f.seriesID
	}
	return result.ContentID
}

// correctToIMDb stores a correction to a show known only by its IMDb ID, which
// does not contradict the wrong show's TVDB ID.
func (f *overlapFixture) correctToIMDb(t *testing.T) {
	t.Helper()
	imdb := "tt" + f.right
	if _, err := f.pool.Exec(t.Context(), `UPDATE media_items SET tvdb_id = '', imdb_id = $2, identity_chosen_at = NOW() WHERE content_id = $1`, f.seriesID, imdb); err != nil {
		t.Error(err)
	}
	if err := f.providerIDs.ReplaceByContentID(t.Context(), f.seriesID, map[string]string{"imdb": imdb}); err != nil {
		t.Error(err)
	}
}

// identifyDuring runs identify while the refresh waits for the provider's
// answer to call.
func (f *overlapFixture) identifyDuring(t *testing.T, call string) {
	f.provider.before = func(reached string) func() {
		if reached != call {
			return nil
		}
		return func() { f.identify(t) }
	}
}

// assertRightShow checks that nothing stored for the series describes the
// wrong show.
func (f *overlapFixture) assertRightShow(t *testing.T, seriesID string) {
	t.Helper()
	item, err := f.items.GetByID(t.Context(), seriesID)
	if err != nil {
		t.Fatal(err)
	}
	if want := "Show " + f.right + " en"; item.Title != want || item.TvdbID != f.right || item.Overview != "Overview "+f.right {
		t.Errorf("series = title %q tvdb %q overview %q, want %q, %q and its overview", item.Title, item.TvdbID, item.Overview, want, f.right)
	}
	var stored string
	if err := f.pool.QueryRow(t.Context(), `SELECT provider_id FROM media_item_provider_ids WHERE content_id = $1 AND provider = 'tvdb'`, seriesID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored != f.right {
		t.Errorf("stored TVDB ID = %q, want %q", stored, f.right)
	}
	season, episode := f.read(t, seriesID)
	if want := "Season of " + f.right; season.Title != want {
		t.Errorf("season = %q, want %q", season.Title, want)
	}
	if want := "Episode of " + f.right; episode.Title != want {
		t.Errorf("episode = %q, want %q", episode.Title, want)
	}
	rows, err := f.pool.Query(t.Context(), `
		SELECT 'series', title || overview FROM media_item_localizations WHERE content_id = $1
		UNION ALL SELECT 'season', l.title || l.overview FROM season_localizations l JOIN seasons s ON s.content_id = l.season_content_id WHERE s.series_id = $1
		UNION ALL SELECT 'episode', l.title || l.overview FROM episode_localizations l JOIN episodes e ON e.content_id = l.episode_content_id WHERE e.series_id = $1`, seriesID)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var level, text string
		if err := rows.Scan(&level, &text); err != nil {
			t.Fatal(err)
		}
		if strings.Contains(text, f.wrong) {
			t.Errorf("%s translation = %q, which describes the wrong show", level, text)
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
}

// A refresh that read the wrong match before an Identify corrected it writes
// nothing of that match, wherever in the refresh the Identify lands.
func TestRefreshOverlappingIdentifyKeepsCorrectionDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)

	for _, tc := range []struct {
		name string
		call string
	}{
		{"before the title's answer", "item en"},
		{"before the episodes' answer", "episodes en"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t, pool, "overlap")
			f.identifyDuring(t, tc.call)
			if err := f.service.refreshItemTarget(t.Context(), f.seriesID, 0, ModeManualRefresh, true, false); err != nil {
				t.Errorf("refresh: %v, want the correction to stand without a failure", err)
			}
			f.assertRightShow(t, f.seriesID)
		})
	}

	t.Run("after the title was stored", func(t *testing.T) {
		f := newOverlapFixture(t, pool, "overlap")
		f.service.videoRepo = &identifyingVideoRepo{metadataVideoRepo: f.service.videoRepo, before: func() { f.identify(t) }}
		if err := f.service.refreshItemTarget(t.Context(), f.seriesID, 0, ModeManualRefresh, true, false); err != nil {
			t.Errorf("refresh: %v", err)
		}
		f.assertRightShow(t, f.seriesID)
	})

	t.Run("in a second metadata language", func(t *testing.T) {
		f := newOverlapFixture(t, pool, "overlap")
		swedish := insertTestFolder(t, pool, "series")
		if _, err := pool.Exec(t.Context(), `UPDATE media_folders SET metadata_language = 'sv' WHERE id = $1`, swedish); err != nil {
			t.Fatal(err)
		}
		if _, err := pool.Exec(t.Context(), `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, f.seriesID, swedish); err != nil {
			t.Fatal(err)
		}
		f.identifyDuring(t, "episodes sv")
		if err := f.service.refreshItemTarget(t.Context(), f.seriesID, 0, ModeManualRefresh, true, false); err != nil {
			t.Errorf("refresh: %v", err)
		}
		f.assertRightShow(t, f.seriesID)
	})

	// The correction gives the series the right show's ID. Writing under the
	// old one would bring the wrong match back as a second title.
	t.Run("when the correction moves the title", func(t *testing.T) {
		f := newOverlapFixture(t, pool, "")
		f.identifyDuring(t, "item en")
		if err := f.service.refreshItemTarget(t.Context(), f.seriesID, 0, ModeManualRefresh, true, false); err != nil {
			t.Errorf("refresh: %v", err)
		}
		if _, err := f.items.GetByID(t.Context(), f.seriesID); !errors.Is(err, catalog.ErrItemNotFound) {
			t.Errorf("the corrected title's old ID: %v, want it gone", err)
		}
		f.assertRightShow(t, "series-tvdb-"+f.right)
	})

	// The wrong match has nothing at the provider any more. That failure says
	// nothing about the corrected match.
	t.Run("when the wrong match has no metadata", func(t *testing.T) {
		f := newOverlapFixture(t, pool, "overlap")
		f.provider.unknown = f.wrong
		f.identifyDuring(t, "item en")
		if err := f.service.refreshItemTarget(t.Context(), f.seriesID, 0, ModeManualRefresh, true, false); err != nil {
			t.Errorf("refresh: %v, want no failure on the corrected title", err)
		}
		f.assertRightShow(t, f.seriesID)
	})
}

// A refresh or reset of one season or episode searches by its series' match,
// so an Identify of the series supersedes it too. A reset empties the row
// before it writes, and must leave the corrected row's values in place.
func TestChildRefreshOverlappingIdentifyKeepsCorrectionDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	for _, tc := range []struct {
		name   string
		target string
		call   string
		reset  bool
	}{
		{"season refresh", RefreshTargetSeason, "seasons en", false},
		{"episode refresh", RefreshTargetEpisode, "episodes en", false},
		{"season reset", RefreshTargetSeason, "episodes en", true},
		{"episode reset", RefreshTargetEpisode, "episodes en", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t, pool, "overlap")
			season, episode := f.read(t, f.seriesID)
			targetID := season.ContentID
			if tc.target == RefreshTargetEpisode {
				targetID = episode.ContentID
			}
			f.identifyDuring(t, tc.call)
			err := f.service.refreshTarget(t.Context(), tc.target, targetID, 0, ModeManualRefresh, false, tc.reset)
			// A reset that wrote nothing must not claim it did.
			if (err != nil) != tc.reset {
				t.Errorf("refresh error = %v, want one only for the reset", err)
			}
			f.assertRightShow(t, f.seriesID)
		})
	}
}

// Two files of a new title are matched at once. When the first match moves the
// title to its provider ID, the second ends on that title instead of failing
// or storing it again.
func TestInitialMatchFollowsTitleMovedByAnotherDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newOverlapFixture(t, pool, "overlap")
	moved := "series-tvdb-" + f.right
	if _, err := pool.Exec(t.Context(), `UPDATE media_items SET status = 'pending' WHERE content_id = $1`, f.seriesID); err != nil {
		t.Fatal(err)
	}
	var folderID int
	var path string
	if err := pool.QueryRow(t.Context(), `SELECT media_folder_id, file_path FROM media_files WHERE content_id = $1`, f.seriesID).Scan(&folderID, &path); err != nil {
		t.Fatal(err)
	}
	f.provider.before = func(string) func() {
		return func() {
			if err := newIdentifyLockFixture(pool).service.renameContentID(t.Context(), f.seriesID, moved, true); err != nil {
				t.Errorf("rename: %v", err)
			}
			if _, err := pool.Exec(t.Context(), `UPDATE media_items SET status = 'matched' WHERE content_id = $1`, moved); err != nil {
				t.Error(err)
			}
		}
	}
	result, err := f.service.Process(t.Context(), ProcessRequest{
		ContentID: f.seriesID, FolderID: strconv.Itoa(folderID), Language: "en", Mode: ModeInitialMatch,
		Hints: &MatchHints{Type: "series", Title: "Show", FilePath: path, TvdbID: f.wrong},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !result.Updated || result.ContentID != moved {
		t.Errorf("result = %+v, want the title at %s", result, moved)
	}
	if _, err := f.items.GetByID(t.Context(), f.seriesID); !errors.Is(err, catalog.ErrItemNotFound) {
		t.Errorf("the title's old ID: %v, want it gone", err)
	}
}

// The bulk enrichment pass looks a page of titles up and writes them later. For
// a title corrected in between it neither writes nor records an outcome: that
// would hide the new match from the next pass.
func TestBulkEnrichmentLeavesTitleCorrectedMeanwhileDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	for _, tc := range []struct {
		name  string
		empty bool
	}{{"found", false}, {"empty answer", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newOverlapFixture(t, pool, "overlap")
			if tc.empty {
				f.provider.unknown = f.wrong
			}
			f.identifyDuring(t, "item en")
			var report BulkEnrichmentProviderReport
			f.service.enrichmentState = newEnrichmentStateRepository(pool)
			f.service.enrichBulkPage(t.Context(), bulkEnrichmentTarget{provider: f.provider, limit: 1}, []enrichmentCandidate{{
				ContentID: f.seriesID, Type: "series", Language: "en", ProviderIDs: map[string]string{"tvdb": f.wrong},
			}}, &report)
			if report.Found != 0 || report.Failed != 0 {
				t.Errorf("report = %+v, want nothing found or failed", report)
			}
			var recorded bool
			if err := pool.QueryRow(t.Context(), `SELECT EXISTS (SELECT 1 FROM metadata_enrichment_state WHERE content_id = $1 AND outcome <> 'found')`, f.seriesID).Scan(&recorded); err != nil {
				t.Fatal(err)
			}
			if recorded {
				t.Error("the previous match's answer was recorded for the corrected title")
			}
			f.assertRightShow(t, f.seriesID)
		})
	}
}

// A refresh that merges its title with another one would then write what it
// fetched there. It must not when an Identify corrected that other title after
// the refresh chose it, even one that began before the refresh did.
func TestRefreshMergeKeepsCorrectionOfOtherTitleDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	service := newIdentifyLockFixture(pool).service
	for name, merge := range map[string]func(ctx context.Context, source, target string) error{
		"into": func(ctx context.Context, source, target string) error {
			_, err := canonicalizeProviderIDDuplicateInto(ctx, pool, nil, source, target, false, conflictMerge{})
			return err
		},
		"better of two": func(ctx context.Context, source, target string) error {
			_, err := canonicalizeProviderIDDuplicate(ctx, pool, nil, source, target, true, conflictMerge{})
			return err
		},
		"rebind": func(ctx context.Context, source, target string) error {
			return service.rebindItemOnto(ctx, source, target, false)
		},
	} {
		for _, corrected := range []bool{true, false} {
			t.Run(name+" corrected="+strconv.FormatBool(corrected), func(t *testing.T) {
				source, target, _ := seedProviderMergeHistory(t, pool)
				identify, err := pool.Begin(t.Context())
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = identify.Rollback(context.Background()) }()
				if corrected {
					if err := catalog.MarkIdentityChosenTx(t.Context(), identify, target); err != nil {
						t.Fatal(err)
					}
				}
				ctx, err := catalog.WithMatchFence(t.Context(), pool, source)
				if err != nil {
					t.Fatal(err)
				}
				if err := catalog.NoteMergeTarget(ctx, pool, target); err != nil {
					t.Fatal(err)
				}
				if err := identify.Commit(ctx); err != nil {
					t.Fatal(err)
				}
				if err := merge(ctx, source, target); (err != nil) != corrected {
					t.Errorf("merge error = %v, want one only for a corrected title", err)
				}
				var titles int
				if err := pool.QueryRow(ctx, `SELECT count(*) FROM media_items WHERE content_id IN ($1, $2)`, source, target).Scan(&titles); err != nil {
					t.Fatal(err)
				}
				if (titles == 2) != corrected {
					t.Errorf("%d titles left, want both only when one was corrected", titles)
				}
			})
		}
	}
}

// lookupProviderIDRepo and lookupItemRepo run found after a lookup by provider
// ID that finds a title.
type lookupProviderIDRepo struct {
	metadataProviderIDRepo
	found func()
}

func (r *lookupProviderIDRepo) FindContentIDByProviderIDs(ctx context.Context, ids map[string]string, itemType, exclude string) (string, error) {
	id, err := r.metadataProviderIDRepo.FindContentIDByProviderIDs(ctx, ids, itemType, exclude)
	if id != "" {
		r.found()
	}
	return id, err
}

type lookupItemRepo struct {
	metadataItemRepo
	found func()
}

func (r *lookupItemRepo) GetByExternalID(ctx context.Context, tmdbID, imdbID, tvdbID, itemType string) (*models.MediaItem, error) {
	item, err := r.metadataItemRepo.GetByExternalID(ctx, tmdbID, imdbID, tvdbID, itemType)
	if err == nil {
		r.found()
	}
	return item, err
}

// A refresh looks up which title holds its provider ID to merge with it. An
// Identify that takes the ID away right after the lookup must not leave that
// title as the one to merge with: its new IDs need not contradict the old one.
func TestMergeTargetCorrectedRightAfterLookupDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	for _, column := range []bool{false, true} {
		t.Run("found by column="+strconv.FormatBool(column), func(t *testing.T) {
			f := newOverlapFixture(t, pool, "overlap")
			correct := sync.OnceFunc(func() { f.correctToIMDb(t) })
			if column {
				f.service.providerIDRepo = nil
				f.service.itemRepo = &lookupItemRepo{f.service.itemRepo, correct}
			} else {
				f.service.providerIDRepo = &lookupProviderIDRepo{f.service.providerIDRepo, correct}
			}
			ctx, err := catalog.WithMatchFence(t.Context(), pool, "")
			if err != nil {
				t.Fatal(err)
			}
			owner, err := f.service.findExistingByProviderIDs(ctx, map[string]string{"tvdb": f.wrong}, "series", "")
			if err != nil {
				t.Fatal(err)
			}
			if owner != nil {
				t.Errorf("owner = %s, want none: it was corrected to another show", owner.ContentID)
			}
		})
	}
}

// checkedProviderIDRepo runs checked once, after the stored IDs of contentID
// are read, which is the lookup's last read of the title it found.
type checkedProviderIDRepo struct {
	metadataProviderIDRepo
	contentID string
	once      sync.Once
	checked   func()
}

func (r *checkedProviderIDRepo) GetByContentID(ctx context.Context, contentID string) ([]*models.MediaItemProviderID, error) {
	ids, err := r.metadataProviderIDRepo.GetByContentID(ctx, contentID)
	if contentID == r.contentID {
		r.once.Do(r.checked)
	}
	return ids, err
}

// A new match that finds its title already stored writes to that one. When an
// Identify corrects it right after the lookup accepted it, the match must not
// take the correction for the state it read.
func TestNewMatchKeepsCorrectionOfTitleItFoundDB(t *testing.T) {
	pool := chainBuiltinTestPool(t)
	f := newOverlapFixture(t, pool, "overlap")
	corrected := false
	providerIDs := f.service.providerIDRepo
	f.service.providerIDRepo = &checkedProviderIDRepo{
		metadataProviderIDRepo: providerIDs, contentID: f.seriesID,
		checked: func() {
			corrected = true
			f.correctToIMDb(t)
			// The service stores a title in one transaction, with its match
			// check, only through the real repository.
			f.service.providerIDRepo = providerIDs
		},
	}
	result, err := f.service.Process(t.Context(), ProcessRequest{
		Language: "en", Mode: ModeInitialMatch, ProviderIDs: map[string]string{"tvdb": f.wrong},
		Hints: &MatchHints{Type: "series", Title: "Show", TvdbID: f.wrong},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !corrected {
		t.Fatal("the match did not find the stored title")
	}
	if !result.Superseded || result.ContentID != f.seriesID {
		t.Errorf("result = %+v, want it superseded on %s", result, f.seriesID)
	}
	item, err := f.items.GetByID(t.Context(), f.seriesID)
	if err != nil {
		t.Fatal(err)
	}
	if item.TvdbID != "" {
		t.Errorf("tvdb = %q, want none: the correction removed it", item.TvdbID)
	}
	if season, _ := f.read(t, f.seriesID); season.Title == "Season of "+f.wrong {
		t.Errorf("season = %q, which describes the wrong show", season.Title)
	}
}
