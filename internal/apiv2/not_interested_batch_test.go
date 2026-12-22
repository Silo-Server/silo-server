package apiv2

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
)

func TestPatchNotInterestedEndpoint(t *testing.T) {
	ni := &fakeNotInterested{missing: map[string]bool{"movie:missing": true}}
	deps, _ := libraryDeps(t)
	deps.NotInterested = ni
	handler := newTestHandler(t, deps)
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	capRec := do(t, handler, http.MethodGet, Prefix+"/capabilities/not-interested", "", viewer)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, want 200", capRec.Code)
	}
	var caps map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	if caps["batch_not_interested"] != true {
		t.Fatalf("batch_not_interested = %v, want true", caps["batch_not_interested"])
	}

	if rec := do(t, handler, http.MethodPatch, Prefix+"/not-interested", `{}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty status = %d, want 422", rec.Code)
	}
	if rec := do(t, handler, http.MethodPatch, Prefix+"/not-interested", `{"add":["episode:s1e1"]}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("episode status = %d, want 422; body=%s", rec.Code, rec.Body.String())
	}
	if rec := do(t, handler, http.MethodPatch, Prefix+"/not-interested", `{"add":["m1"],"remove":["m1"]}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("overlap status = %d, want 422", rec.Code)
	}

	var adds, removes []string
	for i := range 60 {
		adds = append(adds, `"a-`+strconv.Itoa(i)+`"`)
		removes = append(removes, `"r-`+strconv.Itoa(i)+`"`)
	}
	overCap := `{"add":[` + strings.Join(adds, ",") + `],"remove":[` + strings.Join(removes, ",") + `]}`
	if rec := do(t, handler, http.MethodPatch, Prefix+"/not-interested", overCap, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("over 100 status = %d, want 422", rec.Code)
	}

	if rec := do(t, handler, http.MethodPatch, Prefix+"/not-interested", `{"add":["movie:missing"]}`, viewer); rec.Code != http.StatusNotFound {
		t.Fatalf("missing status = %d, want 404", rec.Code)
	}

	if rec := do(t, handler, http.MethodPatch, Prefix+"/not-interested", `{"add":["movie:heat-1995"],"remove":["movie:old"]}`, viewer); rec.Code != http.StatusNoContent {
		t.Fatalf("valid patch status = %d, want 204; body=%s", rec.Code, rec.Body.String())
	}
	if len(ni.marks) != 1 || ni.marks[0].MediaItemID != "movie:heat-1995" {
		t.Fatalf("unexpected marks: %+v", ni.marks)
	}
}
