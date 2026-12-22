package metadata

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// viewSource stands in for the builtin NFO provider: a local sidecar source
// whose item artwork view a test sets, so a library's files can change between
// two writes without a filesystem.
type viewSource struct {
	mu   sync.Mutex
	view LocalArtworkView
}

func (v *viewSource) Slug() string       { return "nfo" }
func (v *viewSource) Name() string       { return "View Source" }
func (v *viewSource) ForTypes() []string { return []string{"movie"} }
func (v *viewSource) ItemSidecarPaths(context.Context, MetadataRequest) LocalSidecars {
	return LocalSidecars{}
}
func (v *viewSource) SeasonSidecarPaths(context.Context, SeasonsRequest) map[int]LocalSidecars {
	return nil
}
func (v *viewSource) EpisodeSidecarPaths(context.Context, EpisodesRequest) map[int]LocalSidecars {
	return nil
}
func (v *viewSource) SeasonArtworkViews(context.Context, SeasonsRequest) map[int]LocalArtworkView {
	return nil
}
func (v *viewSource) EpisodeArtworkViews(context.Context, EpisodesRequest) map[int]LocalArtworkView {
	return nil
}

func (v *viewSource) ItemArtworkView(context.Context, ImageRequest) LocalArtworkView {
	v.mu.Lock()
	defer v.mu.Unlock()
	return maps.Clone(v.view)
}

func (v *viewSource) set(view LocalArtworkView) {
	v.mu.Lock()
	defer v.mu.Unlock()
	v.view = view
}

// images are the local candidates GetImages would return for the view: the
// first candidate of a slot, every candidate of the backdrop slot.
func (v *viewSource) images() []RemoteImage {
	v.mu.Lock()
	defer v.mu.Unlock()
	var out []RemoteImage
	for _, slot := range slices.Sorted(maps.Keys(v.view)) {
		candidates := v.view[slot].Candidates
		if slot != ArtworkSlotBackdrop && len(candidates) > 1 {
			candidates = candidates[:1]
		}
		for _, candidate := range candidates {
			out = append(out, RemoteImage{ProviderID: "nfo", Type: imageTypeOfArtworkSlot(slot), URL: candidate.Source})
		}
	}
	return out
}

type selectionLibrary struct {
	id   int
	root string
	src  *viewSource
}

// file is a path in the library's title folder.
func (l *selectionLibrary) file(name string) string {
	return filepath.Join(l.root, "Film (2020)", name)
}

type selectionFixture struct {
	t         *testing.T
	pool      *pgxpool.Pool
	items     *catalog.ItemRepository
	backdrops *catalog.ItemBackdropRepository
	repo      *LocalSidecarRepository
	service   *MetadataService
	a, b      *selectionLibrary
	id        string
	nonce     int64
	seeded    []string
}

func newSelectionFixture(t *testing.T) *selectionFixture {
	t.Helper()
	pool := localArtworkTestPool(t)
	ctx := context.Background()
	nonce := time.Now().UnixNano() % 100_000_000
	folders := catalog.NewFolderRepository(pool)
	f := &selectionFixture{
		t: t, pool: pool, nonce: nonce,
		items:     catalog.NewItemRepository(pool),
		backdrops: catalog.NewItemBackdropRepository(pool),
		repo:      NewLocalSidecarRepository(pool),
		id:        fmt.Sprintf("movie-tmdb-%d", 800_000_000+nonce),
	}
	f.repo.lockWait = 200 * time.Millisecond
	for _, name := range []string{"a", "b"} {
		root := filepath.Join(t.TempDir(), name)
		folder, err := folders.Create(ctx, catalog.CreateFolderInput{
			Name: fmt.Sprintf("selection-%s-%d", name, nonce), Type: "movie", Paths: []string{root},
		})
		if err != nil {
			t.Fatalf("create library %s: %v", name, err)
		}
		library := &selectionLibrary{id: folder.ID, root: root, src: &viewSource{}}
		if name == "a" {
			f.a = library
		} else {
			f.b = library
		}
	}
	t.Cleanup(func() {
		cleanup := context.Background()
		_, _ = pool.Exec(cleanup, `DELETE FROM media_items WHERE content_id = ANY($1)`, f.seeded)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_item_libraries WHERE content_id = ANY($1)`, f.seeded)
		_, _ = pool.Exec(cleanup, `DELETE FROM media_folders WHERE id = ANY($1)`, []int{f.a.id, f.b.id})
	})
	f.service = NewMetadataService(nil, nil, nil, f.items, catalog.NewProviderIDRepository(pool),
		catalog.NewEpisodeRepository(pool), catalog.NewSeasonRepository(pool),
		catalog.NewLibraryItemRepository(pool), folders, nil, nil, nil, nil, nil)
	f.service.SetLocalSidecarStore(f.repo)
	f.service.SetAutoCacheImages(true)
	f.service.SetImageCacheJobEnqueuer(&recordingImageCacheJobEnqueuer{})
	for _, library := range []*selectionLibrary{f.a, f.b} {
		f.useLocalMetadata(library, true)
	}
	return f
}

// useLocalMetadata puts the view source in a library's chain, or takes it out.
func (f *selectionFixture) useLocalMetadata(library *selectionLibrary, on bool) {
	f.service.chainCacheMu.Lock()
	defer f.service.chainCacheMu.Unlock()
	var chain []Provider
	if on {
		chain = []Provider{library.src}
	}
	f.service.chainCache[chainCacheKeyForTest(library.id, "movie")] = chainCacheEntry{providers: chain, expiresAt: time.Now().Add(time.Hour)}
}

func cachedPath(contentID, slot string) string {
	return "tmdb/movie/" + contentID + "/" + slot + "/seed/original.webp"
}

// seed stores a matched movie held by the given libraries.
func (f *selectionFixture) seed(contentID string, item models.MediaItem, libraries ...*selectionLibrary) {
	f.t.Helper()
	ctx := context.Background()
	item.ContentID, item.Type, item.Title, item.Status = contentID, "movie", "Film", "matched"
	item.TmdbID = strings.TrimPrefix(contentID, "movie-tmdb-")
	item.DefaultMetadataLanguage = "en"
	item.Studios, item.Networks, item.Countries, item.Genres = []string{}, []string{}, []string{}, []string{}
	if err := f.items.Upsert(ctx, &item); err != nil {
		f.t.Fatalf("seed %s: %v", contentID, err)
	}
	f.seeded = append(f.seeded, contentID)
	for _, library := range libraries {
		f.join(contentID, library)
	}
}

func (f *selectionFixture) join(contentID string, library *selectionLibrary) {
	f.t.Helper()
	if _, err := f.pool.Exec(context.Background(),
		`INSERT INTO media_item_libraries (content_id, media_folder_id) VALUES ($1, $2) ON CONFLICT DO NOTHING`, contentID, library.id); err != nil {
		f.t.Fatalf("join %s to library %d: %v", contentID, library.id, err)
	}
}

// storeObservation stores a library's row for the item as an earlier write
// would have left it.
func (f *selectionFixture) storeObservation(contentID string, library *selectionLibrary, view LocalArtworkView) {
	f.t.Helper()
	if err := f.repo.CommitArtworkObservations(context.Background(), artworkCommit{
		ContentID: contentID, TargetType: RefreshTargetItem, ItemID: contentID,
		Folder: library.id, Slots: view, Members: []int{f.a.id, f.b.id},
	}); err != nil {
		f.t.Fatalf("store observation of %s in library %d: %v", contentID, library.id, err)
	}
}

// write runs the item write a scan, refresh or match of library makes, with
// the library's current view carried to it.
func (f *selectionFixture) write(library *selectionLibrary, contentID string, mode RefreshMode) error {
	f.t.Helper()
	ctx := withLocalItemArtworkView(context.Background(), library.id, library.src, ImageRequest{})
	_, err := f.service.mergeAndPersist(ctx,
		ProcessRequest{ContentID: contentID, Mode: mode, Language: "en", FolderID: strconv.Itoa(library.id)},
		&MetadataResult{HasMetadata: true, Title: "Film", ProviderIDs: map[string]string{"tmdb": strings.TrimPrefix(contentID, "movie-tmdb-")}},
		library.src.images(), nil, nil, "movie")
	return err
}

func (f *selectionFixture) item(contentID string) *models.MediaItem {
	f.t.Helper()
	item, err := f.items.GetByID(context.Background(), contentID)
	if err != nil {
		f.t.Fatalf("load %s: %v", contentID, err)
	}
	return item
}

func (f *selectionFixture) observed(contentID string, library *selectionLibrary) LocalArtworkView {
	f.t.Helper()
	rows, err := f.repo.ArtworkObservations(context.Background(), RefreshTargetItem, contentID)
	if err != nil {
		f.t.Fatalf("observations of %s: %v", contentID, err)
	}
	for _, row := range rows {
		if row.FolderID == library.id {
			return row.Slots
		}
	}
	return nil
}

// firstOrigin is the origin of the slot's first stored candidate, "" when the
// view holds none.
func firstOrigin(view LocalArtworkView, slot ArtworkSlot) string {
	if candidates := view[slot].Candidates; len(candidates) > 0 {
		return candidates[0].Origin
	}
	return ""
}

func (f *selectionFixture) extraBackdrops(contentID string) []string {
	f.t.Helper()
	rows, err := f.backdrops.ListByContentIDs(context.Background(), []string{contentID})
	if err != nil {
		f.t.Fatalf("backdrops of %s: %v", contentID, err)
	}
	var sources []string
	for _, row := range rows[contentID] {
		sources = append(sources, fileOfSource(row.SourcePath))
	}
	return sources
}

// fileOfSource is the file a local source names, without its fingerprint.
func fileOfSource(source string) string {
	if path, ok := localImageSourceFilePath(strings.TrimSpace(source)); ok {
		return path
	}
	return source
}

func (f *selectionFixture) assertSource(item *models.MediaItem, slot ArtworkSlot, want LocalArtworkCandidate, why string) {
	f.t.Helper()
	got := map[ArtworkSlot]string{
		ArtworkSlotPoster: item.PosterSourcePath, ArtworkSlotBanner: item.BannerSourcePath, ArtworkSlotBackdrop: item.BackdropSourcePath,
	}[slot]
	if fileOfSource(got) != want.Origin {
		f.t.Errorf("%s source = %q, want %q (%s)", slot, fileOfSource(got), want.Origin, why)
	}
}

func hookArtworkFence(t *testing.T, hook func(event, itemID string)) {
	t.Helper()
	testHookLocalArtworkFence = hook
	t.Cleanup(func() { testHookLocalArtworkFence = nil })
}

// A write in library A never changes a slot library B owns and has no view of.
func selectionUnknownOwnerKept(t *testing.T) {
	for _, tc := range []struct {
		name string
		mode RefreshMode
	}{{"manual refresh", ModeManualRefresh}, {"scheduled refresh", ModeScheduledRefresh}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newSelectionFixture(t)
			bPoster, bBanner, bFanart := artworkCandidate(1, f.b.file("poster.jpg")), artworkCandidate(0, f.b.file("banner.jpg")), artworkCandidate(1, f.b.file("fanart.jpg"))
			aPoster, aBanner, aFanart := artworkCandidate(0, f.a.file("Film (2020)-poster.jpg")), artworkCandidate(1, f.a.file("banner.jpg")), artworkCandidate(1, f.a.file("fanart.jpg"))
			f.seed(f.id, models.MediaItem{
				PosterPath: cachedPath(f.id, "poster"), PosterSourcePath: bPoster.Source,
				BannerPath: cachedPath(f.id, "banner"), BannerSourcePath: bBanner.Source,
				BackdropPath: cachedPath(f.id, "backdrop"), BackdropSourcePath: bFanart.Source,
			}, f.a, f.b)
			f.a.src.set(LocalArtworkView{
				ArtworkSlotPoster: knownSlot(aPoster), ArtworkSlotBanner: knownSlot(aBanner), ArtworkSlotBackdrop: knownSlot(aFanart),
			})

			if err := f.write(f.a, f.id, tc.mode); err != nil {
				t.Fatalf("write in library A: %v", err)
			}
			item := f.item(f.id)
			f.assertSource(item, ArtworkSlotPoster, bPoster, "B owns it and has no view")
			f.assertSource(item, ArtworkSlotBanner, bBanner, "B owns it and has no view")
			f.assertSource(item, ArtworkSlotBackdrop, bFanart, "B owns it and has no view")
			if got := f.observed(f.id, f.a); firstOrigin(got, ArtworkSlotPoster) != aPoster.Origin {
				t.Errorf("A's row = %+v, want A's cleanly read slots written", got)
			}
			if got := f.observed(f.id, f.b); got != nil {
				t.Errorf("B's row = %+v, want none: A's write never writes B's", got)
			}
		})
	}

	t.Run("owner with local metadata off", func(t *testing.T) {
		f := newSelectionFixture(t)
		bPoster := artworkCandidate(1, f.b.file("poster.jpg"))
		aPoster := artworkCandidate(0, f.a.file("Film (2020)-poster.jpg"))
		f.seed(f.id, models.MediaItem{PosterPath: cachedPath(f.id, "poster"), PosterSourcePath: bPoster.Source}, f.a, f.b)
		f.useLocalMetadata(f.b, false)
		f.a.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(aPoster)})
		if err := f.write(f.a, f.id, ModeManualRefresh); err != nil {
			t.Fatalf("write in library A: %v", err)
		}
		f.assertSource(f.item(f.id), ArtworkSlotPoster, aPoster, "B has local metadata off, so it is no eligible owner")
	})
}

// The same two libraries written in either order end on the same poster:
// A's tier-0 file.
func selectionTraceOrderIndependent(t *testing.T) {
	for _, order := range [][]string{{"a", "b"}, {"b", "a"}} {
		t.Run(strings.Join(order, " then "), func(t *testing.T) {
			f := newSelectionFixture(t)
			aPoster, bPoster := artworkCandidate(0, f.a.file("Film (2020)-poster.jpg")), artworkCandidate(1, f.b.file("poster.jpg"))
			f.seed(f.id, models.MediaItem{}, f.a, f.b)
			f.a.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(aPoster)})
			f.b.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(bPoster)})
			for round := 0; round < 2; round++ {
				for _, name := range order {
					library := map[string]*selectionLibrary{"a": f.a, "b": f.b}[name]
					if err := f.write(library, f.id, ModeManualRefresh); err != nil {
						t.Fatalf("round %d, write in library %s: %v", round, name, err)
					}
				}
			}
			f.assertSource(f.item(f.id), ArtworkSlotPoster, aPoster, "the lowest tier wins whichever library wrote last")
		})
	}
}

// A slot a library could not read is not a slot it emptied.
func selectionUnreadableKept(t *testing.T) {
	f := newSelectionFixture(t)
	aPoster, aBanner := artworkCandidate(0, f.a.file("Film (2020)-poster.jpg")), artworkCandidate(0, f.a.file("banner.jpg"))
	aFanart, aExtra := artworkCandidate(0, f.a.file("Film (2020)-fanart.jpg")), artworkCandidate(3, f.a.file("extrafanart/1.jpg"))
	bPoster, bFanart := artworkCandidate(1, f.b.file("poster.jpg")), artworkCandidate(1, f.b.file("fanart.jpg"))
	f.seed(f.id, models.MediaItem{
		PosterPath: cachedPath(f.id, "poster"), PosterSourcePath: aPoster.Source,
		BannerPath: cachedPath(f.id, "banner"), BannerSourcePath: aBanner.Source,
		BackdropPath: cachedPath(f.id, "backdrop"), BackdropSourcePath: aFanart.Source,
	}, f.a, f.b)
	if _, err := f.backdrops.Replace(context.Background(), f.id, []models.ItemBackdrop{{SourcePath: aExtra.Source}}); err != nil {
		t.Fatal(err)
	}
	stored := LocalArtworkView{
		ArtworkSlotPoster: knownSlot(aPoster), ArtworkSlotBanner: knownSlot(aBanner), ArtworkSlotBackdrop: knownSlot(aFanart, aExtra),
	}
	f.storeObservation(f.id, f.a, stored)
	f.storeObservation(f.id, f.b, LocalArtworkView{
		ArtworkSlotPoster: knownSlot(bPoster), ArtworkSlotBanner: knownSlot(), ArtworkSlotBackdrop: knownSlot(bFanart),
	})
	// A's folder, NFO and extrafanart folder could not be read this time.
	f.a.src.set(LocalArtworkView{
		ArtworkSlotPoster: {Known: false}, ArtworkSlotBanner: {Known: false}, ArtworkSlotBackdrop: {Known: false},
	})

	if err := f.write(f.a, f.id, ModeManualRefresh); err != nil {
		t.Fatalf("write in library A: %v", err)
	}
	item := f.item(f.id)
	f.assertSource(item, ArtworkSlotPoster, aPoster, "unreadable is not removed")
	f.assertSource(item, ArtworkSlotBanner, aBanner, "unreadable is not removed")
	f.assertSource(item, ArtworkSlotBackdrop, aFanart, "unreadable is not removed")
	if got := f.extraBackdrops(f.id); !slices.Equal(got, []string{aExtra.Origin}) {
		t.Errorf("extra backdrops = %v, want A's extrafanart kept", got)
	}
	row := f.observed(f.id, f.a)
	for slot, want := range stored {
		if len(row[slot].Candidates) != len(want.Candidates) || !row[slot].Known {
			t.Errorf("A's stored %s = %+v, want %+v kept", slot, row[slot], want)
		}
	}
}

// Another session holds the title's fence past the wait: the write stores
// nothing, and the next write after the release applies the edit.
func selectionBusyNoLostEdit(t *testing.T) {
	f := newSelectionFixture(t)
	bPoster, aPoster := artworkCandidate(1, f.b.file("poster.jpg")), artworkCandidate(0, f.a.file("Film (2020)-poster.jpg"))
	f.seed(f.id, models.MediaItem{PosterPath: cachedPath(f.id, "poster"), PosterSourcePath: bPoster.Source}, f.a, f.b)
	f.storeObservation(f.id, f.b, LocalArtworkView{ArtworkSlotPoster: knownSlot(bPoster)})
	f.a.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(aPoster)})

	holder := NewLocalSidecarRepository(f.pool)
	release, locked, err := holder.LockItem(context.Background(), f.id)
	if err != nil || !locked {
		t.Fatalf("hold the title's lock: locked=%v err=%v", locked, err)
	}
	held := true
	defer func() {
		if held {
			release()
		}
	}()

	if err := f.write(f.a, f.id, ModeManualRefresh); !errors.Is(err, errLocalSidecarBusy) {
		t.Fatalf("write while another session holds the fence = %v, want errLocalSidecarBusy", err)
	}
	f.assertSource(f.item(f.id), ArtworkSlotPoster, bPoster, "a busy write stores nothing")
	if got := f.observed(f.id, f.a); got != nil {
		t.Errorf("A's row = %+v after a busy write, want none", got)
	}

	release()
	held = false
	if err := f.write(f.a, f.id, ModeManualRefresh); err != nil {
		t.Fatalf("write after the release: %v", err)
	}
	f.assertSource(f.item(f.id), ArtworkSlotPoster, aPoster, "the retry applies the edit")
	if got := f.observed(f.id, f.a); firstOrigin(got, ArtworkSlotPoster) != aPoster.Origin {
		t.Errorf("A's row = %+v after the retry, want the edit stored", got)
	}
}

// A library whose files name another title than the item keeps (its NFO, as
// its last check recorded it, contradicts the item's ID) skips local metadata
// on its own writes, so its stored observation describes that other title. A
// write in the other library leaves it out: its poster does not win, and the
// banner it held clears, as no library that agrees with the item offers one.
func selectionConflictingLibraryLeftOut(t *testing.T) {
	f := newSelectionFixture(t)
	ctx := context.Background()
	aPoster := artworkCandidate(1, f.a.file("poster.jpg"))
	bPoster, bBanner := artworkCandidate(0, f.b.file("Film (2020)-poster.jpg")), artworkCandidate(0, f.b.file("banner.jpg"))
	f.seed(f.id, models.MediaItem{
		PosterPath: cachedPath(f.id, "poster"), PosterSourcePath: bPoster.Source,
		BannerPath: cachedPath(f.id, "banner"), BannerSourcePath: bBanner.Source,
	}, f.a, f.b)
	f.storeObservation(f.id, f.b, LocalArtworkView{ArtworkSlotPoster: knownSlot(bPoster), ArtworkSlotBanner: knownSlot(bBanner)})
	if err := f.repo.Upsert(ctx, []localSidecarRecord{{
		FolderID: f.b.id, TargetType: RefreshTargetItem, ContentID: f.id, ItemID: f.id, Fingerprint: "b",
		ProviderIDs: map[string]string{"tmdb": strconv.FormatInt(990_000_000+f.nonce, 10)},
	}}); err != nil {
		t.Fatalf("record library B's check: %v", err)
	}
	t.Cleanup(func() {
		_, _ = f.pool.Exec(context.Background(), `DELETE FROM local_sidecar_fingerprints WHERE content_id = $1`, f.id)
	})
	f.a.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(aPoster), ArtworkSlotBanner: knownSlot()})

	if err := f.write(f.a, f.id, ModeManualRefresh); err != nil {
		t.Fatalf("write in library A: %v", err)
	}
	item := f.item(f.id)
	f.assertSource(item, ArtworkSlotPoster, aPoster, "B's files name another title")
	if item.BannerSourcePath != "" {
		t.Errorf("banner source = %q, want none: only B, whose files name another title, offered one", item.BannerSourcePath)
	}
}

// The write publishes the view it reads under the fence, not the one it read
// at discovery.
func selectionReadBeforeLock(t *testing.T) {
	f := newSelectionFixture(t)
	stale, fresh := artworkCandidate(1, f.a.file("poster.jpg")), artworkCandidate(0, f.a.file("Film (2020)-poster.jpg"))
	f.seed(f.id, models.MediaItem{}, f.a, f.b)
	f.a.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(stale)})
	// Another write replaces A's files after this write's discovery and
	// before its fence: the write publishes what it reads under the fence.
	hookArtworkFence(t, func(event, itemID string) {
		if event == "acquired" && itemID == f.id {
			f.a.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(fresh)})
		}
	})
	if err := f.write(f.a, f.id, ModeManualRefresh); err != nil {
		t.Fatalf("write in library A: %v", err)
	}
	f.assertSource(f.item(f.id), ArtworkSlotPoster, fresh, "the view read under the fence decides")
	if got := f.observed(f.id, f.a); firstOrigin(got, ArtworkSlotPoster) != fresh.Origin {
		t.Errorf("A's row = %+v, want the view read under the fence", got)
	}
}

// Library A writes on the fast path while it is the title's only library.
// B joins afterwards. B's write keeps the poster it cannot judge, and A's
// next write brings both to the order-independent winner.
func selectionJoinRace(t *testing.T) {
	f := newSelectionFixture(t)
	aPoster, bPoster := artworkCandidate(1, f.a.file("poster.jpg")), artworkCandidate(0, f.b.file("Film (2020)-poster.jpg"))
	f.seed(f.id, models.MediaItem{}, f.a)
	f.a.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(aPoster)})
	if err := f.write(f.a, f.id, ModeManualRefresh); err != nil {
		t.Fatalf("write in library A alone: %v", err)
	}
	f.assertSource(f.item(f.id), ArtworkSlotPoster, aPoster, "A's own art")
	if got := f.observed(f.id, f.a); got != nil {
		t.Fatalf("A's row = %+v after a single-library write, want none", got)
	}

	f.join(f.id, f.b)
	f.b.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(bPoster)})
	if err := f.write(f.b, f.id, ModeManualRefresh); err != nil {
		t.Fatalf("write in library B after it joined: %v", err)
	}
	f.assertSource(f.item(f.id), ArtworkSlotPoster, aPoster, "A has no row yet, so B cannot judge A's file")

	if err := f.write(f.a, f.id, ModeManualRefresh); err != nil {
		t.Fatalf("second write in library A: %v", err)
	}
	f.assertSource(f.item(f.id), ArtworkSlotPoster, bPoster, "with both rows stored, the lowest tier wins")
	if f.observed(f.id, f.a) == nil || f.observed(f.id, f.b) == nil {
		t.Errorf("rows after convergence: A %+v, B %+v, want both", f.observed(f.id, f.a), f.observed(f.id, f.b))
	}
}

// A write whose target ID moves after it took the fence fails busy rather than
// wait while it holds the dedup lock, when the new title's fence is taken.
func selectionConflictRebind(t *testing.T) {
	f := newSelectionFixture(t)
	single, multi := f.id, f.id+"-multi"
	f.seed(single, models.MediaItem{}, f.a)
	f.seed(multi, models.MediaItem{}, f.a, f.b)
	view := LocalArtworkView{ArtworkSlotPoster: knownSlot(artworkCandidate(0, f.a.file("Film (2020)-poster.jpg")))}
	f.a.src.set(view)
	// The fence is library A's for one write.
	newFence := func() (*artworkFence, context.Context) {
		ctx := withLocalItemArtworkView(context.Background(), f.a.id, f.a.src, ImageRequest{})
		return f.service.newArtworkFence(ctx, ProcessRequest{FolderID: strconv.Itoa(f.a.id)}), ctx
	}

	t.Run("fails busy when the new title's fence is taken", func(t *testing.T) {
		holder := NewLocalSidecarRepository(f.pool)
		release, locked, err := holder.LockItem(context.Background(), multi)
		if err != nil || !locked {
			t.Fatalf("hold the multi-library title: locked=%v err=%v", locked, err)
		}
		defer release()
		fence, ctx := newFence()
		defer fence.close()
		if err := fence.enter(ctx, single); err != nil {
			t.Fatalf("enter single-library title: %v", err)
		}
		if err := fence.enter(ctx, multi); !errors.Is(err, errLocalSidecarBusy) {
			t.Fatalf("enter a taken multi-library title after the move = %v, want errLocalSidecarBusy", err)
		}
	})
}

// The backdrops after the primary are the winning library's list, whole.
func selectionExtrasFollowWinner(t *testing.T) {
	f := newSelectionFixture(t)
	a1, a2 := artworkCandidate(0, f.a.file("Film (2020)-fanart.jpg")), artworkCandidate(3, f.a.file("extrafanart/1.jpg"))
	b1, b2 := artworkCandidate(1, f.b.file("fanart.jpg")), artworkCandidate(3, f.b.file("extrafanart/1.jpg"))
	f.seed(f.id, models.MediaItem{BackdropPath: cachedPath(f.id, "backdrop"), BackdropSourcePath: b1.Source}, f.a, f.b)
	if _, err := f.backdrops.Replace(context.Background(), f.id, []models.ItemBackdrop{{SourcePath: b2.Source}}); err != nil {
		t.Fatal(err)
	}
	f.storeObservation(f.id, f.b, LocalArtworkView{ArtworkSlotBackdrop: knownSlot(b1, b2)})
	f.a.src.set(LocalArtworkView{ArtworkSlotBackdrop: knownSlot(a1, a2)})

	if err := f.write(f.a, f.id, ModeManualRefresh); err != nil {
		t.Fatalf("write in library A: %v", err)
	}
	f.assertSource(f.item(f.id), ArtworkSlotBackdrop, a1, "A's list wins")
	if got := f.extraBackdrops(f.id); !slices.Equal(got, []string{a2.Origin}) {
		t.Errorf("extra backdrops = %v, want only A's %q and none of B's", got, a2.Origin)
	}
}

// Where the selector planned the write, no stored local source is held by a
// probe of its folder: library B's files are not mounted here, so a probe could
// not tell that B no longer offers them, but B's stored observation says so, and
// the provider's image takes the slots from it.
func selectionProviderImageWithoutProbe(t *testing.T) {
	f := newSelectionFixture(t)
	bPoster, bFanart, bExtra := artworkCandidate(0, f.b.file("poster.jpg")), artworkCandidate(0, f.b.file("fanart.jpg")), artworkCandidate(3, f.b.file("extrafanart/1.jpg"))
	f.seed(f.id, models.MediaItem{
		PosterPath: cachedPath(f.id, "poster"), PosterSourcePath: bPoster.Source,
		BackdropPath: cachedPath(f.id, "backdrop"), BackdropSourcePath: bFanart.Source,
	}, f.a, f.b)
	if _, err := f.backdrops.Replace(context.Background(), f.id, []models.ItemBackdrop{{SourcePath: bExtra.Source}}); err != nil {
		t.Fatal(err)
	}
	empty := LocalArtworkView{ArtworkSlotPoster: knownSlot(), ArtworkSlotBackdrop: knownSlot()}
	f.storeObservation(f.id, f.b, empty)
	f.a.src.set(empty)

	const remotePoster, remoteBackdrop = "https://image.example/poster.jpg", "https://image.example/backdrop.jpg"
	remote := []RemoteImage{
		{ProviderID: "tmdb", Type: ImagePoster, URL: remotePoster},
		{ProviderID: "tmdb", Type: ImageBackdrop, URL: remoteBackdrop},
	}
	ctx := withLocalArtworkSearched(withLocalItemArtworkView(context.Background(), f.a.id, f.a.src, ImageRequest{}), localArtworkItem)
	_, err := f.service.mergeAndPersist(ctx,
		ProcessRequest{ContentID: f.id, Mode: ModeManualRefresh, Language: "en", FolderID: strconv.Itoa(f.a.id)},
		&MetadataResult{HasMetadata: true, Title: "Film", ProviderIDs: map[string]string{"tmdb": strings.TrimPrefix(f.id, "movie-tmdb-")}},
		remote, nil, nil, "movie")
	if err != nil {
		t.Fatalf("write in library A: %v", err)
	}
	item := f.item(f.id)
	if item.PosterSourcePath != remotePoster {
		t.Errorf("poster source = %q, want the provider's image %q: B no longer offers its poster", item.PosterSourcePath, remotePoster)
	}
	if item.BackdropSourcePath != remoteBackdrop {
		t.Errorf("backdrop source = %q, want the provider's image %q: B no longer offers its backdrop", item.BackdropSourcePath, remoteBackdrop)
	}
	if got := f.extraBackdrops(f.id); len(got) != 0 {
		t.Errorf("extra backdrops = %v, want none: B no longer offers them", got)
	}
}

// A manual refresh whose corrected NFO moves a title two libraries hold to
// another match drops the previous match's provider artwork where the new
// match has none: the selector keeps a slot nothing replaces, and what it keeps
// starts from the stored art without that artwork. The art library B's files
// own, which B has no view of here, stays. (An Identify reads no local files,
// so it takes no fence and runs no selector.)
func selectionCorrectionDropsPreviousArt(t *testing.T) {
	f := newSelectionFixture(t)
	bFanart := artworkCandidate(1, f.b.file("fanart.jpg"))
	f.seed(f.id, models.MediaItem{
		PosterPath: cachedPath(f.id, "poster"), PosterSourcePath: "https://image.example/previous/poster.jpg",
		BannerPath: cachedPath(f.id, "banner"), BannerSourcePath: "https://image.example/previous/banner.jpg",
		BackdropPath: cachedPath(f.id, "backdrop"), BackdropSourcePath: bFanart.Source,
	}, f.a, f.b)
	f.a.src.set(LocalArtworkView{ArtworkSlotPoster: knownSlot(), ArtworkSlotBanner: knownSlot()})

	ctx := withLocalItemArtworkView(context.Background(), f.a.id, f.a.src, ImageRequest{})
	result, err := f.service.mergeAndPersist(ctx,
		ProcessRequest{ContentID: f.id, Mode: ModeManualRefresh, Language: "en", FolderID: strconv.Itoa(f.a.id), identityCorrection: true},
		&MetadataResult{HasMetadata: true, Title: "Film", ProviderIDs: map[string]string{"tmdb": strconv.FormatInt(900_000_000+f.nonce, 10)}},
		f.a.src.images(), nil, nil, "movie")
	if err != nil {
		t.Fatalf("corrected refresh in library A: %v", err)
	}
	// The correction moves the title to its new match's ID.
	f.seeded = append(f.seeded, result.ContentID)
	item := f.item(result.ContentID)
	if item.PosterPath != "" || item.PosterSourcePath != "" {
		t.Errorf("poster = %q from %q, want none: the previous match's image", item.PosterPath, item.PosterSourcePath)
	}
	if item.BannerPath != "" || item.BannerSourcePath != "" {
		t.Errorf("banner = %q from %q, want none: the previous match's image", item.BannerPath, item.BannerSourcePath)
	}
	f.assertSource(item, ArtworkSlotBackdrop, bFanart, "B owns it and has no view")
}

func TestFieldsOnlyWriteAfterExtraConversionDB(t *testing.T) {
	for _, mode := range []string{"bulk enrichment", "local reapply"} {
		t.Run(mode, func(t *testing.T) {
			f := newSelectionFixture(t)
			ctx := context.Background()
			f.seed(f.id, models.MediaItem{}, f.a)

			// The provider-ID read follows the item read. Finish converting
			// its last file to a trailer in between, on another connection.
			config := f.pool.Config()
			converted := false
			config.PrepareConn = func(ctx context.Context, _ *pgx.Conn) (bool, error) {
				if converted {
					return true, nil
				}
				err := pgx.BeginFunc(ctx, f.pool, func(tx pgx.Tx) error {
					_, err := catalog.NewLibraryItemRepository(f.pool).ReconcileConvertedFileTx(ctx, tx, f.a.id, f.id, "")
					return err
				})
				converted = err == nil
				return converted, err
			}
			providers, err := pgxpool.NewWithConfig(ctx, config)
			if err != nil {
				t.Fatal(err)
			}
			defer providers.Close()
			f.service.providerIDRepo = catalog.NewProviderIDRepository(providers)
			req := ProcessRequest{ContentID: f.id, FolderID: strconv.Itoa(f.a.id), Mode: ModeScheduledRefresh,
				Language: "en", enrichmentOnly: mode == "bulk enrichment", localReapply: mode == "local reapply"}
			_, err = f.service.mergeAndPersist(ctx, req, &MetadataResult{HasMetadata: true, Title: "Film"}, nil, nil, nil, "movie")
			if !converted || !errors.Is(err, catalog.ErrItemNotFound) {
				t.Errorf("converted = %v, write error = %v, want missing item", converted, err)
			}
			if _, err := f.items.GetByID(ctx, f.id); !errors.Is(err, catalog.ErrItemNotFound) {
				t.Fatalf("former movie after conversion: %v, want missing item", err)
			}
		})
	}
}

// A title held by several libraries picks each artwork slot's image from what
// every library offers, so a write in one library never changes art another
// library owns and cannot be heard from, whatever order the libraries write in.
func TestLocalArtworkSelectionItemDB(t *testing.T) {
	t.Run("correction_drops_previous_art", selectionCorrectionDropsPreviousArt)
	t.Run("unknown_owner_kept", selectionUnknownOwnerKept)
	t.Run("conflicting_library_left_out", selectionConflictingLibraryLeftOut)
	t.Run("trace_order_independent", selectionTraceOrderIndependent)
	t.Run("unreadable_kept", selectionUnreadableKept)
	t.Run("busy_no_lost_edit", selectionBusyNoLostEdit)
	t.Run("read_before_lock", selectionReadBeforeLock)
	t.Run("join_race", selectionJoinRace)
	t.Run("conflict_rebind", selectionConflictRebind)
	t.Run("extras_follow_winner", selectionExtrasFollowWinner)
	t.Run("provider_image_without_probe", selectionProviderImageWithoutProbe)
	t.Run("season_localization_follows_selector", selectionSeasonLocalization)
	t.Run("batch_rotates", selectionBatchRotates)
	t.Run("conflict_marker_stops_reconcile", selectionConflictMarkerStopsReconcile)
	t.Run("departed_with_survivors", selectionDepartedWithSurvivors)
}
