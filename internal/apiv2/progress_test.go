package apiv2

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

func progressRows() []userstore.WatchProgress {
	return []userstore.WatchProgress{
		{ProfileID: "p-owner", MediaItemID: "movie-8f2c1a", PositionSeconds: 1325.5, DurationSeconds: 5400, UpdatedAt: "2026-01-02T03:04:05Z"},
		{ProfileID: "p-owner", MediaItemID: "episode-1b2c3d", PositionSeconds: 0, DurationSeconds: 2600, Completed: true, UpdatedAt: "2026-01-01T00:00:00Z"},
		{ProfileID: "p-other", MediaItemID: "movie-ffffff", PositionSeconds: 1, UpdatedAt: "2026-01-01T00:00:00Z"},
	}
}

type progressPage struct {
	Items []struct {
		MediaItemID string  `json:"media_item_id"`
		Position    float64 `json:"position_seconds"`
		UpdatedAt   string  `json:"updated_at"`
	} `json:"items"`
	Page struct {
		NextCursor string `json:"next_cursor"`
		HasMore    bool   `json:"has_more"`
	} `json:"page"`
}

func decodeProgress(t *testing.T, rec interface{ String() string }) progressPage {
	t.Helper()
	var page progressPage
	if err := json.Unmarshal([]byte(rec.String()), &page); err != nil {
		t.Fatalf("decode: %v: %s", err, rec.String())
	}
	return page
}

// policyResolver is fakeResolver with a mutable access policy, so a test can
// change what the viewer may see between two pages.
type policyResolver struct{ scope *access.Scope }

func (r policyResolver) Resolve(ctx context.Context, in access.ResolveInput) (access.Scope, error) {
	scope, err := fakeResolver{}.Resolve(ctx, in)
	if err != nil {
		return scope, err
	}
	scope.AllowedLibraryIDs = r.scope.AllowedLibraryIDs
	scope.LibrariesRestricted = r.scope.LibrariesRestricted
	scope.DisabledLibraryIDs = r.scope.DisabledLibraryIDs
	scope.MaxContentRating = r.scope.MaxContentRating
	scope.AllowUnratedContent = r.scope.AllowUnratedContent
	scope.PolicyRevision = r.scope.PolicyRevision
	return scope, nil
}

// TestListProgressCursorBoundToViewerPolicy: the listing is access-filtered,
// so a cursor minted under one policy is refused once the policy changes;
// otherwise rows that became visible before the key would be skipped.
func TestListProgressCursorBoundToViewerPolicy(t *testing.T) {
	policy := &access.Scope{AllowedLibraryIDs: []int{3, 1}, PolicyRevision: 7, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}
	deps := pilotDeps(&fakeProgress{entries: progressRows()}, nil)
	deps.ViewerAccess = apimw.NewViewerAccessMiddleware(policyResolver{scope: policy})
	h := newTestHandler(t, deps)
	owner := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	rec := do(t, h, http.MethodGet, "/api/v2/progress?limit=1", "", owner)
	first := decodeProgress(t, rec.Body)
	if rec.Code != 200 || !first.Page.HasMore || first.Page.NextCursor == "" {
		t.Fatalf("%d %s", rec.Code, rec.Body.String())
	}
	next := "/api/v2/progress?limit=1&cursor=" + url.QueryEscape(first.Page.NextCursor)

	// Same policy (order of the allowlist is irrelevant): the cursor works.
	policy.AllowedLibraryIDs = []int{1, 3}
	if rec := do(t, h, http.MethodGet, next, "", owner); rec.Code != 200 {
		t.Fatalf("unchanged policy: %d %s", rec.Code, rec.Body.String())
	}
	for name, change := range map[string]func(){
		"allowed libraries":  func() { policy.AllowedLibraryIDs = []int{1, 3, 5} },
		"disabled libraries": func() { policy.DisabledLibraryIDs = []int{2} },
		"content rating":     func() { policy.MaxContentRating = "R" },
		"policy revision":    func() { policy.PolicyRevision = 8 },
	} {
		*policy = access.Scope{AllowedLibraryIDs: []int{1, 3}, PolicyRevision: 7, MaturityLimits: access.MaturityLimits{MaxContentRating: "PG-13"}}
		change()
		requireProblem(t, do(t, h, http.MethodGet, next, "", owner), TypeInvalidCursor)
		// A fresh first page under the new policy paginates again.
		rec := do(t, h, http.MethodGet, "/api/v2/progress?limit=1", "", owner)
		page := decodeProgress(t, rec.Body)
		if rec.Code != 200 || page.Page.NextCursor == "" {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
		if rec := do(t, h, http.MethodGet, "/api/v2/progress?limit=1&cursor="+url.QueryEscape(page.Page.NextCursor), "", owner); rec.Code != 200 {
			t.Fatalf("%s: reissued cursor: %d %s", name, rec.Code, rec.Body.String())
		}
	}

	// Widening from "restricted to nothing" to "unrestricted" is a policy
	// change even when the store keeps the PolicyRevision: an empty
	// allowlist and a nil one are different policies, as is the restriction
	// flag on its own.
	for name, tc := range map[string]struct{ before, after access.Scope }{
		"restricted-empty to unrestricted": {
			before: access.Scope{AllowedLibraryIDs: []int{}, LibrariesRestricted: true},
			after:  access.Scope{AllowedLibraryIDs: nil, LibrariesRestricted: false},
		},
		"empty versus nil allowlist": {
			before: access.Scope{AllowedLibraryIDs: []int{}},
			after:  access.Scope{AllowedLibraryIDs: nil},
		},
		"restriction flag alone": {
			before: access.Scope{AllowedLibraryIDs: []int{1}, LibrariesRestricted: true},
			after:  access.Scope{AllowedLibraryIDs: []int{1}, LibrariesRestricted: false},
		},
	} {
		apply := func(s access.Scope) {
			policy.AllowedLibraryIDs, policy.LibrariesRestricted = s.AllowedLibraryIDs, s.LibrariesRestricted
			policy.DisabledLibraryIDs, policy.MaxContentRating, policy.PolicyRevision = nil, "PG-13", 7
		}
		apply(tc.before)
		rec := do(t, h, http.MethodGet, "/api/v2/progress?limit=1", "", owner)
		page := decodeProgress(t, rec.Body)
		if rec.Code != 200 || page.Page.NextCursor == "" {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
		next := "/api/v2/progress?limit=1&cursor=" + url.QueryEscape(page.Page.NextCursor)
		if rec := do(t, h, http.MethodGet, next, "", owner); rec.Code != 200 {
			t.Fatalf("%s: same policy: %d %s", name, rec.Code, rec.Body.String())
		}
		apply(tc.after)
		requireProblem(t, do(t, h, http.MethodGet, next, "", owner), TypeInvalidCursor)
	}
}
