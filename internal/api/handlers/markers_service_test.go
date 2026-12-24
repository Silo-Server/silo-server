package handlers

import (
	"context"
	"errors"
	"log/slog"
	"math"
	"net/http"
	"testing"
	"testing/synctest"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/scanner"
)

type markerServiceWriter struct {
	fakeMarkerWriter
	calls  int
	fileID int
	err    error
}

func (w *markerServiceWriter) UpsertAndClearMarkers(ctx context.Context, id int, update scanner.MarkerUpdate, clears []string) (bool, error) {
	w.calls++
	w.fileID = id
	if w.err != nil {
		return false, w.err
	}
	return w.fakeMarkerWriter.UpsertAndClearMarkers(ctx, id, update, clears)
}

type markerServiceNotifier struct{ calls int }

func (n *markerServiceNotifier) MarkersUpdated(context.Context, *models.MediaFile) { n.calls++ }

func markerServiceFixture() (*MarkersHandler, *markerServiceWriter, *markerServiceNotifier) {
	file := &models.MediaFile{ID: 5, ContentID: "item", Duration: 100}
	files := fakeMarkerFiles{file: file, contentFiles: []*models.MediaFile{file}}
	writer := &markerServiceWriter{}
	notifier := &markerServiceNotifier{}
	h := newTestMarkersHandler(files, writer, nil, nil, notifier, nil)
	h.Authorizer = &MediaFileAuthorizer{FileResolver: files, ItemAccess: stubItemAccessChecker{}}
	return h, writer, notifier
}

// A configured library lookup is required for every manual write. Most service
// fixtures represent movies; individual tests override the owning library kind.
type markerLibraryFixture struct {
	kind string
	err  error
}

func (f markerLibraryFixture) GetByID(context.Context, int) (*models.MediaFolder, error) {
	if f.err != nil {
		return nil, f.err
	}
	return &models.MediaFolder{Type: f.kind}, nil
}
func newTestMarkersHandler(files MarkerFileResolver, writer ManualMarkerWriter, contributor MarkerContributor, contributions MarkerContributionLister, notifier PlaybackMarkerUpdateNotifier, logger *slog.Logger) *MarkersHandler {
	h := NewMarkersHandler(files, writer, contributor, contributions, notifier, logger)
	h.Libraries = markerLibraryFixture{kind: "movies"}
	return h
}

func requireMarkerServiceStatus(t *testing.T, err error, status int) {
	t.Helper()
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.Status != status {
		t.Fatalf("error=%v, want status %d", err, status)
	}
}

func TestMarkerServiceAuthorizationBeforeEffects(t *testing.T) {
	for _, missing := range []bool{false, true} {
		t.Run(map[bool]string{false: "denied", true: "unconfigured"}[missing], func(t *testing.T) {
			h, w, n := markerServiceFixture()
			status := http.StatusNotFound
			if missing {
				h.Authorizer = nil
				status = http.StatusServiceUnavailable
			} else {
				h.Authorizer.ItemAccess = stubItemAccessChecker{err: catalog.ErrItemNotFound}
			}
			_, err := h.SetMarkers(t.Context(), catalog.AccessFilter{}, MarkerTarget{FileID: 5}, MarkerChanges{"intro": {End: new(10.0)}})
			requireMarkerServiceStatus(t, err, status)
			if w.calls != 0 || n.calls != 0 {
				t.Fatalf("denied operation caused effects: writes=%d notifications=%d", w.calls, n.calls)
			}
		})
	}
}

func TestMarkerServiceValidatesWholeChangeBeforeWriting(t *testing.T) {
	tests := map[string]MarkerChanges{
		"invalid bounds":                        {"intro": {End: new(10.0)}, "credits": nil, "preview": {Start: new(90.0), End: new(80.0)}},
		"unknown segment":                       {"intro": {End: new(10.0)}, "unknown": nil},
		"beyond duration":                       {"intro": {End: new(102.0)}},
		"nonfinite":                             {"intro": {End: new(math.NaN())}},
		"credits at the intro":                  {"intro": {Start: new(5.0), End: new(80.0)}, "credits": {Start: new(76.0)}},
		"credits before the end-credits window": {"credits": {Start: new(60.0)}},
	}
	for name, changes := range tests {
		t.Run(name, func(t *testing.T) {
			h, w, n := markerServiceFixture()
			_, err := h.SetMarkers(t.Context(), catalog.AccessFilter{}, MarkerTarget{FileID: 5}, changes)
			requireMarkerServiceStatus(t, err, http.StatusBadRequest)
			if w.calls != 0 || n.calls != 0 {
				t.Fatal("invalid mixed change caused effects")
			}
		})
	}
}

// Credits that overlap the stored intro are saved only when the same request
// takes that intro away. A reset keeps a provider's intro, and the writer would
// then drop the credits without telling the caller.
func TestMarkerServiceChecksCreditsAgainstTheIntroAResetLeaves(t *testing.T) {
	for source, saved := range map[string]bool{models.MarkerSourceManual: true, models.MarkerSourceOnline: false} {
		h, w, _ := markerServiceFixture()
		file, _ := h.Files.GetByID(t.Context(), 5)
		file.IntroStart, file.IntroEnd, file.IntroMarkersSource = new(5.0), new(80.0), &source
		_, err := h.SetMarkers(t.Context(), catalog.AccessFilter{}, MarkerTarget{FileID: 5}, MarkerChanges{"intro": {Automatic: true}, "credits": {Start: new(76.0)}})
		if (err == nil) != saved || (w.calls == 1) != saved {
			t.Fatalf("%s intro: err=%v writes=%d, want saved=%v", source, err, w.calls, saved)
		}
	}
}

// A long movie's end credits can start before the 15-minute window automatic
// sources keep to (issue #5798): here 27½ minutes before the end of 3:48:11.
func TestMarkerServiceAcceptsLongMovieCredits(t *testing.T) {
	h, w, _ := markerServiceFixture()
	file := &models.MediaFile{ID: 5, ContentID: "item", Duration: 13691}
	files := fakeMarkerFiles{file: file, contentFiles: []*models.MediaFile{file}}
	h.Files, h.Authorizer.FileResolver = files, files
	_, err := h.SetMarkers(t.Context(), catalog.AccessFilter{}, MarkerTarget{FileID: 5}, MarkerChanges{"credits": {Start: new(12038.0)}})
	if err != nil || w.calls != 1 {
		t.Fatalf("err=%v writes=%d, want the credits saved", err, w.calls)
	}
}

type markerResetProviders struct{ refreshed chan int }

func (p markerResetProviders) Populate(_ context.Context, file *models.MediaFile) (*models.MediaFile, bool, error) {
	return file, false, nil
}

func (p markerResetProviders) Refresh(_ context.Context, file *models.MediaFile) (*models.MediaFile, bool, error) {
	p.refreshed <- file.ID
	return file, false, nil
}

// A reset leaves the kind empty, so the providers must be asked again at once.
// Naming a kind that is not manual must not spend a request at every provider,
// even when the same request saves another kind.
func TestMarkerServiceResetAsksProvidersOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for source, want := range map[string]int{models.MarkerSourceManual: 1, models.MarkerSourceOnline: 0} {
			h, _, _ := markerServiceFixture()
			file, _ := h.Files.GetByID(t.Context(), 5)
			file.IntroMarkersSource = &source
			providers := markerResetProviders{refreshed: make(chan int, 2)}
			h.MarkerPopulation = providers
			if _, err := h.SetMarkers(t.Context(), catalog.AccessFilter{}, MarkerTarget{FileID: 5}, MarkerChanges{"intro": {Automatic: true}, "recap": {End: new(10.0)}}); err != nil {
				t.Fatal(err)
			}
			synctest.Wait()
			if got := len(providers.refreshed); got != want {
				t.Fatalf("reset of a %s intro asked the providers %d times, want %d", source, got, want)
			}
		}
	})
}
