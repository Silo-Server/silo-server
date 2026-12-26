package handlers

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/ratelimit"
)

type recordingPersonRefreshQueue struct {
	ids []int64
}

func (q *recordingPersonRefreshQueue) Enqueue(id int64, _ *time.Time) {
	q.ids = append(q.ids, id)
}

// matureOnlyPersonRepo stands in for PersonRepository.GetVisible: person 1's
// only credit is a TV-MA title, so a viewer under a rating ceiling cannot see
// them, and every other ID is unknown. Get is left unimplemented so a viewer
// path that bypasses visibility panics.
type matureOnlyPersonRepo struct {
	peopleRepository
	filters []catalog.AccessFilter
}

func (r *matureOnlyPersonRepo) GetVisible(_ context.Context, id int64, filter catalog.AccessFilter) (*models.Person, error) {
	r.filters = append(r.filters, filter)
	if id != 1 || filter.MaxContentRating != "" {
		return nil, pgx.ErrNoRows
	}
	return &models.Person{ID: 1, Name: "Bryan Cranston", Bio: "Actor", TmdbID: "17419", UpdatedAt: time.Now()}, nil
}

// editPersonRepo answers an admin edit: Get with getErr, Update with updateErr
// or with stored, the row as the database holds it.
type editPersonRepo struct {
	peopleRepository
	getErr, updateErr error
	stored            models.Person
}

func (r *editPersonRepo) Get(context.Context, int64) (*models.Person, error) {
	if r.getErr != nil {
		return nil, r.getErr
	}
	return &models.Person{ID: 1, Name: "Before"}, nil
}

func (r *editPersonRepo) Update(context.Context, models.Person) (*models.Person, error) {
	if r.updateErr != nil {
		return nil, r.updateErr
	}
	return &r.stored, nil
}

// An admin edit answers with the stored row, and each store failure with the
// status for its cause; a canceled request is passed on as it is.
func TestUpdateAdminPersonAnswersFromTheStore(t *testing.T) {
	update := func(repo *editPersonRepo, req UpdatePersonRequest) (PersonView, error) {
		return (&PeopleHandler{personRepo: repo}).UpdateAdminPerson(t.Context(), 1, req)
	}
	view, err := update(&editPersonRepo{stored: models.Person{ID: 1, Name: "Stored"}}, UpdatePersonRequest{Name: new("Typed")})
	if err != nil || view.Name != "Stored" {
		t.Fatalf("update = %+v, %v; want the stored row", view, err)
	}

	held := &catalog.PersonExternalIDConflictError{Field: "tmdb_id", HolderID: 42, HolderName: "Chris Evans"}
	for _, tt := range []struct {
		name       string
		repo       editPersonRepo
		status     int
		retryAfter int
		message    string
	}{
		{name: "gone before the read", repo: editPersonRepo{getErr: pgx.ErrNoRows}, status: http.StatusNotFound},
		{name: "gone before the write", repo: editPersonRepo{updateErr: pgx.ErrNoRows}, status: http.StatusNotFound},
		{name: "held ID", repo: editPersonRepo{updateErr: held}, status: http.StatusConflict,
			message: "TMDB ID is already assigned to Chris Evans (ID 42)."},
		{name: "store timeout on read", repo: editPersonRepo{getErr: context.DeadlineExceeded}, status: http.StatusServiceUnavailable, retryAfter: 5},
		{name: "store timeout on write", repo: editPersonRepo{updateErr: context.DeadlineExceeded}, status: http.StatusServiceUnavailable, retryAfter: 5},
		{name: "unexpected", repo: editPersonRepo{updateErr: errors.New("boom")}, status: http.StatusInternalServerError},
	} {
		_, err := update(&tt.repo, UpdatePersonRequest{Name: new("Typed")})
		apiErr, ok := errors.AsType[*APIError](err)
		if !ok || apiErr.Status != tt.status || apiErr.RetryAfter != tt.retryAfter || (tt.message != "" && apiErr.Message != tt.message) {
			t.Errorf("%s: err = %#v, want status %d, retry after %d", tt.name, err, tt.status, tt.retryAfter)
		}
	}

	_, err = update(&editPersonRepo{updateErr: context.Canceled}, UpdatePersonRequest{Name: new("Typed")})
	if _, mapped := errors.AsType[*APIError](err); mapped || !errors.Is(err, context.Canceled) {
		t.Errorf("canceled: err = %#v, want the cancellation itself", err)
	}
	_, err = update(&editPersonRepo{}, UpdatePersonRequest{BirthDate: new("not a date")})
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Field != "birth_date" {
		t.Errorf("bad date: err = %#v, want a birth_date field error", err)
	}
}

// A person the viewer can see through no credit answers what an unknown one
// does, on detail and on refresh, and nothing is queued for them.
func TestHiddenPersonAnswersLikeAnUnknownOne(t *testing.T) {
	repo := &matureOnlyPersonRepo{}
	queue := &recordingPersonRefreshQueue{}
	h := &PeopleHandler{personRepo: repo, refreshQueue: queue, refreshLimiter: ratelimit.NewMemoryLimiter()}
	kid := catalog.AccessFilter{UserID: 5, AllowedLibraryIDs: []int{3}, MaturityLimits: access.MaturityLimits{MaxContentRating: "TV-Y7"}}
	adult := catalog.AccessFilter{UserID: 5, AllowedLibraryIDs: []int{3}}

	notFound := func(name string, err error) {
		t.Helper()
		apiErr, ok := errors.AsType[*APIError](err)
		if !ok || apiErr.Status != http.StatusNotFound {
			t.Fatalf("%s: err = %v, want 404", name, err)
		}
	}
	_, unknownErr := h.Person(t.Context(), 2, true, kid)
	notFound("unknown person", unknownErr)
	_, hiddenErr := h.Person(t.Context(), 1, true, kid)
	notFound("hidden person", hiddenErr)
	if hiddenErr.Error() != unknownErr.Error() {
		t.Fatalf("hidden person answers %q, unknown answers %q", hiddenErr, unknownErr)
	}
	if got := repo.filters[len(repo.filters)-1]; got.MaxContentRating != "TV-Y7" || !slices.Equal(got.AllowedLibraryIDs, []int{3}) {
		t.Fatalf("detail did not pass the viewer's access: %+v", got)
	}
	notFound("hidden refresh", h.RefreshPerson(t.Context(), 5, 1, kid))
	if len(queue.ids) != 0 {
		t.Fatalf("hidden person was queued: %v", queue.ids)
	}

	if _, err := h.Person(t.Context(), 1, false, adult); err != nil {
		t.Fatalf("visible person: %v", err)
	}
	if err := h.RefreshPerson(t.Context(), 5, 1, adult); err != nil || !slices.Equal(queue.ids, []int64{1}) {
		t.Fatalf("visible refresh: %v, queued %v", err, queue.ids)
	}
}
