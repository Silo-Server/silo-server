package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// profileTag is the validator the profile's editor reads with its rows.
func (w *homeRowsWalk) profileTag() string {
	w.t.Helper()
	rec := do(w.t, w.h, http.MethodGet, Prefix+"/tv/home-rows?editing=true", "", w.viewer())
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") == "" {
		w.t.Fatalf("the editor's read: %d, ETag %q", rec.Code, rec.Header().Get("ETag"))
	}
	return rec.Header().Get("ETag")
}

// racingAdminWrite is the routes' service with another administrator's write
// landing between a write's read and its save, the first time.
type racingAdminWrite struct {
	TVHomeRowsService
	race func()
}

func (s *racingAdminWrite) SaveAdminHomeRows(ctx context.Context, revision string, rows []tv.HomeRow) error {
	if s.race != nil {
		race := s.race
		s.race = nil
		race()
	}
	return s.TVHomeRowsService.SaveAdminHomeRows(ctx, revision, rows)
}

// The profile's rows are written over what it read, as the administrator's
// are: no write without If-Match, a stale one refused with the validator the
// rows have now, and a write naming one row twice refused as invalid. A
// write the administrator loses to another is refused with the validator of
// the rows as they are now, and `If-Match: *` tries again. A profile that may
// not watch live TV writes nothing.
func TestOnNowRowWritesAreGuardedDB(t *testing.T) {
	w := newHomeRowsWalk(t)
	admin := bearer(adminToken)
	tag, _ := w.adminRows()
	rows := map[string]any{"items": []map[string]any{
		{"title": "Guarded " + w.suffix, "source": "favorites", "item_limit": 12, "after": w.first, "enabled": true}}}
	if code := w.send(http.MethodPut, Prefix+"/admin/tv/home-rows", rows, with(admin, "If-Match", tag)); code != http.StatusOK {
		t.Fatalf("the administrator's write: %d", code)
	}
	tag, saved := w.adminRows()
	adminRow := saved[0].ID

	mine := map[string]any{"items": []map[string]any{
		{"own": true, "title": "Mine " + w.suffix, "source": "favorites", "item_limit": 8, "after": w.second}}}
	if code := w.send(http.MethodPut, Prefix+"/tv/home-rows", mine, w.viewer()); code != http.StatusPreconditionRequired {
		t.Errorf("a profile's write without If-Match: %d, want 428", code)
	}
	read := w.profileTag()
	if code := w.send(http.MethodPut, Prefix+"/tv/home-rows", mine, with(w.viewer(), "If-Match", read)); code != http.StatusNoContent {
		t.Fatalf("a profile's write over what it read: %d", code)
	}
	rec := do(t, w.h, http.MethodPut, Prefix+"/tv/home-rows", `{"items":[]}`, with(w.viewer(), "If-Match", read))
	if rec.Code != http.StatusPreconditionFailed || rec.Header().Get("ETag") != w.profileTag() {
		t.Errorf("a write over a stale read: %d with ETag %q, want 412 with the rows' validator now", rec.Code, rec.Header().Get("ETag"))
	}

	twice := map[string]any{"items": []map[string]any{
		{"id": adminRow, "own": false, "after": w.first, "hidden": false},
		{"id": adminRow, "own": false, "after": w.second, "hidden": true}}}
	if code := w.send(http.MethodPut, Prefix+"/tv/home-rows", twice, with(w.viewer(), "If-Match", w.profileTag())); code != http.StatusUnprocessableEntity {
		t.Errorf("a profile's write naming a row twice: %d, want 422", code)
	}
	twiceAdmin := map[string]any{"items": []map[string]any{
		{"id": adminRow, "title": "First", "source": "favorites", "item_limit": 10, "after": nil, "enabled": true},
		{"id": adminRow, "title": "Second", "source": "favorites", "item_limit": 10, "after": nil, "enabled": true}}}
	if code := w.send(http.MethodPut, Prefix+"/admin/tv/home-rows", twiceAdmin, with(admin, "If-Match", tag)); code != http.StatusUnprocessableEntity {
		t.Errorf("an administrator's write naming a row twice: %d, want 422", code)
	}

	// Another administrator writes between this write's read and its save.
	racing := &racingAdminWrite{TVHomeRowsService: w.homeRows}
	w.serve(racing)
	other := func() {
		now, err := w.homeRows.Store.AdminHomeRows(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		now[0].Title = "Changed meanwhile"
		if err := w.homeRows.Store.ReplaceAdminHomeRows(t.Context(), tv.HomeRowsRevision(now), now); err != nil {
			t.Fatal(err)
		}
	}
	racing.race = other
	rec = do(t, w.h, http.MethodPut, Prefix+"/admin/tv/home-rows", jsonOf(t, rows), with(admin, "If-Match", tag))
	current, _ := w.adminRows()
	if rec.Code != http.StatusPreconditionFailed || rec.Header().Get("ETag") != current {
		t.Errorf("a write that lost a race: %d with ETag %q, want 412 with %q", rec.Code, rec.Header().Get("ETag"), current)
	}
	racing.race = other
	if code := w.send(http.MethodPut, Prefix+"/admin/tv/home-rows", rows, with(admin, "If-Match", "*")); code != http.StatusOK {
		t.Errorf("an overwrite (If-Match: *) that lost a race: %d, want it tried again and taken", code)
	}

	// A profile that may not watch live TV writes nothing.
	*w.liveTV = false
	if code := w.send(http.MethodPut, Prefix+"/tv/home-rows", mine, with(w.viewer(), "If-Match", w.profileTag())); code != http.StatusForbidden {
		t.Errorf("a write by a profile without live TV: %d, want 403", code)
	}
	if code := w.send(http.MethodDelete, Prefix+"/tv/home-rows", nil, w.viewer()); code != http.StatusForbidden {
		t.Errorf("a reset by a profile without live TV: %d, want 403", code)
	}
}

func jsonOf(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// hasRows answers HasHomeRows as told.
type hasRows struct {
	TVHomeRowsService
	has bool
}

func (s hasRows) HasHomeRows(context.Context, int, string) (bool, error) { return s.has, nil }

// The TV capabilities say whether the profile may have On Now rows, so a
// client with none reads nothing more for Home.
func TestTVCapabilitiesSayWhetherThereAreOnNowRowsDB(t *testing.T) {
	w := newHomeRowsWalk(t)
	for _, has := range []bool{false, true} {
		w.serve(hasRows{TVHomeRowsService: w.homeRows, has: has})
		rec := do(t, w.h, http.MethodGet, Prefix+"/tv/capabilities", "", w.viewer())
		var body struct {
			HomeRows *bool `json:"home_rows"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("capabilities: %d (%v)", rec.Code, err)
		}
		if body.HomeRows == nil || *body.HomeRows != has {
			t.Errorf("home_rows %v, want %v", body.HomeRows, has)
		}
	}
}

// The profile's validator covers the administrator's rows it is shown too: a
// row the administrator moves or adds after the profile read makes the
// profile's save over that read a 412, not a write that pins the row back.
func TestTheProfilesValidatorCoversTheAdministratorsRowsDB(t *testing.T) {
	w := newHomeRowsWalk(t)
	admin := bearer(adminToken)
	tag, _ := w.adminRows()
	if code := w.send(http.MethodPut, Prefix+"/admin/tv/home-rows", map[string]any{"items": []map[string]any{
		{"title": "Moving " + w.suffix, "source": "favorites", "item_limit": 10, "after": w.first, "enabled": true}}}, with(admin, "If-Match", tag)); code != http.StatusOK {
		t.Fatalf("seed: %d", code)
	}
	tag, saved := w.adminRows()
	read := w.profileTag()
	if code := w.send(http.MethodPut, Prefix+"/admin/tv/home-rows", map[string]any{"items": []map[string]any{
		{"id": saved[0].ID, "title": "Moving " + w.suffix, "source": "favorites", "item_limit": 10, "after": w.second, "enabled": true}}}, with(admin, "If-Match", tag)); code != http.StatusOK {
		t.Fatalf("move: %d", code)
	}
	if now := w.profileTag(); now == read {
		t.Error("the profile's validator did not change when the administrator moved a row it is shown")
	}
	stale := map[string]any{"items": []map[string]any{{"id": saved[0].ID, "own": false, "after": w.first, "hidden": false}}}
	if code := w.send(http.MethodPut, Prefix+"/tv/home-rows", stale, with(w.viewer(), "If-Match", read)); code != http.StatusPreconditionFailed {
		t.Errorf("a save over the read before the move: %d, want 412", code)
	}
}

// The capabilities' home_rows counts only rows the profile is shown: one of
// the administrator's it is not shown says nothing, not even that it exists.
func TestHomeRowsIsAboutWhatTheProfileIsShownDB(t *testing.T) {
	w := newHomeRowsWalk(t)
	admin := bearer(adminToken)
	homeRows := func() bool {
		t.Helper()
		rec := do(t, w.h, http.MethodGet, Prefix+"/tv/capabilities", "", w.viewer())
		var body struct {
			HomeRows bool `json:"home_rows"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil || rec.Code != http.StatusOK {
			t.Fatalf("capabilities: %d (%v)", rec.Code, err)
		}
		return body.HomeRows
	}
	tag, _ := w.adminRows()
	if code := w.send(http.MethodPut, Prefix+"/admin/tv/home-rows", map[string]any{"items": []map[string]any{
		{"title": "Unseen " + w.suffix, "source": "group", "group": "Kept from you", "item_limit": 10, "after": nil, "enabled": true}}}, with(admin, "If-Match", tag)); code != http.StatusOK {
		t.Fatalf("seed: %d", code)
	}
	if homeRows() {
		t.Error("home_rows true with only a row the profile is not shown")
	}
	tag, _ = w.adminRows()
	if code := w.send(http.MethodPut, Prefix+"/admin/tv/home-rows", map[string]any{"items": []map[string]any{
		{"title": "Seen " + w.suffix, "source": "favorites", "item_limit": 10, "after": nil, "enabled": true}}}, with(admin, "If-Match", tag)); code != http.StatusOK {
		t.Fatalf("seed: %d", code)
	}
	if !homeRows() {
		t.Error("home_rows false with a row the profile is shown")
	}
}
