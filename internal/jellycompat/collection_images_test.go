package jellycompat

import (
	"bytes"
	"image/png"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/models"
)

func TestServeCollectionImageGeneratesFallbackWhenNoPoster(t *testing.T) {
	const secret = "image-secret"
	codec := NewResourceIDCodec()
	collectionID := "abc123"
	routeID := codec.EncodeStringID(EncodedIDCollection, collectionID)
	collection := &models.LibraryCollection{
		ID:         collectionID,
		Title:      "Hidden Gems",
		Visibility: "visible",
	}
	tag := newImageTagSigner(secret).Tag(
		imageTagSeed(routeID, "Primary", compatCardImageSize, generatedPosterSeed(collection.Title), "", time.Time{}),
	)
	h := &ImagesHandler{
		codec:       codec,
		imageTags:   newImageTagSigner(secret),
		collections: &fakeCollectionSource{collections: []*models.LibraryCollection{collection}},
	}

	req := httptest.NewRequest(http.MethodGet, "/Items/"+routeID+"/Images/Primary?tag="+tag, nil)
	req = withImageRouteParams(req, routeID, "Primary")
	rec := httptest.NewRecorder()

	h.HandleItemImage(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "image/png" {
		t.Fatalf("Content-Type = %q, want image/png", ct)
	}
	img, err := png.Decode(bytes.NewReader(rec.Body.Bytes()))
	if err != nil {
		t.Fatalf("generated fallback is not a valid PNG: %v", err)
	}
	if img.Bounds().Dx() != generatedPosterWidth || img.Bounds().Dy() != generatedPosterHeight {
		t.Fatalf("poster dimensions = %v, want %dx%d", img.Bounds(), generatedPosterWidth, generatedPosterHeight)
	}
}

// boxSetRoute is a visible BoxSet whose poster is an uploaded original, served
// through the image route of an install. missing names the renditions the store
// does not hold.
func boxSetRoute(stream bool, missing ...string) (f *routeFixture, original, routeID, tag string) {
	const id = "box-1"
	original = "collection-images/" + id + "/poster/original." + hex64("a") + ".webp"
	f = newRouteFixture(stream)
	f.store.missing = map[string]bool{}
	for _, rung := range missing {
		f.store.missing[artworkkey.Variant(original, rung)] = true
	}
	collection := &models.LibraryCollection{ID: id, LibraryID: 1, Title: "Box", Visibility: "visible", PosterURL: original}
	f.h.collections = &fakeCollectionSource{collections: []*models.LibraryCollection{collection}}
	routeID = f.h.codec.EncodeStringID(EncodedIDCollection, id)
	seed, _ := collectionImageTagSeed(routeID, "Primary", collection)
	return f, original, routeID, f.h.imageTags.Tag(seed)
}

// A BoxSet restored with only its original has no renditions, and the route
// answered 404 for it because it chose a rung by the key's shape alone. Where
// the route streams it asks the store for the rung and answers with the
// original when the rung is missing; where it redirects it sends the original,
// as it did before renditions.
func TestBoxSetImageWithoutRenditions(t *testing.T) {
	t.Run("a streaming install serves the smaller rung when it is stored", func(t *testing.T) {
		f, original, routeID, tag := boxSetRoute(true)
		rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(tag)})
		if want := artworkkey.Variant(original, "w300"); rec.Code != http.StatusOK || rec.Body.String() != want {
			t.Fatalf("status = %d, body = %q, want 200 serving %s", rec.Code, rec.Body.String(), want)
		}
	})

	t.Run("a streaming install serves the original when the rung is missing", func(t *testing.T) {
		f, original, routeID, tag := boxSetRoute(true, "w300", "w500")
		rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(tag)})
		if rec.Code != http.StatusOK || rec.Body.String() != original {
			t.Fatalf("status = %d, body = %q, read keys = %v, want 200 serving %s", rec.Code, rec.Body.String(), f.store.gets, original)
		}
		// The rung the request maps to was not what it got, so a client keeps
		// no long copy of it.
		if got := rec.Header().Get("Cache-Control"); got != routeNoCache {
			t.Errorf("Cache-Control = %q, want %q", got, routeNoCache)
		}
		if f.repair.calls != 0 {
			t.Errorf("repairs queued = %d, want 0 for an upload", f.repair.calls)
		}
	})

	t.Run("HEAD on a streaming install finds the original when the rung is missing", func(t *testing.T) {
		f, original, routeID, tag := boxSetRoute(true, "w300", "w500")
		rec := f.do(routeRequest{method: http.MethodHead, routeID: routeID, imageType: "Primary", query: tagQuery(tag)})
		if rec.Code != http.StatusOK {
			t.Fatalf("status = %d, stats = %v, want 200 for %s", rec.Code, f.store.stats, original)
		}
	})

	t.Run("a streaming install answers 404 when the original is missing too", func(t *testing.T) {
		f, original, routeID, tag := boxSetRoute(true, "w300", "w500")
		f.store.missing[original] = true
		for _, method := range []string{http.MethodGet, http.MethodHead} {
			rec := f.do(routeRequest{method: method, routeID: routeID, imageType: "Primary", query: tagQuery(tag)})
			if rec.Code != http.StatusNotFound {
				t.Errorf("%s: status = %d, want 404", method, rec.Code)
			}
		}
	})

	t.Run("a redirect install sends the original without reading the store", func(t *testing.T) {
		f, original, routeID, tag := boxSetRoute(false, "w300", "w500")
		rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(tag)})
		if want := "https://s3.example/" + original; rec.Code != http.StatusFound || rec.Header().Get("Location") != want {
			t.Fatalf("status = %d, Location = %q, want 302 to %s", rec.Code, rec.Header().Get("Location"), want)
		}
		if n := f.store.reads(); n != 0 {
			t.Errorf("store reads = %d, want 0", n)
		}
	})

	t.Run("a client that cannot follow redirects streams on a redirect install", func(t *testing.T) {
		f, original, routeID, tag := boxSetRoute(false, "w300", "w500")
		rec := f.do(routeRequest{routeID: routeID, imageType: "Primary", query: tagQuery(tag), userAgent: "Infuse-Direct/7.1"})
		if rec.Code != http.StatusOK || rec.Body.String() != original {
			t.Fatalf("status = %d, body = %q, want 200 serving %s", rec.Code, rec.Body.String(), original)
		}
	})
}
