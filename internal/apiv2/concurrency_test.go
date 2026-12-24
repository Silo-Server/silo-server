package apiv2

import (
	"net/http"
	"strings"
	"testing"
)

// These probes exercise conditional-header handling through the real router.

func guardedHandler(t *testing.T) (http.Handler, *guardedProbeStore) {
	t.Helper()
	store := newGuardedProbeStore()
	return NewHandler(Dependencies{testRegister: registerGuardedProbes(store)}), store
}

func TestGuardedProbeConditionalRead(t *testing.T) {
	h, _ := guardedHandler(t)
	current := RenderETag(guardedProbeScope, "a", 1)
	rec := do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", nil)
	if rec.Code != http.StatusOK || rec.Header().Get("ETag") != current.String() || !strings.Contains(rec.Body.String(), `"alpha"`) {
		t.Fatalf("plain read: %d etag %q body %s", rec.Code, rec.Header().Get("ETag"), rec.Body.String())
	}
	for _, field := range []string{current.String(), "W/" + current.String(), RenderETag(guardedProbeScope, "a", 7).String() + ", " + current.String(), "*"} {
		rec = do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", map[string]string{"If-None-Match": field})
		if rec.Code != http.StatusNotModified {
			t.Fatalf("If-None-Match %q: status %d body %s", field, rec.Code, rec.Body.String())
		}
		if rec.Body.Len() != 0 || rec.Header().Get("ETag") != current.String() || rec.Header().Get("Content-Type") != "" {
			t.Fatalf("If-None-Match %q: body %q etag %q ct %q", field, rec.Body.String(), rec.Header().Get("ETag"), rec.Header().Get("Content-Type"))
		}
		if requestIDHeader(rec) == "" {
			t.Fatal("304 lacks X-Request-ID")
		}
	}
	rec = do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", map[string]string{"If-None-Match": RenderETag(guardedProbeScope, "a", 7).String()})
	if rec.Code != http.StatusOK || rec.Body.Len() == 0 || rec.Header().Get("ETag") != current.String() {
		t.Fatalf("non-matching read: %d %q", rec.Code, rec.Body.String())
	}
	rec = do(t, h, http.MethodGet, "/api/v2/probe/guarded/a", "", map[string]string{"If-None-Match": "not-a-tag"})
	p := requireProblem(t, rec, TypeMalformedRequest)
	if strings.Contains(rec.Body.String(), "not-a-tag") {
		t.Fatalf("value echoed: %s", rec.Body.String())
	}
	if len(p.Errors) != 1 || p.Errors[0].Location != "header.If-None-Match" {
		t.Fatalf("errors = %+v", p.Errors)
	}
}

// TestGuardedProbeIfNoneMatchAfterIfMatch: RFC 9110 13.2.2 evaluates
// If-None-Match after If-Match succeeds; on a mutation a match (or "*") is
// 412 with the current ETag, and the resource is untouched.
func TestGuardedProbeIfNoneMatchAfterIfMatch(t *testing.T) {
	h, store := guardedHandler(t)
	current := RenderETag(guardedProbeScope, "a", 1).String()
	for _, none := range []string{current, "W/" + current, "*", `"other", ` + current} {
		rec := do(t, h, http.MethodPut, "/api/v2/probe/guarded/a", `{"name":"beta"}`, map[string]string{"If-Match": current, "If-None-Match": none})
		requireProblem(t, rec, TypePreconditionFailed)
		if got := rec.Header().Get("ETag"); got != current {
			t.Fatalf("If-None-Match %q: 412 ETag = %q", none, got)
		}
		if row, _ := store.Get("a"); row.Name != "alpha" || row.Version != 1 {
			t.Fatalf("If-None-Match %q: resource changed: %+v", none, row)
		}
	}
	// A non-matching If-None-Match lets the mutation through.
	rec := do(t, h, http.MethodPut, "/api/v2/probe/guarded/a", `{"name":"beta"}`, map[string]string{"If-Match": current, "If-None-Match": RenderETag(guardedProbeScope, "a", 99).String()})
	if rec.Code != http.StatusOK {
		t.Fatalf("non-matching If-None-Match: status %d body %s", rec.Code, rec.Body.String())
	}
	// A stale If-Match is reported before If-None-Match is looked at.
	rec = do(t, h, http.MethodPut, "/api/v2/probe/guarded/a", `{"name":"gamma"}`, map[string]string{"If-Match": current, "If-None-Match": "*"})
	p := requireProblem(t, rec, TypePreconditionFailed)
	if strings.Contains(p.Detail, "If-None-Match") {
		t.Fatalf("If-Match should be evaluated first: %q", p.Detail)
	}
	// The same order holds on a guarded DELETE: a matching If-None-Match
	// (or "*") after a current If-Match is 412 and the resource survives.
	h, store = guardedHandler(t)
	for _, none := range []string{current, "*"} {
		rec = do(t, h, http.MethodDelete, "/api/v2/probe/guarded/a", "", map[string]string{"If-Match": current, "If-None-Match": none})
		requireProblem(t, rec, TypePreconditionFailed)
		if _, exists := store.Get("a"); !exists {
			t.Fatalf("If-None-Match %q: resource deleted despite the second precondition", none)
		}
	}
	// Malformed If-None-Match after a passing If-Match is 400.
	rec = do(t, h, http.MethodPut, "/api/v2/probe/guarded/a", `{"name":"gamma"}`, map[string]string{"If-Match": "*", "If-None-Match": "not-a-tag"})
	requireProblem(t, rec, TypeMalformedRequest)
}
