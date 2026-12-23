package apiv2

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestPatchWatchedEndpoint(t *testing.T) {
	watch := &fakeWatch{}
	deps, _ := libraryDeps(t)
	deps.Watch = watch
	handler := newTestHandler(t, deps)
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	// Capability flag advertised on GET /api/v2/progress/capabilities.
	capRec := do(t, handler, http.MethodGet, Prefix+"/progress/capabilities", "", viewer)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, want 200; body=%s", capRec.Code, capRec.Body.String())
	}
	var caps map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatalf("decode capabilities: %v", err)
	}
	if caps["batch_watched"] != true {
		t.Fatalf("batch_watched = %v, want true", caps["batch_watched"])
	}

	// Empty payload -> 422.
	rec := do(t, handler, http.MethodPatch, Prefix+"/watched", `{}`, viewer)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty body status = %d, want 422; body=%s", rec.Code, rec.Body.String())
	}

	// Duplicate IDs -> 422.
	rec = do(t, handler, http.MethodPatch, Prefix+"/watched", `{"watched":["movie:heat-1995","movie:heat-1995"]}`, viewer)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("duplicate status = %d, want 422", rec.Code)
	}

	// Direct overlap -> 422.
	rec = do(t, handler, http.MethodPatch, Prefix+"/watched", `{"watched":["movie:heat-1995"],"unwatched":["movie:heat-1995"]}`, viewer)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("overlap status = %d, want 422", rec.Code)
	}

	// Combined > 100 -> 422.
	var watchedList, unwatchedList []string
	for i := range 60 {
		watchedList = append(watchedList, `"w-`+strconv.Itoa(i)+`"`)
		unwatchedList = append(unwatchedList, `"u-`+strconv.Itoa(i)+`"`)
	}
	overCap := `{"watched":[` + strings.Join(watchedList, ",") + `],"unwatched":[` + strings.Join(unwatchedList, ",") + `]}`
	rec = do(t, handler, http.MethodPatch, Prefix+"/watched", overCap, viewer)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("over 100 status = %d, want 422", rec.Code)
	}

	// Ebook -> 422.
	rec = do(t, handler, http.MethodPatch, Prefix+"/watched", `{"watched":["ebook:dune"]}`, viewer)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("ebook status = %d, want 422; body=%s", rec.Code, rec.Body.String())
	}

	// Missing item -> 404.
	rec = do(t, handler, http.MethodPatch, Prefix+"/watched", `{"watched":["movie:missing"]}`, viewer)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("missing status = %d, want 404", rec.Code)
	}

	// Valid mixed request -> 204 No Content.
	rec = do(t, handler, http.MethodPatch, Prefix+"/watched", `{"watched":["movie:heat-1995"],"unwatched":["series:heat"]}`, viewer)
	if rec.Code != http.StatusNoContent {
		t.Fatalf("valid mixed status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if len(watch.marks) != 2 || !watch.marks[0].played || watch.marks[1].played {
		t.Fatalf("unexpected recorded marks: %+v", watch.marks)
	}
}
