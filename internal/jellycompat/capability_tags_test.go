package jellycompat

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

// Capability tags authorize anonymous image requests: a library tile, a BoxSet
// poster or backdrop, a collage, a person's photo and the Collections tile load
// with no session when the tag verifies. Jellyfin clients hold such tags in
// cached lists for days, so the way they are signed must not change. The
// literals below are what the code signed with capabilityTagSecret before the
// item tags changed; the test pins both that the producers still mint them and
// that each route still accepts them.
const (
	capabilityTagSecret = "capability-tag-test-key"

	capabilityLibraryID        = 7
	capabilityLibraryPoster    = "library-posters/7.webp"
	capabilityCollectionID     = "capability-box-set"
	capabilityCollectionTitle  = "Capability Box Set"
	capabilityCollectionPoster = "collection-images/capability-box-set/poster/original.webp"
	capabilityCollectionBack   = "collection-images/capability-box-set/backdrop/original.webp"
	capabilityCollageKey       = "00112233aabbccdd"
	capabilityPersonID         = 42
	capabilityPersonPhoto      = "tmdb/person/42/profile/original.r1.webp"
	capabilityPersonThumbhash  = "person-thumbhash"
)

// The tags the code on the Phase 1 tree signs for the fixtures above.
const (
	capabilityLibraryTag        = "5dc23d82d934b1f2"
	capabilityBoxSetPosterTag   = "38ed0c2f1406361d"
	capabilityBoxSetBackdropTag = "20ebb82fea2e27c3"
	capabilityCollageTag        = "00112233aabbccddf9fc2c6886a2ef19"
	capabilityPersonTag         = "a2d9a566f711f0ac"
	capabilityCollectionsTag    = "6bc75ed180ef6b35"
)

type capabilityCase struct {
	name      string
	imageType string
	routeID   func(*ResourceIDCodec) string
	tag       string
}

func capabilityCases() []capabilityCase {
	boxSet := func(c *ResourceIDCodec) string { return c.EncodeStringID(EncodedIDCollection, capabilityCollectionID) }
	return []capabilityCase{
		{"library tile", "Primary", func(c *ResourceIDCodec) string { return c.EncodeIntID(EncodedIDLibrary, capabilityLibraryID) }, capabilityLibraryTag},
		{"BoxSet poster", "Primary", boxSet, capabilityBoxSetPosterTag},
		{"BoxSet backdrop", "Backdrop", boxSet, capabilityBoxSetBackdropTag},
		{"collage", "Primary", boxSet, capabilityCollageTag},
		{"person", "Primary", func(c *ResourceIDCodec) string { return c.EncodeIntID(EncodedIDPerson, capabilityPersonID) }, capabilityPersonTag},
		{"Collections tile", "Primary", func(*ResourceIDCodec) string { return collectionsViewID }, capabilityCollectionsTag},
	}
}

func capabilityCollection() *models.LibraryCollection {
	return &models.LibraryCollection{
		ID: capabilityCollectionID, LibraryID: 1, Title: capabilityCollectionTitle, Visibility: "visible",
		PosterURL: capabilityCollectionPoster, BackdropURL: capabilityCollectionBack,
	}
}

// capabilityTransport answers every proxied fetch with a small PNG, so the -p
// (proxy) form of a tag never reaches the network.
type capabilityTransport struct{}

func (capabilityTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     http.Header{"Content-Type": []string{"image/png"}},
		Body:       io.NopCloser(strings.NewReader("png")),
		Request:    r,
	}, nil
}

// newCapabilityImagesHandler is the image route over fake repositories, with no
// session store: every request is anonymous. An empty secret gives the handler
// no tag signer.
func newCapabilityImagesHandler(secret string) *ImagesHandler {
	detailSvc := &catalog.DetailService{}
	detailSvc.SetImageResolver(&countingImageResolver{})
	return &ImagesHandler{
		codec:          NewResourceIDCodec(),
		imageTags:      newImageTagSigner(secret),
		detailSvc:      detailSvc,
		personRepo:     fakeImagePersonRepo{person: &models.Person{ID: capabilityPersonID, PhotoPath: capabilityPersonPhoto, PhotoThumbhash: capabilityPersonThumbhash}},
		folderRepo:     fakeImageFolderRepo{folder: &models.MediaFolder{ID: capabilityLibraryID, PosterPath: capabilityLibraryPoster}},
		libraryArtwork: fakeLibraryArtwork{url: "https://s3.example/capability.webp"},
		collections:    &fakeCollectionSource{collections: []*models.LibraryCollection{capabilityCollection()}},
		collectionPosters: &fakeCollectionPosters{collages: map[string]catalog.CollectionPoster{
			capabilityCollectionID + "/" + capabilityCollageKey: {
				Path:       "collection-images/capability-box-set/collage/original." + capabilityCollageKey + ".webp",
				CollageKey: capabilityCollageKey,
			},
		}},
		httpClient: &http.Client{Transport: capabilityTransport{}},
	}
}

func serveCapabilityImage(h *ImagesHandler, routeID, imageType, tag string) *httptest.ResponseRecorder {
	target := "/Items/" + routeID + "/Images/" + imageType
	if tag != "" {
		target += "?tag=" + tag
	}
	req := httptest.NewRequest(http.MethodGet, target, nil)
	req = withImageRouteParams(req, routeID, imageType)
	rec := httptest.NewRecorder()
	h.HandleItemImage(rec, req)
	return rec
}

// flipLastHexDigit returns tag with its last hex digit changed.
func flipLastHexDigit(tag string) string {
	last := tag[len(tag)-1]
	if last == '0' {
		return tag[:len(tag)-1] + "1"
	}
	return tag[:len(tag)-1] + "0"
}

// capabilityProducerTags returns the tag each producer mints for the fixtures
// above, keyed by the name of its capabilityCase.
func capabilityProducerTags(t *testing.T) map[string]string {
	t.Helper()
	codec := NewResourceIDCodec()
	m := newMapper(codec, &config.Config{Auth: config.AuthConfig{JWTSecret: capabilityTagSecret}})
	items := &ItemsHandler{codec: codec, mapper: m, libraryArtwork: fakeLibraryArtwork{url: "https://s3.example/capability.webp"}}
	ctx := context.Background()
	boxSet := items.boxSetFromCollection(ctx, capabilityCollection(), catalog.CollectionPoster{Path: capabilityCollectionPoster})
	collage := items.boxSetFromCollection(ctx, capabilityCollection(), catalog.CollectionPoster{
		Path:       "collection-images/capability-box-set/collage/original." + capabilityCollageKey + ".webp",
		CollageKey: capabilityCollageKey,
	})
	if len(boxSet.BackdropImageTags) != 1 {
		t.Fatalf("BoxSet backdrop tags = %v, want one", boxSet.BackdropImageTags)
	}
	library := m.viewFromLibrary(upstreamUserLibrary{ID: capabilityLibraryID, Name: "Movies", Type: "movies", PosterPath: capabilityLibraryPoster})
	personRoute := codec.EncodeIntID(EncodedIDPerson, capabilityPersonID)
	return map[string]string{
		"library tile":     library.ImageTags["Primary"],
		"BoxSet poster":    boxSet.ImageTags["Primary"],
		"BoxSet backdrop":  boxSet.BackdropImageTags[0],
		"collage":          collage.ImageTags["Primary"],
		"person":           personPrimaryImageTag(m.imageTagSigner, personRoute, capabilityPersonPhoto, capabilityPersonThumbhash),
		"Collections tile": items.collectionsView().ImageTags["Primary"],
	}
}

func TestCapabilityTagsKeepTheirValues(t *testing.T) {
	cases := capabilityCases()
	for _, tc := range cases {
		if tc.tag == "" {
			t.Fatalf("%s: no literal tag", tc.name)
		}
	}

	t.Run("producers mint the literals", func(t *testing.T) {
		producers := capabilityProducerTags(t)
		for _, tc := range cases {
			if got := producers[tc.name]; got != tc.tag {
				t.Errorf("%s: producer tag = %q, want %q", tc.name, got, tc.tag)
			}
		}
	})

	h := newCapabilityImagesHandler(capabilityTagSecret)
	t.Run("routes accept the literals", func(t *testing.T) {
		for _, tc := range cases {
			routeID := tc.routeID(h.codec)
			for _, tag := range []string{tc.tag, tc.tag + compatImageProxyTagSuffix} {
				if rec := serveCapabilityImage(h, routeID, tc.imageType, tag); rec.Code == http.StatusNotFound {
					t.Errorf("%s: tag %q answered 404, want it accepted: %s", tc.name, tag, rec.Body.String())
				}
			}
		}
	})

	t.Run("routes refuse every other tag", func(t *testing.T) {
		for _, tc := range cases {
			routeID := tc.routeID(h.codec)
			refused := map[string]string{
				"empty tag":         "",
				"one digit changed": flipLastHexDigit(tc.tag),
				"15 hex digits":     tc.tag[:15],
			}
			if tc.name == "collage" {
				refused["key half changed"] = "ffeeddccbbaa9988" + tc.tag[collageTagKeyLength:]
			}
			for name, tag := range refused {
				if rec := serveCapabilityImage(h, routeID, tc.imageType, tag); rec.Code != http.StatusNotFound {
					t.Errorf("%s, %s: status = %d, want 404", tc.name, name, rec.Code)
				}
			}
		}
	})

	t.Run("a handler with no secret refuses the literals", func(t *testing.T) {
		noSecret := newCapabilityImagesHandler("")
		for _, tc := range cases {
			routeID := tc.routeID(noSecret.codec)
			if rec := serveCapabilityImage(noSecret, routeID, tc.imageType, tc.tag); rec.Code != http.StatusNotFound {
				t.Errorf("%s: status = %d, want 404", tc.name, rec.Code)
			}
		}
	})
}
