package metadata_test

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
	"github.com/Silo-Server/silo-server/internal/metadata/nfo"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

// seriesLibrary is one library's folder for the show.
type seriesLibrary struct {
	id   int
	root string
	dir  string
}

func (l seriesLibrary) seasonDir(season int) string {
	return filepath.Join(l.dir, fmt.Sprintf("Season %02d", season))
}

// poster is the season poster file, a name of the first tier.
func (l seriesLibrary) poster(season int) string {
	return filepath.Join(l.seasonDir(season), "poster.jpg")
}

func (l seriesLibrary) media(season int) string {
	return filepath.Join(l.seasonDir(season), fmt.Sprintf("Show (2020) - S%02dE01.mkv", season))
}

// still is the episode's thumb file, a name of the first tier.
func (l seriesLibrary) still(season int) string {
	return filepath.Join(l.seasonDir(season), fmt.Sprintf("Show (2020) - S%02dE01-thumb.jpg", season))
}

// seriesFixture is one show held by two libraries, with a season and an episode
// per season number, written through the service's own entry points with the
// real NFO provider reading real files. Library B owns the stored season posters
// and episode stills and has no observation of them: B's art is what a write in
// library A must not replace.
type seriesFixture struct {
	t        *testing.T
	pool     *pgxpool.Pool
	items    *catalog.ItemRepository
	seasons  *catalog.SeasonRepository
	episodes *catalog.EpisodeRepository
	repo     *metadata.LocalSidecarRepository
	service  *metadata.MetadataService
	enqueue  *failingEnqueuer
	a, b     seriesLibrary
	series   string
	count    int
}

// failingEnqueuer is the image job queue, failing every call while fail is set.
type failingEnqueuer struct {
	inner metadata.ImageCacheJobEnqueuer
	fail  atomic.Bool
}

func (e *failingEnqueuer) Enqueue(ctx context.Context, in metadata.EnqueueImageCacheJobInput) error {
	if e.fail.Load() {
		return errors.New("the job queue is down")
	}
	return e.inner.Enqueue(ctx, in)
}

func (e *failingEnqueuer) EnqueueBatch(ctx context.Context, in []metadata.EnqueueImageCacheJobInput) (int, error) {
	if e.fail.Load() {
		return 0, errors.New("the job queue is down")
	}
	return e.inner.EnqueueBatch(ctx, in)
}

func (f *seriesFixture) seasonID(number int) string {
	return fmt.Sprintf("%s-season-%d", f.series, number)
}

func (f *seriesFixture) episodeID(number int) string {
	return fmt.Sprintf("%s-episode-%dx1", f.series, number)
}

func cachedChildPath(contentID, slot string) string {
	return "tmdb/series/" + contentID + "/" + slot + "/seed/original.webp"
}

func newSharedShowFixture(t *testing.T, seasons int) *seriesFixture {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)

	nonce := time.Now().UnixNano() % 100_000_000
	tvdb := strconv.FormatInt(500_000_000+nonce, 10)
	f := &seriesFixture{
		t: t, pool: pool, count: seasons,
		items: catalog.NewItemRepository(pool), seasons: catalog.NewSeasonRepository(pool), episodes: catalog.NewEpisodeRepository(pool),
		series: "series-tvdb-" + tvdb,
	}
	folders := catalog.NewFolderRepository(pool)

	// B's root sorts before A's, so two files of one tier go to B.
	base := t.TempDir()
	var folderIDs []int
	for _, lib := range []struct {
		name, dir string
		into      *seriesLibrary
	}{{"b", "1-b", &f.b}, {"a", "2-a", &f.a}} {
		root := filepath.Join(base, lib.dir)
		dir := filepath.Join(root, "Show (2020)")
		folder, err := folders.Create(ctx, catalog.CreateFolderInput{
			Name: "series-art-" + lib.name + "-" + strconv.FormatInt(nonce, 10), Type: "series", Paths: []string{root},
		})
		if err != nil {
			t.Fatalf("create library %s: %v", lib.name, err)
		}
		*lib.into = seriesLibrary{id: folder.ID, root: root, dir: dir}
		folderIDs = append(folderIDs, folder.ID)
		writeFixtureFile(t, filepath.Join(dir, "tvshow.nfo"),
			`<tvshow><title>Show</title><year>2020</year><uniqueid type="tvdb" default="true">`+tvdb+`</uniqueid></tvshow>`)
		for n := 1; n <= seasons; n++ {
			writeFixtureFile(t, lib.into.media(n), "video")
			writeFixtureFile(t, strings.TrimSuffix(lib.into.media(n), ".mkv")+".nfo",
				fmt.Sprintf(`<episodedetails><title>Pilot</title><season>%d</season><episode>1</episode></episodedetails>`, n))
			writeFixtureFile(t, lib.into.poster(n), "season-poster-"+lib.name)
			writeFixtureFile(t, lib.into.still(n), "still-"+lib.name)
		}
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM metadata_image_cache_jobs WHERE target_content_id LIKE $1`, f.series+"%")
		_, _ = pool.Exec(cleanup, `DELETE FROM media_files WHERE media_folder_id = ANY($1)`, folderIDs)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_item_libraries WHERE content_id = $1`, f.series)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = $1`, f.series)
		_, _ = pool.Exec(cleanup, `DELETE FROM local_artwork_observations WHERE item_id = $1`, f.series)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, folderIDs)
	})

	if err := f.items.Upsert(ctx, &models.MediaItem{
		ContentID: f.series, Type: "series", Title: "Show", Status: "matched", TvdbID: tvdb, DefaultMetadataLanguage: "en",
		Studios: []string{}, Networks: []string{}, Countries: []string{}, Genres: []string{},
	}); err != nil {
		t.Fatalf("seed the show: %v", err)
	}
	for _, lib := range []seriesLibrary{f.a, f.b} {
		if _, err := pool.Exec(ctx, `INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2)`, f.series, lib.id); err != nil {
			t.Fatalf("add the show to library %d: %v", lib.id, err)
		}
	}
	f.seedRows(ctx)
	f.repo = metadata.NewLocalSidecarRepository(pool)
	metadata.SetLockWaitForTest(f.repo, 300*time.Millisecond)
	f.enqueue = &failingEnqueuer{inner: metadata.NewImageCacheJobRepository(pool)}
	f.service = metadata.NewMetadataService(nil, nil, nil,
		f.items, catalog.NewProviderIDRepository(pool), f.episodes, f.seasons,
		catalog.NewLibraryItemRepository(pool), folders, nil, scanner.NewFileRepository(pool),
		metadata.NewSkippedRootRepository(pool), nil, catalog.NewRootClaimRepository(pool))
	f.service.SetLibraryRootResolver(folders)
	f.service.SetLocalSidecarStore(f.repo)
	f.service.SetAutoCacheImages(true)
	f.service.SetImageCacheJobEnqueuer(f.enqueue)
	for _, lib := range []seriesLibrary{f.a, f.b} {
		metadata.SetChainForTest(f.service, lib.id, nfo.NewProvider())
	}
	return f
}

// seedRows stores the show's seasons and episodes, which library B's files own,
// and the files and memberships of both libraries.
func (f *seriesFixture) seedRows(ctx context.Context) {
	f.t.Helper()
	// A show's folder is a directory its files' observed root can name only when
	// the scanner recorded it as holding one title: that is where tvshow.nfo is read.
	for _, lib := range []seriesLibrary{f.a, f.b} {
		if _, err := f.pool.Exec(ctx, `
			INSERT INTO observed_media_locations (media_folder_id, observed_root_path, content_group_count, observed_file_count)
			VALUES ($1, $2, 1, $3)`, lib.id, lib.dir, f.count); err != nil {
			f.t.Fatalf("record the show's folder of library %d: %v", lib.id, err)
		}
	}
	for n := 1; n <= f.count; n++ {
		// B owns the stored art; its source names B's file, whose copy is cached.
		if err := f.seasons.Upsert(ctx, &models.Season{
			ContentID: f.seasonID(n), SeriesID: f.series, SeasonNumber: n, Title: fmt.Sprintf("Season %d", n),
			DefaultMetadataLanguage: "en", MetadataSource: "provider",
			PosterPath: cachedChildPath(f.seasonID(n), "poster"), PosterSourcePath: "file://" + f.b.poster(n),
		}); err != nil {
			f.t.Fatalf("seed season %d: %v", n, err)
		}
		if err := f.episodes.Upsert(ctx, &models.Episode{
			ContentID: f.episodeID(n), SeriesID: f.series, SeasonID: f.seasonID(n), SeasonNumber: n, EpisodeNumber: 1,
			Title: "Pilot", DefaultMetadataLanguage: "en", MetadataSource: "provider",
			StillPath: cachedChildPath(f.episodeID(n), "still"), StillSourcePath: "file://" + f.b.still(n),
		}); err != nil {
			f.t.Fatalf("seed episode %d: %v", n, err)
		}
		for _, lib := range []seriesLibrary{f.a, f.b} {
			if _, err := f.pool.Exec(ctx, `INSERT INTO episode_libraries (episode_id, media_folder_id) VALUES ($1, $2)`, f.episodeID(n), lib.id); err != nil {
				f.t.Fatalf("add episode %d to library %d: %v", n, lib.id, err)
			}
			// The show's folder is the files' observed root, where its tvshow.nfo is.
			if _, err := f.pool.Exec(ctx, `
				INSERT INTO media_files (content_id, media_folder_id, file_path, observed_root_path, file_size, episode_id)
				VALUES ($1, $2, $3, $5, 1, $4)`, f.series, lib.id, lib.media(n), f.episodeID(n), lib.dir); err != nil {
				f.t.Fatalf("seed the media file of episode %d in library %d: %v", n, lib.id, err)
			}
		}
	}
}

// check runs the check a scan of the library makes, from a fresh listing.
func (f *seriesFixture) check(lib seriesLibrary) ([]string, error) {
	f.t.Helper()
	dirs := []string{lib.root, lib.dir}
	for n := 1; n <= f.count; n++ {
		dirs = append(dirs, lib.seasonDir(n))
	}
	return f.service.CheckLocalSidecars(context.Background(), lib.id, lib.root, scanner.ReadSidecarListing(dirs))
}

func (f *seriesFixture) mustCheck(lib seriesLibrary) []string {
	f.t.Helper()
	reapplied, err := f.check(lib)
	if err != nil {
		f.t.Fatalf("CheckLocalSidecars in library %d: %v", lib.id, err)
	}
	return reapplied
}

func (f *seriesFixture) refresh(targetType, contentID string, lib seriesLibrary) error {
	return f.service.RefreshTargetForLibrary(context.Background(), targetType, contentID, lib.id)
}

func (f *seriesFixture) childFingerprint(targetType, contentID string, lib seriesLibrary) string {
	f.t.Helper()
	records, err := f.repo.Get(context.Background(), lib.id, targetType, []string{contentID})
	if err != nil {
		f.t.Fatalf("read the fingerprint of %s %s: %v", targetType, contentID, err)
	}
	return records[contentID].Fingerprint
}

// observedOrigin is the origin of the slot's first candidate in a library's
// stored observation of a child, "" when the library has no such candidate.
func (f *seriesFixture) observedOrigin(targetType, contentID string, lib seriesLibrary, slot string) string {
	f.t.Helper()
	var origin *string
	err := f.pool.QueryRow(context.Background(), `
		SELECT candidates->$4->>'origin' FROM local_artwork_observations
		WHERE content_id = $1 AND target_type = $2 AND media_folder_id = $3`,
		contentID, targetType, lib.id, slot).Scan(&origin)
	if err != nil || origin == nil {
		return ""
	}
	return *origin
}

func (f *seriesFixture) posterSource(number int) string {
	f.t.Helper()
	season, err := f.seasons.GetByID(context.Background(), f.seasonID(number))
	if err != nil {
		f.t.Fatalf("load season %d: %v", number, err)
	}
	return fileOf(season.PosterSourcePath)
}

func (f *seriesFixture) stillSource(number int) string {
	f.t.Helper()
	episode, err := f.episodes.GetByID(context.Background(), f.episodeID(number))
	if err != nil {
		f.t.Fatalf("load episode %d: %v", number, err)
	}
	return fileOf(episode.StillSourcePath)
}

// makeExplicit gives the show an explicit episode order: its episodes record
// the numbers their files gave them, as a renumbered show's do.
func (f *seriesFixture) makeExplicit() {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(),
		`UPDATE episodes SET file_season_number = season_number WHERE series_id = $1`, f.series); err != nil {
		f.t.Fatalf("give the show an explicit episode order: %v", err)
	}
}

// walkProbe is the NFO provider with a hook that runs before each of its
// artwork walks, the file reads of the children's views.
type walkProbe struct {
	*nfo.Provider
	onWalk func()
}

func (p *walkProbe) SeasonArtworkViews(ctx context.Context, req metadata.SeasonsRequest) map[int]metadata.LocalArtworkView {
	p.onWalk()
	return p.Provider.SeasonArtworkViews(ctx, req)
}

func (p *walkProbe) EpisodeArtworkViews(ctx context.Context, req metadata.EpisodesRequest) map[int]metadata.LocalArtworkView {
	p.onWalk()
	return p.Provider.EpisodeArtworkViews(ctx, req)
}

// watchWalks puts a walkProbe in both libraries' chains.
func (f *seriesFixture) watchWalks(onWalk func()) {
	probe := &walkProbe{Provider: nfo.NewProvider(), onWalk: onWalk}
	for _, lib := range []seriesLibrary{f.a, f.b} {
		metadata.SetChainForTest(f.service, lib.id, probe)
	}
}

// storedColumns is what the show's seasons and episodes keep besides their
// artwork, and the series row's episode check time, as one comparable string.
func (f *seriesFixture) storedColumns() string {
	f.t.Helper()
	var seasons, episodes, checked *string
	err := f.pool.QueryRow(context.Background(), `
		SELECT
		  (SELECT string_agg(concat_ws('|', content_id, metadata_source, metadata_s3_path, metadata_etag), ';' ORDER BY content_id)
		     FROM seasons WHERE series_id = $1),
		  (SELECT string_agg(concat_ws('|', content_id, metadata_source, metadata_s3_path, metadata_etag), ';' ORDER BY content_id)
		     FROM episodes WHERE series_id = $1),
		  (SELECT episode_metadata_last_checked_at::text FROM media_items WHERE content_id = $1)`, f.series).Scan(&seasons, &episodes, &checked)
	if err != nil {
		f.t.Fatalf("read the stored columns: %v", err)
	}
	str := func(s *string) string {
		if s == nil {
			return "<none>"
		}
		return *s
	}
	return "seasons " + str(seasons) + "\nepisodes " + str(episodes) + "\nchecked " + str(checked)
}

// childEntry is a way a write in library A reaches the seasons and episodes.
type childEntry struct {
	name string
	run  func(f *seriesFixture)
}

var childEntries = []childEntry{
	{"series refresh", func(f *seriesFixture) {
		if err := f.refresh(metadata.RefreshTargetItem, f.series, f.a); err != nil {
			f.t.Fatalf("refresh the show in library A: %v", err)
		}
	}},
	{"direct season refresh", func(f *seriesFixture) {
		if err := f.refresh(metadata.RefreshTargetSeason, f.seasonID(1), f.a); err != nil {
			f.t.Fatalf("refresh season 1 in library A: %v", err)
		}
	}},
	{"direct episode refresh", func(f *seriesFixture) {
		if err := f.refresh(metadata.RefreshTargetEpisode, f.episodeID(1), f.a); err != nil {
			f.t.Fatalf("refresh episode 1 in library A: %v", err)
		}
	}},
	{"child re-apply", func(f *seriesFixture) {
		// The first check of a show records it; the edit then reaches the
		// children through the scan's re-apply.
		f.mustCheck(f.a)
		writeNewerFile(f.t, f.a.poster(1), "season poster replacement, a longer file")
		writeNewerFile(f.t, f.a.still(1), "episode still replacement, a longer file")
		f.mustCheck(f.a)
	}},
}

// A show with an explicit episode order numbers its episodes by that order,
// not by the files a library holds, so a library's files decide nothing about
// its children's art: neither a scan's re-apply nor a reconcile records an
// observation of what the files hold, and the stored art stays.
func childrenExplicitOrder(t *testing.T) {
	for _, tc := range []struct {
		name string
		run  func(f *seriesFixture)
	}{
		{"child re-apply", func(f *seriesFixture) {
			f.mustCheck(f.a)
			writeNewerFile(f.t, f.a.poster(1), "season poster replacement, a longer file")
			writeNewerFile(f.t, f.a.still(1), "episode still replacement, a longer file")
			f.mustCheck(f.a)
		}},
		{"reconcile", func(f *seriesFixture) {
			f.mustCheck(f.b)
			f.mustCheck(f.a)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedShowFixture(t, 1)
			f.makeExplicit()
			tc.run(f)
			if got := f.posterSource(1); got != f.b.poster(1) {
				t.Errorf("season poster source = %q, want B's %q kept", got, f.b.poster(1))
			}
			if got := f.stillSource(1); got != f.b.still(1) {
				t.Errorf("episode still source = %q, want B's %q kept", got, f.b.still(1))
			}
			if got := f.observedOrigin(metadata.RefreshTargetSeason, f.seasonID(1), f.a, "poster"); got != "" {
				t.Errorf("A's observation of the season lists %q, want none: the show's episodes are numbered by its order", got)
			}
			if got := f.observedOrigin(metadata.RefreshTargetEpisode, f.episodeID(1), f.a, "still"); got != "" {
				t.Errorf("A's observation of the episode lists %q, want none: the show's episodes are numbered by its order", got)
			}
		})
	}
}

// A library whose files won the art and then lost them hands the slot to the
// next library that offers one, as a refresh of the show would.
func childrenRemovedWinnerHandsOver(t *testing.T) {
	f := newSharedShowFixture(t, 1)
	f.mustCheck(f.a)
	f.mustCheck(f.b)
	if f.observedOrigin(metadata.RefreshTargetSeason, f.seasonID(1), f.a, "poster") == "" ||
		f.observedOrigin(metadata.RefreshTargetSeason, f.seasonID(1), f.b, "poster") == "" {
		t.Fatal("after both checks the season has no observation in one of the libraries")
	}
	if got := f.posterSource(1); got != f.b.poster(1) {
		t.Fatalf("season poster source = %q before the removal, want B's %q, which ranks first", got, f.b.poster(1))
	}
	for _, path := range []string{f.b.poster(1), f.b.still(1)} {
		if err := os.Remove(path); err != nil {
			t.Fatalf("remove B's sidecar: %v", err)
		}
	}
	f.mustCheck(f.b)
	if got := f.posterSource(1); got != f.a.poster(1) {
		t.Errorf("season poster source = %q after B's file was removed, want A's %q", got, f.a.poster(1))
	}
	if got := f.stillSource(1); got != f.a.still(1) {
		t.Errorf("episode still source = %q after B's file was removed, want A's %q", got, f.a.still(1))
	}
}

// A reconcile writes the artwork of the children it decides and nothing else:
// a row a scan left as a placeholder keeps its source and stored-metadata
// fields, no row is created, and the show's series state is not synced.
func childrenReconcileArtworkOnly(t *testing.T) {
	f := newSharedShowFixture(t, 1)
	ctx := context.Background()
	f.giveAArt(ctx)
	f.mustCheck(f.b)
	for _, table := range []string{"seasons", "episodes"} {
		if _, err := f.pool.Exec(ctx, fmt.Sprintf(
			`UPDATE %s SET metadata_source = 'scanner_fallback', metadata_s3_path = 's3://placeholder/%[1]s', metadata_etag = 'etag-%[1]s'
			 WHERE series_id = $1`, table), f.series); err != nil {
			t.Fatalf("make the %s placeholders: %v", table, err)
		}
	}
	if _, err := f.pool.Exec(ctx,
		`UPDATE media_items SET episode_metadata_last_checked_at = '2020-01-02 03:04:05+00' WHERE content_id = $1`, f.series); err != nil {
		t.Fatalf("set the show's episode check time: %v", err)
	}
	before := f.storedColumns()
	f.mustCheck(f.a)
	if got := f.posterSource(1); got != f.b.poster(1) {
		t.Fatalf("season poster source = %q after A's check, want B's %q: the reconcile did not run", got, f.b.poster(1))
	}
	if after := f.storedColumns(); after != before {
		t.Errorf("the reconcile changed more than artwork:\nbefore:\n%s\nafter:\n%s", before, after)
	}
}

// A write that fails after the show was written leaves the children's
// fingerprints and observations where they were, so the next check applies
// them again.
func childrenWriteErrorRetried(t *testing.T) {
	f := newSharedShowFixture(t, 1)
	f.mustCheck(f.a) // first sight records the show and its children
	before := f.childFingerprint(metadata.RefreshTargetSeason, f.seasonID(1), f.a)
	if before == "" {
		t.Fatal("the first check recorded no fingerprint for the season")
	}
	writeNewerFile(t, f.a.poster(1), "season poster replacement, a longer file")

	f.enqueue.fail.Store(true)
	if _, err := f.check(f.a); err != nil {
		t.Logf("check with the job queue down: %v", err)
	}
	if got := f.childFingerprint(metadata.RefreshTargetSeason, f.seasonID(1), f.a); got != before {
		t.Errorf("season fingerprint advanced %q -> %q although its jobs were not queued", before, got)
	}

	f.enqueue.fail.Store(false)
	f.mustCheck(f.a)
	if got := f.childFingerprint(metadata.RefreshTargetSeason, f.seasonID(1), f.a); got == before {
		t.Error("season fingerprint did not advance once the job queue was back")
	}
	if got := f.observedOrigin(metadata.RefreshTargetSeason, f.seasonID(1), f.a, "poster"); got != f.a.poster(1) {
		t.Errorf("A's observation of the season lists %q after the retry, want A's %q", got, f.a.poster(1))
	}
}

// A shared child whose row was not written is not a child the check
// applied: its fingerprint stays, so the next check writes it again.
func childrenRowFailureKeepsFingerprint(t *testing.T) {
	f := newSharedShowFixture(t, 1)
	f.mustCheck(f.a)
	seasonBefore := f.childFingerprint(metadata.RefreshTargetSeason, f.seasonID(1), f.a)
	episodeBefore := f.childFingerprint(metadata.RefreshTargetEpisode, f.episodeID(1), f.a)
	if seasonBefore == "" || episodeBefore == "" {
		t.Fatal("the first check recorded no fingerprint for the season or the episode")
	}
	writeNewerFile(t, f.a.poster(1), "season poster replacement, a longer file")
	writeNewerFile(t, f.a.still(1), "episode still replacement, a longer file")

	fail := metadata.FailChildRowWritesForTest(f.service)
	fail.Store(true)
	if _, err := f.check(f.a); err != nil {
		t.Logf("check with the child rows down: %v", err)
	}
	if got := f.childFingerprint(metadata.RefreshTargetSeason, f.seasonID(1), f.a); got != seasonBefore {
		t.Errorf("season fingerprint advanced %q -> %q although its row was not written", seasonBefore, got)
	}
	if got := f.childFingerprint(metadata.RefreshTargetEpisode, f.episodeID(1), f.a); got != episodeBefore {
		t.Errorf("episode fingerprint advanced %q -> %q although its row was not written", episodeBefore, got)
	}

	fail.Store(false)
	f.mustCheck(f.a)
	if got := f.childFingerprint(metadata.RefreshTargetSeason, f.seasonID(1), f.a); got == seasonBefore {
		t.Error("season fingerprint did not advance once the rows could be written")
	}
	if got := f.childFingerprint(metadata.RefreshTargetEpisode, f.episodeID(1), f.a); got == episodeBefore {
		t.Error("episode fingerprint did not advance once the rows could be written")
	}
}

// A write that selects the children's art reads their files before it takes the
// episode order writes lock and holds it only for database writes: a share that
// stalls holds up this write, not an admin's order save or another refresh of
// the series.
func childrenWalksHoldNoOrderLock(t *testing.T) {
	for _, entry := range childEntries {
		t.Run(entry.name, func(t *testing.T) {
			f := newSharedShowFixture(t, 1)
			var walks, held atomic.Int32
			f.watchWalks(func() {
				walks.Add(1)
				isHeld, err := metadata.EpisodeOrderWritesLockHeldForTest(context.Background(), f.pool, f.series)
				if err != nil {
					t.Errorf("probe the episode order writes lock: %v", err)
				} else if isHeld {
					held.Add(1)
				}
			})
			entry.run(f)
			if walks.Load() == 0 {
				t.Fatal("the write walked no files, so the test reaches nothing")
			}
			if n := held.Load(); n != 0 {
				t.Errorf("%d of %d file walks ran while the episode order writes lock was held, want none", n, walks.Load())
			}
		})
	}
}

// A save that makes the order explicit while the write reads the files is seen:
// the write decides under the lock, after the files were read, so it uses no
// view read by file numbers of a series whose rows now carry other numbers.
func childrenOrderSavedDuringWalkIsSeen(t *testing.T) {
	f := newSharedShowFixture(t, 1)
	var armed atomic.Bool
	f.watchWalks(func() {
		if !armed.Load() {
			return
		}
		if _, err := f.pool.Exec(context.Background(),
			`UPDATE episodes SET file_season_number = season_number WHERE series_id = $1`, f.series); err != nil {
			t.Errorf("save an explicit episode order during the walk: %v", err)
		}
	})
	f.mustCheck(f.b)
	armed.Store(true)
	f.mustCheck(f.a)
	if got := f.posterSource(1); got != f.b.poster(1) {
		t.Errorf("season poster source = %q, want B's %q kept", got, f.b.poster(1))
	}
	if got := f.observedOrigin(metadata.RefreshTargetSeason, f.seasonID(1), f.a, "poster"); got != "" {
		t.Errorf("A's observation of the season lists %q, want none: an explicit order was saved while the write read the files", got)
	}
	if got := f.observedOrigin(metadata.RefreshTargetEpisode, f.episodeID(1), f.a, "still"); got != "" {
		t.Errorf("A's observation of the episode lists %q, want none: an explicit order was saved while the write read the files", got)
	}
}

// A direct refresh of a season or an episode returns the failure to take the
// episode order writes lock: the refresh did not write, and an admin who asked
// for it must not read that as "nothing to refresh". Canceling the refresh
// while it reads the files makes the lock fail.
func childrenDirectRefreshReturnsLockError(t *testing.T) {
	for _, tc := range []struct {
		name, targetType string
		id               func(*seriesFixture) string
	}{
		{"season", metadata.RefreshTargetSeason, func(f *seriesFixture) string { return f.seasonID(1) }},
		{"episode", metadata.RefreshTargetEpisode, func(f *seriesFixture) string { return f.episodeID(1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSharedShowFixture(t, 1)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var walks atomic.Int32
			f.watchWalks(func() {
				walks.Add(1)
				cancel()
			})
			err := f.service.RefreshTargetForLibrary(ctx, tc.targetType, tc.id(f), f.a.id)
			if walks.Load() == 0 {
				t.Fatal("the write walked no files, so the test reaches nothing")
			}
			if err == nil || errors.Is(err, metadata.ErrMetadataNotFound) {
				t.Errorf("the refresh returned %v after the episode order writes lock failed, want the lock failure", err)
			}
		})
	}
}

// Where the selector planned a child's art, no stored local source is held by a
// probe of its folder: both libraries' observations say they offer no poster
// and no still, their shares are not mounted here, so a probe could not tell,
// and the provider's image takes both slots.
func childrenProviderImageWithoutProbe(t *testing.T) {
	const remoteSeasonPoster, remoteEpisodeStill = "tvdb://remote-season.jpg", "tvdb://remote-still.jpg"
	f := newSharedShowFixture(t, 1)
	ctx := context.Background()
	if err := metadata.StoreEmptyChildObservationsForTest(ctx, f.repo, f.series, f.seasonID(1), f.episodeID(1), []int{f.a.id, f.b.id}); err != nil {
		t.Fatalf("store the libraries' observations: %v", err)
	}
	for _, root := range []string{f.a.root, f.b.root} {
		if err := os.RemoveAll(root); err != nil {
			t.Fatalf("unmount %s: %v", root, err)
		}
	}
	series, err := f.items.GetByID(ctx, f.series)
	if err != nil {
		t.Fatalf("load the show: %v", err)
	}
	if err := metadata.PersistRemoteChildArtForTest(ctx, f.service, series, f.a.id, 1, 1, remoteSeasonPoster, remoteEpisodeStill); err != nil {
		t.Fatalf("write the show's seasons and episodes in library A: %v", err)
	}
	season, err := f.seasons.GetByID(ctx, f.seasonID(1))
	if err != nil {
		t.Fatalf("load the season: %v", err)
	}
	if season.PosterSourcePath != remoteSeasonPoster {
		t.Errorf("season poster source = %q, want the provider's image %q: no library offers its poster", season.PosterSourcePath, remoteSeasonPoster)
	}
	episode, err := f.episodes.GetByID(ctx, f.episodeID(1))
	if err != nil {
		t.Fatalf("load the episode: %v", err)
	}
	if episode.StillSourcePath != remoteEpisodeStill {
		t.Errorf("episode still source = %q, want the provider's image %q: no library offers its still", episode.StillSourcePath, remoteEpisodeStill)
	}
}

// Seasons and episodes two libraries hold keep the art their owner offers when a
// write in another library, which cannot tell whether the owner still offers it,
// runs: whichever entry point carries the write.
func TestLocalArtworkChildrenDB(t *testing.T) {
	t.Run("season_poster_unknown_owner", func(t *testing.T) {
		for _, entry := range childEntries {
			t.Run(entry.name, func(t *testing.T) {
				f := newSharedShowFixture(t, 1)
				entry.run(f)
				if got := f.posterSource(1); got != f.b.poster(1) {
					t.Errorf("season poster source = %q, want B's %q: A cannot tell whether B still offers it", got, f.b.poster(1))
				}
				if got := f.observedOrigin(metadata.RefreshTargetSeason, f.seasonID(1), f.a, "poster"); got != f.a.poster(1) {
					t.Errorf("A's observation of the season lists %q, want A's %q", got, f.a.poster(1))
				}
			})
		}
	})

	t.Run("episode_still_unknown_owner", func(t *testing.T) {
		for _, entry := range childEntries {
			t.Run(entry.name, func(t *testing.T) {
				f := newSharedShowFixture(t, 1)
				entry.run(f)
				if got := f.stillSource(1); got != f.b.still(1) {
					t.Errorf("episode still source = %q, want B's %q: A cannot tell whether B still offers it", got, f.b.still(1))
				}
				if got := f.observedOrigin(metadata.RefreshTargetEpisode, f.episodeID(1), f.a, "still"); got != f.a.still(1) {
					t.Errorf("A's observation of the episode lists %q, want A's %q", got, f.a.still(1))
				}
			})
		}
	})

	// A season-scoped refresh replaces only the covered season's observation.
	t.Run("sibling_kept", func(t *testing.T) {
		f := newSharedShowFixture(t, 2)
		sentinel := `{"poster": {"source": "file://sentinel", "tier": 0, "origin": "sentinel-origin"}}`
		if _, err := f.pool.Exec(context.Background(), `
			INSERT INTO local_artwork_observations (content_id, target_type, item_id, media_folder_id, candidates)
			VALUES ($1, 'season', $2, $3, $4::jsonb)`, f.seasonID(2), f.series, f.a.id, sentinel); err != nil {
			t.Fatalf("store the sibling's observation: %v", err)
		}
		if err := f.refresh(metadata.RefreshTargetSeason, f.seasonID(1), f.a); err != nil {
			t.Fatalf("refresh season 1 in library A: %v", err)
		}
		if got := f.observedOrigin(metadata.RefreshTargetSeason, f.seasonID(1), f.a, "poster"); got != f.a.poster(1) {
			t.Errorf("A's observation of season 1 lists %q, want A's %q", got, f.a.poster(1))
		}
		if got := f.observedOrigin(metadata.RefreshTargetSeason, f.seasonID(2), f.a, "poster"); got != "sentinel-origin" {
			t.Errorf("A's observation of season 2 lists %q after a refresh of season 1, want its sentinel kept", got)
		}
	})

	// A direct refresh of a season or an episode reports the failure of the
	// children's observation commit; the admin who asked for it must see it.
	t.Run("direct_refresh_returns_child_write_error", func(t *testing.T) {
		for _, tc := range []struct {
			name, targetType string
			id               func(*seriesFixture) string
		}{
			{"season", metadata.RefreshTargetSeason, func(f *seriesFixture) string { return f.seasonID(1) }},
			{"episode", metadata.RefreshTargetEpisode, func(f *seriesFixture) string { return f.episodeID(1) }},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newSharedShowFixture(t, 1)
				restore := metadata.SetArtworkCommitHookForTest(func(string) error { return errors.New("the commit failed") })
				err := f.refresh(tc.targetType, tc.id(f), f.a)
				restore()
				if err == nil {
					t.Error("the refresh returned nil after the children's commit failed, want the failure")
				}
				if retryErr := f.refresh(tc.targetType, tc.id(f), f.a); retryErr != nil {
					t.Errorf("the refresh with a working commit = %v, want nil", retryErr)
				}
			})
		}
	})

	t.Run("explicit_order_decides_nothing", childrenExplicitOrder)
	t.Run("removed_winner_sidecar_hands_over", childrenRemovedWinnerHandsOver)
	t.Run("reconcile_writes_artwork_only", childrenReconcileArtworkOnly)
	t.Run("child_write_error_retried", childrenWriteErrorRetried)
	t.Run("child_row_failure_keeps_fingerprint", childrenRowFailureKeepsFingerprint)
	t.Run("file_walks_hold_no_order_lock", childrenWalksHoldNoOrderLock)
	t.Run("order_saved_during_walk_is_seen", childrenOrderSavedDuringWalkIsSeen)
	t.Run("provider_image_without_probe", childrenProviderImageWithoutProbe)
	t.Run("direct_refresh_returns_lock_error", childrenDirectRefreshReturnsLockError)
}
