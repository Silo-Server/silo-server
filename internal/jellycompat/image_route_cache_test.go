package jellycompat

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// The tests in this file drive HandleItemImage over fake repositories, a fake
// expiring resolver, a fake artwork store and a fixed clock, in each delivery
// mode. An object's bytes are its store key, so a response body names the image
// the route chose.

var routeTestNow = time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)

// routeAuthVary is the Vary value every image route response carries.
const routeAuthVary = "Authorization, X-Emby-Authorization, X-Emby-Token, X-Mediabrowser-Token"

// routeCacheMonth is the header of art any cache may keep.
const routeCacheMonth = "public, max-age=2592000, immutable"

const routeNoCache = "private, no-cache"

func hex64(digit string) string { return strings.Repeat(digit, 64) }

// catalogKey is a catalog image key whose revision is digit repeated 64 times.
func catalogKey(imageType, variant, digit string) string {
	return "tmdb/movie/603/" + imageType + "/" + variant + "." + hex64(digit) + ".webp"
}

// routeMode is one delivery mode of an install: where the links lead decides
// whether the route streams or redirects.
type routeMode struct {
	name   string
	stream bool
}

var routeModes = []routeMode{
	{"local", true},
	{"token", true},
	{"sigv4", false},
	{"public", false},
}

func (m routeMode) vary() string {
	if m.stream {
		return routeAuthVary
	}
	return routeAuthVary + ", User-Agent"
}

// fakeExpiringResolver issues one link per stored key, as the artwork resolver
// does, with the expiry the test sets. The catalog asks it for a rung of an
// image (a key such as .../w300.{revision}.webp); the fake answers with the
// original's key, so a test names the image by the path the catalog stores.
// inexact and noURL are keyed by that stored path.
type fakeExpiringResolver struct {
	linkExpires time.Time
	inexact     map[string]bool
	noURL       map[string]bool
}

func (r *fakeExpiringResolver) resolve(key, stored string) catalog.ResolvedImageURL {
	if r.noURL[stored] {
		return catalog.ResolvedImageURL{}
	}
	return catalog.ResolvedImageURL{
		URL: "https://s3.example/" + key, Key: key, Exact: !r.inexact[stored], LinkExpiresAt: r.linkExpires,
	}
}

// resolveCatalogPath answers a request for a rung of a stored catalog image.
func (r *fakeExpiringResolver) resolveCatalogPath(path string) catalog.ResolvedImageURL {
	stored := artworkkey.OriginalOf(path)
	return r.resolve(stored, stored)
}

func (r *fakeExpiringResolver) ResolveImageURL(_ context.Context, path, _ string) string {
	return r.resolveCatalogPath(path).URL
}

func (r *fakeExpiringResolver) ResolveImageURLs(_ context.Context, paths []string, _ string) map[string]string {
	out := make(map[string]string, len(paths))
	for _, path := range paths {
		out[path] = r.resolveCatalogPath(path).URL
	}
	return out
}

func (r *fakeExpiringResolver) ResolveImageURLWithExpiry(_ context.Context, path, _ string) catalog.ResolvedImageURL {
	return r.resolveCatalogPath(path)
}

func (r *fakeExpiringResolver) ResolveImageURLsWithExpiry(_ context.Context, paths []string, _ string) map[string]catalog.ResolvedImageURL {
	out := make(map[string]catalog.ResolvedImageURL, len(paths))
	for _, path := range paths {
		out[path] = r.resolveCatalogPath(path)
	}
	return out
}

// ResolveLibraryArtwork answers a library or collection key as it is, since
// those routes name the exact object.
func (r *fakeExpiringResolver) ResolveLibraryArtwork(_ context.Context, key string) catalog.ResolvedImageURL {
	return r.resolve(key, key)
}

// fakeSlotSource is the localized-slot source: it returns the paths and error
// it is given and counts the times it is asked.
type fakeSlotSource struct {
	paths []catalog.SlotPath
	err   error
	asked int
}

func (s *fakeSlotSource) LocalizedSlotPaths(context.Context, catalog.LocalizedSlotBase, []catalog.ImageSlot) ([]catalog.SlotPath, error) {
	s.asked++
	return s.paths, s.err
}

type fakeRouteSeasonRepo struct{ season *models.Season }

func (r fakeRouteSeasonRepo) GetArtworkByID(_ context.Context, id string) (*models.Season, error) {
	if r.season != nil && r.season.ContentID == id {
		return r.season, nil
	}
	return nil, catalog.ErrSeasonNotFound
}

type fakeRouteExtraRepo struct{ extra *models.MediaExtra }

func (r fakeRouteExtraRepo) GetArtworkByID(_ context.Context, id string) (*models.MediaExtra, error) {
	if r.extra != nil && r.extra.ContentID == id {
		return r.extra, nil
	}
	return nil, catalog.ErrExtraNotFound
}

// routeFixture is an image handler with every collaborator a test inspects.
type routeFixture struct {
	h        *ImagesHandler
	resolver *fakeExpiringResolver
	store    *fakeImageStore
	repair   *fakeImageRepairer
	slots    *fakeSlotSource
}

func newRouteFixture(stream bool) *routeFixture {
	f := &routeFixture{
		resolver: &fakeExpiringResolver{linkExpires: routeTestNow.Add(2 * time.Hour)},
		store:    &fakeImageStore{etag: `"stored"`},
		repair:   &fakeImageRepairer{},
		slots:    &fakeSlotSource{},
	}
	detailSvc := &catalog.DetailService{}
	detailSvc.SetImageResolver(f.resolver)
	f.h = &ImagesHandler{
		codec:          NewResourceIDCodec(),
		imageTags:      newImageTagSigner("route-secret"),
		detailSvc:      detailSvc,
		libraryArtwork: f.resolver,
		artworkStore:   f.store,
		streamStored:   stream,
		artworkRepair:  f.repair,
		localizedSlots: f.slots,
		now:            func() time.Time { return routeTestNow },
	}
	return f
}

// withItem serves item as the catalog's movie or series and returns its route ID.
func (f *routeFixture) withItem(item *models.MediaItem) string {
	f.h.itemRepo = fakeImageItemRepo{item: item}
	return f.h.codec.EncodeStringID(EncodedIDItem, item.ContentID)
}

func (f *routeFixture) itemRoute(contentID string) string {
	return f.h.codec.EncodeStringID(EncodedIDItem, contentID)
}

// tag is the tag a list response carries for the image at path.
func (f *routeFixture) tag(contentID, imageType, path string) string {
	return itemImageTag(f.h.imageTags, contentID, imageType, path)
}

type routeRequest struct {
	method    string
	routeID   string
	imageType string
	index     string
	query     string
	session   *Session
	userAgent string
}

func (f *routeFixture) do(rq routeRequest) *httptest.ResponseRecorder {
	method := rq.method
	if method == "" {
		method = http.MethodGet
	}
	target := "/Items/" + rq.routeID + "/Images/" + rq.imageType
	if rq.index != "" {
		target += "/" + rq.index
	}
	if rq.query != "" {
		target += "?" + rq.query
	}
	req := httptest.NewRequest(method, target, nil)
	if rq.session != nil {
		req = req.WithContext(context.WithValue(req.Context(), compatSessionKey, rq.session))
	}
	if rq.userAgent != "" {
		req.Header.Set("User-Agent", rq.userAgent)
	}
	routeCtx := chi.NewRouteContext()
	routeCtx.URLParams.Add("id", rq.routeID)
	routeCtx.URLParams.Add("imageType", rq.imageType)
	if rq.index != "" {
		routeCtx.URLParams.Add("index", rq.index)
	}
	req = req.WithContext(context.WithValue(req.Context(), chi.RouteCtxKey, routeCtx))
	rec := httptest.NewRecorder()
	f.h.HandleItemImage(rec, req)
	return rec
}

func tagQuery(tag string) string {
	if tag == "" {
		return ""
	}
	return "tag=" + tag
}

// expectResponse checks the status, Cache-Control and body of one response. An
// empty wantBody skips the body check.
func expectResponse(t *testing.T, rec *httptest.ResponseRecorder, wantStatus int, wantCacheControl, wantBody string) {
	t.Helper()
	if rec.Code != wantStatus {
		t.Fatalf("status = %d, want %d; body = %q", rec.Code, wantStatus, rec.Body.String())
	}
	if got := rec.Header().Get("Cache-Control"); got != wantCacheControl {
		t.Errorf("Cache-Control = %q, want %q", got, wantCacheControl)
	}
	if wantBody != "" && rec.Body.String() != wantBody {
		t.Errorf("body = %q, want %q", rec.Body.String(), wantBody)
	}
}

//nolint:funlen // one test of the Cache-Control cases over item, season, library and BoxSet art
func TestImageRouteExactness(t *testing.T) {
	poster := catalogKey("poster", "original", "a")
	backdrop := catalogKey("backdrop", "original", "b")
	const legacyPoster = "legacy/movie-1/poster.webp"
	const outsideClass = "local/movies/movie-1/aa/poster/original.r1.webp"
	const providerURL = "https://image.example/poster.jpg"
	session := &Session{Token: "token-1"}

	movie := func(posterPath, backdropPath string) *models.MediaItem {
		return &models.MediaItem{ContentID: "movie-1", Type: "movie", PosterPath: posterPath, BackdropPath: backdropPath}
	}

	t.Run("item art", func(t *testing.T) {
		for _, tc := range []struct {
			name       string
			item       *models.MediaItem
			imageType  string
			tagType    string // the type the tag was minted for; imageType when empty
			tagPath    string // the path the tag names; "" for no tag
			tagSuffix  string
			flipTag    bool
			session    *Session
			inexact    string
			wantStatus int
			wantCC     string
			wantBody   string
		}{
			{name: "tag match", item: movie(poster, backdrop), imageType: "Primary", tagPath: poster, wantCC: routeCacheMonth, wantBody: poster},
			{name: "tag match with a session", item: movie(poster, backdrop), imageType: "Primary", tagPath: poster, session: session,
				wantCC: "private, max-age=2592000, immutable", wantBody: poster},
			{name: "tag mismatch", item: movie(poster, backdrop), imageType: "Primary", tagPath: poster, flipTag: true, wantCC: routeNoCache, wantBody: poster},
			{name: "no tag", item: movie(poster, backdrop), imageType: "Primary", wantCC: routeNoCache, wantBody: poster},
			{name: "proxy suffix names the same image", item: movie(poster, backdrop), imageType: "Primary", tagPath: poster,
				tagSuffix: compatImageProxyTagSuffix, wantCC: routeCacheMonth, wantBody: poster},
			{name: "a Primary tag on the Backdrop route", item: movie(poster, backdrop), imageType: "Backdrop", tagType: "Primary", tagPath: poster,
				wantCC: routeNoCache, wantBody: backdrop},
			{name: "Primary that fell back to the backdrop", item: movie("", backdrop), imageType: "Primary", tagPath: backdrop,
				wantCC: routeCacheMonth, wantBody: backdrop},
			{name: "a rung reached by fallback is not exact", item: movie(poster, backdrop), imageType: "Primary", tagPath: poster, inexact: poster,
				wantCC: routeNoCache, wantBody: poster},
			{name: "legacy key", item: movie(legacyPoster, backdrop), imageType: "Primary", tagPath: legacyPoster,
				wantCC: routeNoCache, wantBody: legacyPoster},
			{name: "immutable key outside the catalog class", item: movie(outsideClass, backdrop), imageType: "Primary", tagPath: outsideClass,
				wantCC: "private, max-age=7200, immutable", wantBody: outsideClass},
			{name: "provider URL", item: movie(providerURL, backdrop), imageType: "Primary", tagPath: providerURL,
				wantStatus: http.StatusFound, wantCC: compatImageRouteCacheControl},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newRouteFixture(true)
				f.resolver.inexact = map[string]bool{tc.inexact: tc.inexact != ""}
				routeID := f.withItem(tc.item)
				tag := ""
				if tc.tagPath != "" {
					tagType := tc.tagType
					if tagType == "" {
						tagType = tc.imageType
					}
					tag = f.tag(tc.item.ContentID, tagType, tc.tagPath)
					if tc.flipTag {
						tag = flipLastHexDigit(tag)
					}
					tag += tc.tagSuffix
				}
				rec := f.do(routeRequest{routeID: routeID, imageType: tc.imageType, query: tagQuery(tag), session: tc.session})
				wantStatus := tc.wantStatus
				if wantStatus == 0 {
					wantStatus = http.StatusOK
				}
				expectResponse(t, rec, wantStatus, tc.wantCC, tc.wantBody)
			})
		}
	})

	t.Run("season art", func(t *testing.T) {
		const seasonBackdrop = "tmdb/tv/1/season/1/backdrop/original." + "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc" + ".webp"
		seriesBackdrop := catalogKey("backdrop", "original", "d")
		seriesPoster := catalogKey("poster", "original", "e")
		series := &models.MediaItem{ContentID: "series-1", Type: "series", PosterPath: seriesPoster, BackdropPath: seriesBackdrop}
		newSeason := func(own string) (*routeFixture, string) {
			f := newRouteFixture(true)
			f.h.itemRepo = fakeImageItemRepo{item: series}
			f.h.seasonRepo = fakeRouteSeasonRepo{season: &models.Season{ContentID: "season-1", SeriesID: "series-1", BackdropPath: own}}
			routeID := f.itemRoute("season-1")
			return f, routeID
		}

		f, routeID := newSeason(seasonBackdrop)
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Thumb"}), http.StatusOK, routeNoCache, seasonBackdrop)

		f, routeID = newSeason("")
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Thumb"}), http.StatusOK, routeNoCache, seriesBackdrop)

		// The index of a season's Backdrop is ignored, so Backdrop/2 serves the
		// image of Backdrop/0, but a tag minted for Backdrop/0 does not name it.
		f, routeID = newSeason(seasonBackdrop)
		zeroTag := f.tag("season-1", "Backdrop", seasonBackdrop)
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Backdrop", index: "2", query: tagQuery(zeroTag)}),
			http.StatusOK, routeNoCache, seasonBackdrop)
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Backdrop", index: "0", query: tagQuery(zeroTag)}),
			http.StatusOK, routeCacheMonth, seasonBackdrop)
	})

	t.Run("library posters", func(t *testing.T) {
		versioned := "library-posters/7/poster/original." + hex64("c") + ".webp"
		const legacy = "library-posters/7.webp"
		for _, tc := range []struct {
			name, poster, wantCC string
		}{
			{"versioned poster with its verified tag", versioned, routeCacheMonth},
			{"legacy poster with its verified tag", legacy, routeNoCache},
		} {
			t.Run(tc.name, func(t *testing.T) {
				f := newRouteFixture(true)
				f.h.folderRepo = fakeImageFolderRepo{folder: &models.MediaFolder{ID: 7, PosterPath: tc.poster}}
				routeID := f.h.codec.EncodeIntID(EncodedIDLibrary, 7)
				tag := f.h.imageTags.Tag(imageTagSeed(routeID, "Primary", tc.poster))
				expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(tag)}), http.StatusOK, tc.wantCC, tc.poster)
			})
		}
	})

	t.Run("BoxSet art", func(t *testing.T) {
		posterUpload := "collection-images/box-1/poster/original." + hex64("a") + ".webp"
		backdropUpload := "collection-images/box-1/backdrop/original." + hex64("b") + ".webp"
		const legacyUpload = "collection-images/box-2/poster/original.1.webp"
		newBoxSet := func(id, poster, backdrop string) (*routeFixture, *models.LibraryCollection, string) {
			f := newRouteFixture(true)
			collection := &models.LibraryCollection{ID: id, LibraryID: 1, Title: "Box", Visibility: "visible", PosterURL: poster, BackdropURL: backdrop}
			f.h.collections = &fakeCollectionSource{collections: []*models.LibraryCollection{collection}}
			f.h.content = &librariesContentService{libraries: []upstreamUserLibrary{{ID: 1, Name: "Movies", Type: "movies"}}}
			return f, collection, f.h.codec.EncodeStringID(EncodedIDCollection, id)
		}
		boxTag := func(f *routeFixture, routeID, imageType string, collection *models.LibraryCollection) string {
			seed, _ := collectionImageTagSeed(routeID, imageType, collection)
			return f.h.imageTags.Tag(seed)
		}

		f, collection, routeID := newBoxSet("box-1", posterUpload, backdropUpload)
		posterTag := boxTag(f, routeID, "Primary", collection)
		backdropTag := boxTag(f, routeID, "Backdrop", collection)

		// A card with no size takes the small poster rung.
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(posterTag)}),
			http.StatusOK, routeCacheMonth, artworkkey.Variant(posterUpload, "w300"))
		// A backdrop with no size takes the original: no rendition reaches 80% of
		// the medium backdrop rung.
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Backdrop", query: tagQuery(backdropTag)}),
			http.StatusOK, routeCacheMonth, backdropUpload)
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(posterTag) + "&MaxWidth=1000"}),
			http.StatusOK, routeCacheMonth, posterUpload)
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(posterTag) + "&MaxWidth=400"}),
			http.StatusOK, routeCacheMonth, artworkkey.Variant(posterUpload, "w500"))
		// A request a session authorizes, with no tag, is not exact.
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Primary", session: collectionsTestSession()}),
			http.StatusOK, routeNoCache, artworkkey.Variant(posterUpload, "w300"))

		// A key with no renditions is served as stored.
		f, collection, routeID = newBoxSet("box-2", legacyUpload, "")
		legacyTag := boxTag(f, routeID, "Primary", collection)
		rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(legacyTag)})
		if rec.Code != http.StatusOK || rec.Body.String() != legacyUpload {
			t.Errorf("unrecognized key: status = %d, body = %q, want 200 and %q", rec.Code, rec.Body.String(), legacyUpload)
		}
	})
}

func TestImageRouteLocalizedCandidates(t *testing.T) {
	base := catalogKey("poster", "original", "a")
	french := catalogKey("poster", "original", "f")
	seriesBackdrop := catalogKey("backdrop", "original", "d")
	frenchSeriesBackdrop := catalogKey("backdrop", "original", "e")
	extraBackdrop := catalogKey("backdrop", "original", "9")
	still := catalogKey("still", "original", "c")
	frenchPoster := []catalog.SlotPath{{Path: french, Slot: catalog.ImageSlot{Owner: catalog.SlotSelf, Field: catalog.SlotPoster}}}
	movie := &models.MediaItem{ContentID: "movie-1", Type: "movie", PosterPath: base}

	t.Run("a French tag selects the French image", func(t *testing.T) {
		f := newRouteFixture(true)
		f.slots.paths = frenchPoster
		routeID := f.withItem(movie)
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(f.tag("movie-1", "Primary", french))}),
			http.StatusOK, routeCacheMonth, french)
	})

	t.Run("the base tag selects the base image without asking the source", func(t *testing.T) {
		f := newRouteFixture(true)
		f.slots.paths = frenchPoster
		routeID := f.withItem(movie)
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(f.tag("movie-1", "Primary", base))}),
			http.StatusOK, routeCacheMonth, base)
		if f.slots.asked != 0 {
			t.Errorf("source asked %d times, want 0", f.slots.asked)
		}
	})

	t.Run("a French tag the source no longer returns gets the base image", func(t *testing.T) {
		f := newRouteFixture(true)
		routeID := f.withItem(movie)
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(f.tag("movie-1", "Primary", french))}),
			http.StatusOK, routeNoCache, base)
		if f.slots.asked != 1 {
			t.Errorf("source asked %d times, want 1", f.slots.asked)
		}
	})

	t.Run("a season backdrop tag over the localized series backdrop", func(t *testing.T) {
		f := newRouteFixture(true)
		f.h.itemRepo = fakeImageItemRepo{item: &models.MediaItem{ContentID: "series-1", Type: "series", BackdropPath: seriesBackdrop}}
		f.h.seasonRepo = fakeRouteSeasonRepo{season: &models.Season{ContentID: "season-1", SeriesID: "series-1"}}
		f.slots.paths = []catalog.SlotPath{{Path: frenchSeriesBackdrop, Slot: catalog.ImageSlot{Owner: catalog.SlotSelfThenParent, Field: catalog.SlotBackdrop}}}
		expectResponse(t, f.do(routeRequest{
			routeID: f.itemRoute("season-1"), imageType: "Backdrop",
			query: tagQuery(f.tag("season-1", "Backdrop", frenchSeriesBackdrop)),
		}), http.StatusOK, routeCacheMonth, frenchSeriesBackdrop)
	})

	t.Run("a French candidate with no link gets the base image", func(t *testing.T) {
		f := newRouteFixture(true)
		f.slots.paths = frenchPoster
		f.resolver.noURL = map[string]bool{french: true}
		routeID := f.withItem(movie)
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(f.tag("movie-1", "Primary", french))}),
			http.StatusOK, routeNoCache, base)
	})

	t.Run("a Backdrop/1 tag never selects backdrop 0", func(t *testing.T) {
		f := newRouteFixture(true)
		item := &models.MediaItem{ContentID: "movie-1", Type: "movie", PosterPath: base, BackdropPath: seriesBackdrop}
		routeID := f.withItem(item)
		f.h.backdrops = fakeExtraBackdrops{"movie-1": {extraBackdrop}}
		zero := f.tag("movie-1", "Backdrop", seriesBackdrop)
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Backdrop", index: "1", query: tagQuery(zero)}),
			http.StatusOK, routeNoCache, extraBackdrop)
		if f.slots.asked != 0 {
			t.Errorf("source asked %d times, want 0", f.slots.asked)
		}
	})

	t.Run("an extra's mismatched tag does not ask the source", func(t *testing.T) {
		f := newRouteFixture(true)
		f.h.itemRepo = fakeImageItemRepo{item: movie}
		f.h.extraRepo = fakeRouteExtraRepo{extra: &models.MediaExtra{ContentID: "extra-1", ParentID: "movie-1", StillPath: still}}
		f.slots.paths = frenchPoster
		expectResponse(t, f.do(routeRequest{routeID: f.itemRoute("extra-1"), imageType: "Primary", query: tagQuery(f.tag("extra-1", "Primary", french))}),
			http.StatusOK, routeNoCache, still)
		if f.slots.asked != 0 {
			t.Errorf("source asked %d times, want 0", f.slots.asked)
		}
	})

	t.Run("a source error answers 503", func(t *testing.T) {
		f := newRouteFixture(true)
		f.slots.err = errors.New("localization read failed")
		routeID := f.withItem(movie)
		rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(f.tag("movie-1", "Primary", french))})
		if rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503; body = %q", rec.Code, rec.Body.String())
		}
	})
}

// The list publishes a localized image's tag whether or not the base chain
// shows anything, so the route resolves the tag the same way.
func TestImageRouteLocalizedCandidatesWithoutBase(t *testing.T) {
	french := catalogKey("poster", "original", "f")
	frenchPoster := []catalog.SlotPath{{Path: french, Slot: catalog.ImageSlot{Owner: catalog.SlotSelf, Field: catalog.SlotPoster}}}
	noPoster := &models.MediaItem{ContentID: "movie-1", Type: "movie"}

	t.Run("a French tag selects the French image when the base chain shows none", func(t *testing.T) {
		f := newRouteFixture(true)
		f.slots.paths = frenchPoster
		routeID := f.withItem(noPoster)
		expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(f.tag("movie-1", "Primary", french))}),
			http.StatusOK, routeCacheMonth, french)
	})

	t.Run("a tag no candidate names stays a 404 when the base chain shows none", func(t *testing.T) {
		f := newRouteFixture(true)
		f.slots.paths = frenchPoster
		routeID := f.withItem(noPoster)
		other := catalogKey("poster", "original", "1")
		rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(f.tag("movie-1", "Primary", other))})
		if rec.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404; body = %q", rec.Code, rec.Body.String())
		}
		if f.slots.asked != 1 {
			t.Errorf("source asked %d times, want 1", f.slots.asked)
		}
	})

	t.Run("an untagged request with no base image does not ask the source", func(t *testing.T) {
		f := newRouteFixture(true)
		f.slots.paths = frenchPoster
		routeID := f.withItem(noPoster)
		if rec := f.do(routeRequest{routeID: routeID, imageType: "Primary"}); rec.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rec.Code)
		}
		if f.slots.asked != 0 {
			t.Errorf("source asked %d times, want 0", f.slots.asked)
		}
	})
}

func TestLibraryImageUnavailablePathsDB(t *testing.T) {
	// Shadow both tables on this pool only. Folder rows are readable, but
	// any query for their storage paths fails, even for an empty library.
	cfg := newCompatTestPool(t).Config()
	cfg.AfterConnect = func(ctx context.Context, conn *pgx.Conn) error {
		_, err := conn.Exec(ctx, `
			CREATE TEMP TABLE media_folders (LIKE public.media_folders INCLUDING DEFAULTS);
			CREATE TEMP TABLE media_folder_paths ();
			INSERT INTO media_folders (id, type, name, poster_path)
			VALUES (7, 'movies', 'Movies', 'poster.jpg'), (8, 'movies', 'Empty', '')`)
		return err
	}
	pool, err := pgxpool.NewWithConfig(t.Context(), cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	f := newRouteFixture(true)
	f.h.folderRepo = catalog.NewFolderRepository(pool)
	for _, id := range []int64{7, 8, 9} {
		routeID := f.h.codec.EncodeIntID(EncodedIDLibrary, id)
		rec := f.do(routeRequest{routeID: routeID, imageType: "Primary"})
		if rec.Code != http.StatusNotFound {
			t.Errorf("anonymous request for library %d: status %d, want 404", id, rec.Code)
		}
	}
	routeID := f.h.codec.EncodeIntID(EncodedIDLibrary, 7)
	tag := f.h.imageTags.Tag(imageTagSeed(routeID, "Primary", "poster.jpg"))
	rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(tag)})
	if rec.Code != http.StatusOK || rec.Body.String() != "poster.jpg" {
		t.Errorf("verified tag: status %d, body %q", rec.Code, rec.Body.String())
	}
	for _, tc := range []struct {
		allowed []int
		want    int
	}{
		{[]int{8}, http.StatusNotFound},
		{[]int{}, http.StatusNotFound},
		{[]int{7}, http.StatusOK},
		{nil, http.StatusOK},
	} {
		f.h.content = &directContentService{
			folderRepo: catalog.NewFolderRepository(pool),
			accessFilter: func(context.Context, int, string) catalog.AccessFilter {
				return catalog.AccessFilter{AllowedLibraryIDs: tc.allowed}
			},
		}
		rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", session: collectionsTestSession()})
		if rec.Code != tc.want {
			t.Errorf("allowlist %#v: status %d, want %d", tc.allowed, rec.Code, tc.want)
		}
	}
}

func TestLibraryImageFolderLookup(t *testing.T) {
	for _, tc := range []struct {
		name string
		repo fakeImageFolderRepo
		want int
	}{
		{"read timeout", fakeImageFolderRepo{err: context.DeadlineExceeded}, http.StatusInternalServerError},
		{"missing library", fakeImageFolderRepo{}, http.StatusNotFound},
		{"no poster", fakeImageFolderRepo{folder: &models.MediaFolder{ID: 7}}, http.StatusNotFound},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouteFixture(true)
			f.h.folderRepo = tc.repo
			routeID := f.h.codec.EncodeIntID(EncodedIDLibrary, 7)
			rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", session: collectionsTestSession()})
			if rec.Code != tc.want {
				t.Errorf("status = %d, want %d", rec.Code, tc.want)
			}
		})
	}
}

func TestLibraryImageStaleTag(t *testing.T) {
	poster := "library-posters/7/poster/original." + hex64("c") + ".webp"
	newLibrary := func() (*routeFixture, string, string) {
		f := newRouteFixture(true)
		f.h.folderRepo = fakeImageFolderRepo{folder: &models.MediaFolder{ID: 7, PosterPath: poster}}
		f.h.content = &librariesContentService{libraries: []upstreamUserLibrary{{ID: 7, Name: "Movies", Type: "movies"}}}
		routeID := f.h.codec.EncodeIntID(EncodedIDLibrary, 7)
		tag := f.h.imageTags.Tag(imageTagSeed(routeID, "Primary", poster))
		return f, routeID, tag
	}

	f, routeID, tag := newLibrary()
	stale := flipLastHexDigit(tag)
	expectResponse(t, f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(stale), session: collectionsTestSession()}),
		http.StatusOK, routeNoCache, poster)

	if rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(stale)}); rec.Code != http.StatusNotFound {
		t.Errorf("a stale tag with no session: status = %d, want 404", rec.Code)
	}
	if rec := f.do(routeRequest{routeID: routeID, imageType: "Primary"}); rec.Code != http.StatusNotFound {
		t.Errorf("no tag and no session: status = %d, want 404", rec.Code)
	}

	// A session that does not see the library gets nothing for a stale tag.
	f.h.content = &librariesContentService{libraries: []upstreamUserLibrary{{ID: 8, Name: "Other", Type: "movies"}}}
	if rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(stale), session: collectionsTestSession()}); rec.Code != http.StatusNotFound {
		t.Errorf("a stale tag, library not visible: status = %d, want 404", rec.Code)
	}
}

func TestImageRouteRedirectFreshness(t *testing.T) {
	poster := catalogKey("poster", "original", "a")
	movie := &models.MediaItem{ContentID: "movie-1", Type: "movie", PosterPath: poster}

	for _, tc := range []struct {
		name        string
		linkExpires time.Time
		mismatch    bool
		wantCC      string
	}{
		{"remaining life unknown", time.Time{}, false, compatImageRouteCacheControl},
		{"expired", routeTestNow.Add(-time.Minute), false, compatImageRouteCacheControl},
		{"1500 ms left", routeTestNow.Add(1500 * time.Millisecond), false, compatImageRouteCacheControl},
		{"2 minutes left", routeTestNow.Add(2 * time.Minute), false, "private, max-age=60"},
		{"6 hours left", routeTestNow.Add(6 * time.Hour), false, "private, max-age=21300"},
		{"not exact", routeTestNow.Add(6 * time.Hour), true, compatImageRouteCacheControl},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRouteFixture(false)
			f.resolver.linkExpires = tc.linkExpires
			routeID := f.withItem(movie)
			tag := f.tag("movie-1", "Primary", poster)
			if tc.mismatch {
				tag = flipLastHexDigit(tag)
			}
			rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(tag)})
			if rec.Code != http.StatusFound {
				t.Fatalf("status = %d, want 302", rec.Code)
			}
			if got := rec.Header().Get("Cache-Control"); got != tc.wantCC {
				t.Errorf("Cache-Control = %q, want %q", got, tc.wantCC)
			}
			if got, want := rec.Header().Get("Location"), "https://s3.example/"+poster; got != want {
				t.Errorf("Location = %q, want %q", got, want)
			}
			if tc.wantCC != compatImageRouteCacheControl {
				for _, header := range []string{"CDN-Cache-Control", "Expires", "Pragma", "Surrogate-Control", "X-Accel-Expires"} {
					if got := rec.Header().Get(header); got != "" {
						t.Errorf("%s = %q, want none on a redirect a client may keep", header, got)
					}
				}
			}
		})
	}
}

//nolint:funlen // one scenario per delivery mode, each a few lines
func TestImageRouteDeliveryByMode(t *testing.T) {
	poster := catalogKey("poster", "original", "a")
	const providerURL = "https://image.example/poster.jpg"
	backupKey := "backups/2026/poster/original." + hex64("a") + ".webp"
	movie := func(path string) *models.MediaItem {
		return &models.MediaItem{ContentID: "movie-1", Type: "movie", PosterPath: path}
	}
	wantVary := func(t *testing.T, rec *httptest.ResponseRecorder, mode routeMode) {
		t.Helper()
		got := rec.Header().Values("Vary")
		if len(got) != 1 || got[0] != mode.vary() {
			t.Errorf("Vary = %q, want one value %q", got, mode.vary())
		}
	}

	for _, mode := range routeModes {
		t.Run(mode.name, func(t *testing.T) {
			t.Run("a stored image", func(t *testing.T) {
				f := newRouteFixture(mode.stream)
				routeID := f.withItem(movie(poster))
				tag := f.tag("movie-1", "Primary", poster)
				rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(tag)})
				if mode.stream {
					expectResponse(t, rec, http.StatusOK, routeCacheMonth, poster)
				} else {
					expectResponse(t, rec, http.StatusFound, "private, max-age=6900", "")
				}
				wantVary(t, rec, mode)
			})

			t.Run("a client that cannot follow redirects", func(t *testing.T) {
				f := newRouteFixture(mode.stream)
				routeID := f.withItem(movie(poster))
				rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(f.tag("movie-1", "Primary", poster)), userAgent: "Infuse-Direct/7.1"})
				expectResponse(t, rec, http.StatusOK, routeCacheMonth, poster)
				wantVary(t, rec, mode)
			})

			t.Run("a provider URL", func(t *testing.T) {
				f := newRouteFixture(mode.stream)
				routeID := f.withItem(movie(providerURL))
				rec := f.do(routeRequest{routeID: routeID, imageType: "Primary"})
				expectResponse(t, rec, http.StatusFound, compatImageRouteCacheControl, "")
				wantVary(t, rec, mode)
			})

			t.Run("errors and HEAD answers carry Vary", func(t *testing.T) {
				f := newRouteFixture(mode.stream)
				routeID := f.withItem(movie(poster))
				wantVary(t, f.do(routeRequest{routeID: f.itemRoute("no-such-item"), imageType: "Primary"}), mode)
				rec := f.do(routeRequest{method: http.MethodHead, routeID: routeID, imageType: "Primary"})
				if rec.Code != http.StatusOK {
					t.Errorf("HEAD status = %d, want 200", rec.Code)
				}
				wantVary(t, rec, mode)
			})

			t.Run("the Collections tile", func(t *testing.T) {
				f := newRouteFixture(mode.stream)
				rec := f.do(routeRequest{routeID: collectionsViewID, imageType: "Primary", session: collectionsTestSession()})
				expectResponse(t, rec, http.StatusOK, "public, max-age=86400", "")
				got := rec.Header().Get("Vary")
				if !strings.HasPrefix(got, routeAuthVary) {
					t.Errorf("Vary = %q, want it to name %q", got, routeAuthVary)
				}
				if rec := f.do(routeRequest{routeID: collectionsViewID, imageType: "Primary"}); rec.Code != http.StatusNotFound {
					t.Errorf("tile with no session: status = %d, want 404", rec.Code)
				}
			})

			t.Run("a key the artwork routes never serve", func(t *testing.T) {
				for _, method := range []string{http.MethodGet, http.MethodHead} {
					f := newRouteFixture(mode.stream)
					routeID := f.withItem(movie(backupKey))
					rec := f.do(routeRequest{method: method, routeID: routeID, imageType: "Primary", query: tagQuery(f.tag("movie-1", "Primary", backupKey))})
					if rec.Code != http.StatusNotFound {
						t.Errorf("%s: status = %d, want 404", method, rec.Code)
					}
					if got := rec.Header().Get("Location"); got != "" {
						t.Errorf("%s: Location = %q, want none", method, got)
					}
					if n := f.store.reads(); n != 0 {
						t.Errorf("%s: store reads = %d, want 0", method, n)
					}
					if f.repair.calls != 0 {
						t.Errorf("%s: repairs queued = %d, want 0", method, f.repair.calls)
					}
				}
			})

			t.Run("HEAD of a stored key whose object is missing", func(t *testing.T) {
				f := newRouteFixture(mode.stream)
				f.store.missing = map[string]bool{poster: true}
				routeID := f.withItem(movie(poster))
				rec := f.do(routeRequest{method: http.MethodHead, routeID: routeID, imageType: "Primary"})
				if mode.stream {
					if rec.Code != http.StatusNotFound {
						t.Errorf("status = %d, want 404", rec.Code)
					}
					if len(f.store.stats) != 1 || len(f.store.gets) != 0 {
						t.Errorf("store stats = %d, gets = %d, want 1 and 0", len(f.store.stats), len(f.store.gets))
					}
					return
				}
				if rec.Code != http.StatusOK {
					t.Errorf("status = %d, want 200", rec.Code)
				}
				if n := f.store.reads(); n != 0 {
					t.Errorf("store reads = %d, want 0 on a redirect install", n)
				}
			})
		})
	}

	t.Run("a store error on HEAD answers 503 where the route streams", func(t *testing.T) {
		f := newRouteFixture(true)
		f.store.statErr = errors.New("store down")
		routeID := f.withItem(movie(poster))
		if rec := f.do(routeRequest{method: http.MethodHead, routeID: routeID, imageType: "Primary"}); rec.Code != http.StatusServiceUnavailable {
			t.Errorf("status = %d, want 503", rec.Code)
		}
	})

	t.Run("a missing object on GET answers 404", func(t *testing.T) {
		f := newRouteFixture(true)
		f.store.missing = map[string]bool{poster: true}
		routeID := f.withItem(movie(poster))
		if rec := f.do(routeRequest{routeID: routeID, imageType: "Primary"}); rec.Code != http.StatusNotFound {
			t.Errorf("status = %d, want 404", rec.Code)
		}
	})
}
