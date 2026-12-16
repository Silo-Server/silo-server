package apiv2

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/h2non/bimg"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/metadata"
)

// libraryPosterFixture is one library behind the real upload handler, served
// through the apiv2 poster operations, with the real revision collector over
// the same store.
type libraryPosterFixture struct {
	pool    *pgxpool.Pool
	store   blobstore.Store
	handler http.Handler
	library int
}

func newLibraryPosterFixture(t *testing.T) *libraryPosterFixture {
	t.Helper()
	return newLibraryPosterFixtureWith(t, nil)
}

// newLibraryPosterFixtureWith builds the fixture, then lets adjust change the
// upload handler before it is served.
func newLibraryPosterFixtureWith(t *testing.T, adjust func(*handlers.LibraryHandler)) *libraryPosterFixture {
	t.Helper()
	pool := viewerAccessTestPool(t)
	store, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	library := handlers.NewLibraryHandler(catalogpkg.NewFolderRepository(pool), nil, nil, pool, nil)
	library.ArtworkStore = store
	if adjust != nil {
		adjust(library)
	}
	deps, _ := libraryDeps(t)
	deps.LibraryAdmin = library
	id := seedLibrary(t, pool, "poster-retention-"+strconv.FormatInt(time.Now().UnixNano(), 10))
	t.Cleanup(func() {
		mustExec(t, pool, `DELETE FROM artwork_revision_gc_candidates WHERE original_path LIKE $1`, "library-posters/"+strconv.Itoa(id)+"/%")
	})
	return &libraryPosterFixture{pool: pool, store: store, handler: newTestHandler(t, deps), library: id}
}

// posterWebP is a small WebP keyed by label. It is a still WebP within the
// poster bounds, so the server stores it as uploaded.
func posterWebP(t *testing.T, label string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(label))
	img := image.NewNRGBA(image.Rect(0, 0, 16, 9))
	for i := range img.Pix {
		img.Pix[i] = sum[i%len(sum)] | 0x03
	}
	var raw bytes.Buffer
	if err := png.Encode(&raw, img); err != nil {
		t.Fatal(err)
	}
	webp, err := bimg.NewImage(raw.Bytes()).Process(bimg.Options{Type: bimg.WEBP, Quality: 10, StripMetadata: true})
	if err != nil {
		t.Fatalf("encode test poster %q: %v", label, err)
	}
	return string(webp)
}

// oversizedPosterPNG is a 2400x1350 PNG, larger than the poster bounds, so
// the server stores it re-encoded as a 1920x1080 WebP.
func oversizedPosterPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewNRGBA(image.Rect(0, 0, 2400, 1350))
	for i := range img.Pix {
		img.Pix[i] = byte(i / 4 % 251)
		if i%4 == 3 {
			img.Pix[i] = 0xff
		}
	}
	var raw bytes.Buffer
	if err := png.Encode(&raw, img); err != nil {
		t.Fatal(err)
	}
	return raw.Bytes()
}

// posterKey is the key an upload of label is expected to get. It is built
// here from the contract in docs/libraries-api.md, not by the code under
// test.
func (f *libraryPosterFixture) posterKey(t *testing.T, label string) string {
	t.Helper()
	sum := sha256.Sum256([]byte(posterWebP(t, label)))
	return "library-posters/" + strconv.Itoa(f.library) + "/poster/original." + hex.EncodeToString(sum[:]) + ".webp"
}

func (f *libraryPosterFixture) path() string {
	return "/api/v2/libraries/" + strconv.Itoa(f.library) + "/poster"
}

func (f *libraryPosterFixture) upload(t *testing.T, label string) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, f.handler, http.MethodPut, f.path(), fixtureMultipart("poster", "poster.webp", "image/webp", posterWebP(t, label)),
		with(bearer(adminToken), "Content-Type", fixtureMultipartType))
}

func (f *libraryPosterFixture) clear(t *testing.T) *httptest.ResponseRecorder {
	t.Helper()
	return do(t, f.handler, http.MethodDelete, f.path(), "", bearer(adminToken))
}

// mustUpload uploads label's poster and requires the library to name the
// versioned key afterwards. It returns that key.
func (f *libraryPosterFixture) mustUpload(t *testing.T, label string) string {
	t.Helper()
	want := f.posterKey(t, label)
	if rec := f.upload(t, label); rec.Code != http.StatusOK {
		t.Fatalf("upload of %q answered %d, want 200: %s", label, rec.Code, rec.Body.String())
	}
	if got := f.posterPath(t); got != want {
		t.Fatalf("library poster path after uploading %q = %q, want %q", label, got, want)
	}
	return want
}

func (f *libraryPosterFixture) posterPath(t *testing.T) string {
	t.Helper()
	var path string
	if err := f.pool.QueryRow(t.Context(), `SELECT poster_path FROM media_folders WHERE id = $1`, f.library).Scan(&path); err != nil {
		t.Fatal(err)
	}
	return path
}

func (f *libraryPosterFixture) setPosterPath(t *testing.T, path string) {
	t.Helper()
	mustExec(t, f.pool, `UPDATE media_folders SET poster_path = $2 WHERE id = $1`, f.library, path)
}

func (f *libraryPosterFixture) exists(t *testing.T, key string) bool {
	t.Helper()
	_, err := f.store.Stat(t.Context(), key)
	switch {
	case err == nil:
		return true
	case errors.Is(err, blobstore.ErrNotFound):
		return false
	}
	t.Fatalf("stat %s: %v", key, err)
	return false
}

// makeDue moves key's candidate row into the past, so the next collector pass
// takes it. The row must exist.
func (f *libraryPosterFixture) makeDue(t *testing.T, key string) {
	t.Helper()
	tag, err := f.pool.Exec(t.Context(), `
		UPDATE artwork_revision_gc_candidates
		SET not_before = NOW() - interval '1 second', next_attempt_at = NOW() - interval '1 second'
		WHERE original_path = $1`, key)
	if err != nil {
		t.Fatal(err)
	}
	if tag.RowsAffected() != 1 {
		t.Fatalf("%s has %d collector candidate rows, want 1: the upload reserved nothing for it", key, tag.RowsAffected())
	}
}

func (f *libraryPosterFixture) collect(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	if _, err := metadata.NewArtworkRevisionGarbageCollector(f.pool, f.store).Run(ctx); err != nil {
		t.Fatalf("collector pass: %v", err)
	}
}

// park runs a collector pass over a due key a library row still names: the
// collector keeps the object and clears the row's retry time.
func (f *libraryPosterFixture) park(t *testing.T, key string) {
	t.Helper()
	f.makeDue(t, key)
	f.collect(t)
	var parked bool
	if err := f.pool.QueryRow(t.Context(), `SELECT next_attempt_at IS NULL FROM artwork_revision_gc_candidates WHERE original_path = $1`, key).Scan(&parked); err != nil {
		t.Fatalf("candidate row of %s after the pass: %v", key, err)
	}
	if !parked {
		t.Fatalf("the collector pass left %s's next_attempt_at set, want it parked (NULL)", key)
	}
	f.requireReadable(t, key)
}

// requireRearmed checks that key's candidate row is due 76 hours from now: a
// displaced path is queued, or a parked one is armed again, by the trigger.
func (f *libraryPosterFixture) requireRearmed(t *testing.T, key string) {
	t.Helper()
	var rearmed bool
	err := f.pool.QueryRow(t.Context(), `
		SELECT COALESCE(next_attempt_at BETWEEN NOW() + interval '75 hours 59 minutes' AND NOW() + interval '76 hours 1 minute', false)
		FROM artwork_revision_gc_candidates WHERE original_path = $1`, key).Scan(&rearmed)
	if err != nil {
		t.Fatalf("candidate row of %s: %v", key, err)
	}
	if !rearmed {
		t.Fatalf("%s's next_attempt_at is not about 76 hours from now; the displaced poster was not queued again", key)
	}
}

func (f *libraryPosterFixture) requireReadable(t *testing.T, key string) {
	t.Helper()
	if !f.exists(t, key) {
		t.Fatalf("%s is gone, want it readable", key)
	}
}

// failPosterUpdates makes every update of this library's poster_path fail
// until the test ends.
func (f *libraryPosterFixture) failPosterUpdates(t *testing.T) {
	t.Helper()
	name := "test_fail_poster_update_" + strconv.Itoa(f.library)
	mustExec(t, f.pool, `CREATE FUNCTION public.`+name+`() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'test: poster update refused'; END; $$`)
	t.Cleanup(func() { mustExec(t, f.pool, `DROP FUNCTION IF EXISTS public.`+name+`() CASCADE`) })
	mustExec(t, f.pool, `CREATE TRIGGER `+name+` BEFORE UPDATE OF poster_path ON public.media_folders FOR EACH ROW WHEN (NEW.id = `+strconv.Itoa(f.library)+`) EXECUTE FUNCTION public.`+name+`()`)
}

// A replaced or cleared library poster stays readable until the collector's
// 76-hour deadline, a new poster gets a new key, and the folder's own legacy
// object goes only after the row stops naming it.
//
//nolint:funlen // The subtests share one fixture and read as one walk through the poster's life.
func TestLibraryPosterRetentionDB(t *testing.T) {
	t.Run("replace_keeps_old", func(t *testing.T) {
		f := newLibraryPosterFixture(t)
		a := f.mustUpload(t, "poster A")
		f.park(t, a)
		b := f.mustUpload(t, "poster B")
		f.requireRearmed(t, a)
		f.collect(t)
		f.requireReadable(t, a)
		f.makeDue(t, a)
		f.collect(t)
		if f.exists(t, a) {
			t.Errorf("%s survives the collector pass after its deadline", a)
		}
		f.requireReadable(t, b)
	})

	t.Run("clear_queues_old", func(t *testing.T) {
		f := newLibraryPosterFixture(t)
		a := f.mustUpload(t, "poster A")
		f.park(t, a)
		if rec := f.clear(t); rec.Code != http.StatusNoContent {
			t.Fatalf("clear answered %d, want 204: %s", rec.Code, rec.Body.String())
		}
		if got := f.posterPath(t); got != "" {
			t.Fatalf("library poster path after the clear = %q, want empty", got)
		}
		f.requireRearmed(t, a)
		f.requireReadable(t, a)
	})

	t.Run("same_bytes_one_key", func(t *testing.T) {
		f := newLibraryPosterFixture(t)
		a := f.mustUpload(t, "poster A")
		if again := f.mustUpload(t, "poster A"); again != a {
			t.Fatalf("the same bytes got keys %q and %q, want one", a, again)
		}
		stored, _, err := f.store.List(t.Context(), "library-posters/"+strconv.Itoa(f.library)+"/", "", 0)
		if err != nil {
			t.Fatal(err)
		}
		if len(stored) != 1 || stored[0].Key != a {
			t.Fatalf("objects after two uploads of the same bytes = %+v, want only %s", stored, a)
		}
		var keys []string
		if err := f.pool.QueryRow(t.Context(), `SELECT object_keys FROM artwork_revision_gc_candidates WHERE original_path = $1`, a).Scan(&keys); err != nil {
			t.Fatalf("reservation row of %s: %v", a, err)
		}
		if !slices.Equal(keys, []string{a}) {
			t.Fatalf("reserved object keys = %v, want [%s]", keys, a)
		}
		f.park(t, a)
	})

	// An upload that does not fit is stored as the WebP it is re-encoded to,
	// whatever type the request declared: the key carries that WebP's digest
	// and extension, and the object is served as image/webp.
	t.Run("reencoded_upload_keyed_by_stored_bytes", func(t *testing.T) {
		f := newLibraryPosterFixture(t)
		upload := oversizedPosterPNG(t)
		rec := do(t, f.handler, http.MethodPut, f.path(), fixtureMultipart("poster", "poster.jpg", "image/jpeg", string(upload)),
			with(bearer(adminToken), "Content-Type", fixtureMultipartType))
		if rec.Code != http.StatusOK {
			t.Fatalf("upload answered %d, want 200: %s", rec.Code, rec.Body.String())
		}
		key := f.posterPath(t)
		object, _, err := f.store.Get(t.Context(), key)
		if err != nil {
			t.Fatalf("read %s: %v", key, err)
		}
		stored, err := io.ReadAll(object)
		_ = object.Close()
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(stored)
		if want := "library-posters/" + strconv.Itoa(f.library) + "/poster/original." + hex.EncodeToString(sum[:]) + ".webp"; key != want {
			t.Fatalf("library poster path = %q, want %q, named for the stored WebP", key, want)
		}
		if size, err := bimg.NewImage(stored).Size(); err != nil || bimg.DetermineImageType(stored) != bimg.WEBP || size.Width != 1920 || size.Height != 1080 {
			t.Fatalf("stored a %s %+v (%v), want a 1920x1080 WebP", bimg.ImageTypeName(bimg.DetermineImageType(stored)), size, err)
		}
		signer := artworkurl.NewSigner("test-secret", time.Hour)
		link, _ := signer.Sign(key, time.Now())
		served := do(t, NewArtworkHandler(f.store, signer, nil), http.MethodGet, link, "", nil)
		if served.Code != http.StatusOK || served.Header().Get("Content-Type") != "image/webp" || !bytes.Equal(served.Body.Bytes(), stored) {
			t.Fatalf("serving %s answered %d %q, want 200 image/webp with the stored bytes", key, served.Code, served.Header().Get("Content-Type"))
		}
	})

	t.Run("legacy_deleted_after_commit", func(t *testing.T) {
		f := newLibraryPosterFixture(t)
		legacy := "library-posters/" + strconv.Itoa(f.library) + ".jpg"
		seedLegacy := func() {
			t.Helper()
			if err := f.store.Put(t.Context(), legacy, []byte("legacy poster")); err != nil {
				t.Fatal(err)
			}
			f.setPosterPath(t, legacy)
		}

		seedLegacy()
		b := f.mustUpload(t, "poster B")
		if f.exists(t, legacy) {
			t.Errorf("the folder's legacy object %s survives a replacement", legacy)
		}
		if got := f.posterPath(t); got != b {
			t.Errorf("library poster path = %q, want %q", got, b)
		}

		seedLegacy()
		if rec := f.clear(t); rec.Code != http.StatusNoContent {
			t.Fatalf("clear answered %d, want 204: %s", rec.Code, rec.Body.String())
		}
		if f.exists(t, legacy) {
			t.Errorf("the folder's legacy object %s survives a clear", legacy)
		}

		// Another library's legacy key is not this folder's to delete.
		other := "library-posters/" + strconv.Itoa(f.library+1000000) + ".jpg"
		if err := f.store.Put(t.Context(), other, []byte("another library's poster")); err != nil {
			t.Fatal(err)
		}
		f.setPosterPath(t, other)
		f.mustUpload(t, "poster C")
		if !f.exists(t, other) {
			t.Errorf("another library's object %s was deleted by this library's upload", other)
		}
	})

	t.Run("legacy_kept_when_row_update_fails", func(t *testing.T) {
		f := newLibraryPosterFixture(t)
		legacy := "library-posters/" + strconv.Itoa(f.library) + ".jpg"
		if err := f.store.Put(t.Context(), legacy, []byte("legacy poster")); err != nil {
			t.Fatal(err)
		}
		f.setPosterPath(t, legacy)
		f.failPosterUpdates(t)

		if rec := f.upload(t, "poster B"); rec.Code < http.StatusInternalServerError {
			t.Errorf("upload with a failing row update answered %d, want a 5xx", rec.Code)
		}
		if !f.exists(t, legacy) {
			t.Errorf("the legacy object %s was deleted although the row update failed", legacy)
		}
		if got := f.posterPath(t); got != legacy {
			t.Errorf("library poster path = %q, want it unchanged at %q", got, legacy)
		}

		if rec := f.clear(t); rec.Code < http.StatusInternalServerError {
			t.Errorf("clear with a failing row update answered %d, want a 5xx", rec.Code)
		}
		if !f.exists(t, legacy) {
			t.Errorf("the legacy object %s was deleted by a clear whose row update failed", legacy)
		}
		if got := f.posterPath(t); got != legacy {
			t.Errorf("library poster path after the failed clear = %q, want it unchanged at %q", got, legacy)
		}
	})

	t.Run("held_answers_503", func(t *testing.T) {
		f := newLibraryPosterFixture(t)
		a := f.posterKey(t, "poster A")
		// A collector worker leased A's row: it may be deleting A's objects.
		mustExec(t, f.pool, `
			INSERT INTO artwork_revision_gc_candidates (original_path, image_type, object_keys, not_before, next_attempt_at, locked_at, locked_by)
			VALUES ($1, 'poster', $2, NOW() + interval '5 hours', NOW() + interval '5 hours', NOW(), 'worker-held')`,
			a, []string{a})

		rec := f.upload(t, "poster A")
		if rec.Code != http.StatusServiceUnavailable {
			t.Fatalf("upload of a held key answered %d, want 503: %s", rec.Code, rec.Body.String())
		}
		if got := rec.Header().Get("Retry-After"); got != "30" {
			t.Errorf("Retry-After = %q, want 30", got)
		}
		if f.exists(t, a) {
			t.Errorf("a refused upload wrote %s", a)
		}
		if got := f.posterPath(t); got != "" {
			t.Errorf("library poster path after a refused upload = %q, want it unchanged (empty)", got)
		}
	})
}

// fakeReserver answers every Reserve with err and counts the calls.
type fakeReserver struct {
	err   error
	calls int
}

func (r *fakeReserver) Reserve(context.Context, string, string, []string) (bool, error) {
	r.calls++
	return false, r.err
}

// An upload writes nothing when the collector cannot be asked first: the
// deployment has no reservation service, or the reservation fails. Both answer
// 503, leave the row alone and write no object, so no object exists that the
// collector does not know about.
func TestLibraryPosterUploadWritesNothingWithoutAReservationDB(t *testing.T) {
	failing := &fakeReserver{err: errors.New("test: reservation refused")}
	for name, tc := range map[string]struct {
		reserver *fakeReserver
		calls    int
	}{
		"no_reservation_service": {nil, 0},
		"reservation_fails":      {failing, 1},
	} {
		t.Run(name, func(t *testing.T) {
			failing.calls = 0
			f := newLibraryPosterFixtureWith(t, func(h *handlers.LibraryHandler) {
				if tc.reserver == nil {
					h.ArtworkReservations = nil
					return
				}
				h.ArtworkReservations = tc.reserver
			})
			key := f.posterKey(t, "poster A")
			rec := f.upload(t, "poster A")
			if rec.Code != http.StatusServiceUnavailable {
				t.Fatalf("upload answered %d, want 503: %s", rec.Code, rec.Body.String())
			}
			if f.exists(t, key) {
				t.Errorf("a refused upload wrote %s", key)
			}
			if got := f.posterPath(t); got != "" {
				t.Errorf("library poster path after a refused upload = %q, want it unchanged (empty)", got)
			}
			if tc.reserver != nil && tc.reserver.calls != tc.calls {
				t.Errorf("Reserve was called %d times, want %d", tc.reserver.calls, tc.calls)
			}
		})
	}
}
