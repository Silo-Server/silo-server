package apiv2

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestPatchRatingsEndpoint(t *testing.T) {
	ratings := &fakeRatings{hidden: map[string]bool{"movie:hidden": true}}
	deps := ratingsDeps(ratings)
	handler := newTestHandler(t, deps)
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	capRec := do(t, handler, http.MethodGet, Prefix+"/capabilities/ratings", "", viewer)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, want 200", capRec.Code)
	}
	var caps map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	if caps["batch_ratings"] != true {
		t.Fatalf("batch_ratings = %v, want true", caps["batch_ratings"])
	}

	if rec := do(t, handler, http.MethodPatch, Prefix+"/ratings", `{}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty status = %d, want 422", rec.Code)
	}
	if rec := do(t, handler, http.MethodPatch, Prefix+"/ratings", `{"set":[{"item_id":"m1","rating":11}]}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("out-of-range rating status = %d, want 422", rec.Code)
	}
	if rec := do(t, handler, http.MethodPatch, Prefix+"/ratings", `{"set":[{"item_id":"m1","rating":7}],"remove":["m1"]}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("overlap status = %d, want 422", rec.Code)
	}

	var sets, removes []string
	for i := range 60 {
		sets = append(sets, `{"item_id":"s-`+strconv.Itoa(i)+`","rating":8}`)
		removes = append(removes, `"r-`+strconv.Itoa(i)+`"`)
	}
	overCap := `{"set":[` + strings.Join(sets, ",") + `],"remove":[` + strings.Join(removes, ",") + `]}`
	if rec := do(t, handler, http.MethodPatch, Prefix+"/ratings", overCap, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("over 100 status = %d, want 422", rec.Code)
	}

	if rec := do(t, handler, http.MethodPatch, Prefix+"/ratings", `{"set":[{"item_id":"movie:hidden","rating":8}]}`, viewer); rec.Code != http.StatusNotFound {
		t.Fatalf("hidden item status = %d, want 404", rec.Code)
	}

	if rec := do(t, handler, http.MethodPatch, Prefix+"/ratings", `{"set":[{"item_id":"movie:heat-1995","rating":9}],"remove":["movie:old"]}`, viewer); rec.Code != http.StatusNoContent {
		t.Fatalf("valid patch status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if len(ratings.ratings) != 1 || ratings.ratings[0].MediaItemID != "movie:heat-1995" || ratings.ratings[0].Score != 9 {
		t.Fatalf("unexpected ratings: %+v", ratings.ratings)
	}
}
