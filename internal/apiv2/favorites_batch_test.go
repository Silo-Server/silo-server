package apiv2

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestPatchFavoritesEndpoint(t *testing.T) {
	lists := &fakePersonalLists{missing: map[string]bool{"movie:missing": true}}
	deps, _ := libraryDeps(t)
	deps.PersonalLists = lists
	handler := newTestHandler(t, deps)
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	capRec := do(t, handler, http.MethodGet, Prefix+"/capabilities/personal-lists", "", viewer)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, want 200", capRec.Code)
	}
	var caps map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	if caps["batch_favorites"] != true {
		t.Fatalf("batch_favorites = %v, want true", caps["batch_favorites"])
	}

	if rec := do(t, handler, http.MethodPatch, Prefix+"/favorites", `{}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty status = %d, want 422", rec.Code)
	}
	if rec := do(t, handler, http.MethodPatch, Prefix+"/favorites", `{"add":["m1","m1"]}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("dup status = %d, want 422", rec.Code)
	}
	if rec := do(t, handler, http.MethodPatch, Prefix+"/favorites", `{"add":["m1"],"remove":["m1"]}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("overlap status = %d, want 422", rec.Code)
	}

	var adds, removes []string
	for i := range 60 {
		adds = append(adds, `"a-`+strconv.Itoa(i)+`"`)
		removes = append(removes, `"r-`+strconv.Itoa(i)+`"`)
	}
	overCap := `{"add":[` + strings.Join(adds, ",") + `],"remove":[` + strings.Join(removes, ",") + `]}`
	if rec := do(t, handler, http.MethodPatch, Prefix+"/favorites", overCap, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("over 100 status = %d, want 422", rec.Code)
	}

	if rec := do(t, handler, http.MethodPatch, Prefix+"/favorites", `{"add":["movie:missing"]}`, viewer); rec.Code != http.StatusNotFound {
		t.Fatalf("missing add status = %d, want 404", rec.Code)
	}

	if rec := do(t, handler, http.MethodPatch, Prefix+"/favorites", `{"add":["movie:heat-1995"],"remove":["movie:old"]}`, viewer); rec.Code != http.StatusNoContent {
		t.Fatalf("valid patch status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if len(lists.favorites) != 1 || lists.favorites[0].MediaItemID != "movie:heat-1995" {
		t.Fatalf("unexpected favorites: %+v", lists.favorites)
	}
}
