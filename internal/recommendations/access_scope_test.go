package recommendations

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

type fakeScopeResolver struct {
	scope access.Scope
	err   error
	got   []access.ResolveInput
}

func (f *fakeScopeResolver) Resolve(_ context.Context, input access.ResolveInput) (access.Scope, error) {
	f.got = append(f.got, input)
	return f.scope, f.err
}

// The build filter is the request filter: the resolved scope's libraries,
// hidden libraries, maturity limits and playback-quality ceiling, resolved
// without a PIN check.
func TestProfileAccessFilterUsesTheResolvedScope(t *testing.T) {
	resolver := &fakeScopeResolver{scope: access.Scope{
		AllowedLibraryIDs:  []int{3, 8},
		DisabledLibraryIDs: []int{5},
		MaturityLimits: access.MaturityLimits{
			MaxContentRating:    "PG",
			AllowUnratedContent: true,
			MaxAdvisoryAge:      10,
			RequireAdvisoryAge:  true,
		},
		MaxPlaybackQuality: "720p",
	}}
	// The store says something else; the resolver wins.
	store := &fakeSignalStore{profile: nil}
	engine := (&Engine{storeProvider: fakeSignalProvider{store: store}}).WithScopeResolver(resolver)

	filter, err := engine.profileAccessFilter(context.Background(), 7, "p1")
	if err != nil {
		t.Fatalf("profileAccessFilter: %v", err)
	}
	if len(resolver.got) != 1 || resolver.got[0] != (access.ResolveInput{UserID: 7, ProfileID: "p1", SkipPINVerification: true}) {
		t.Fatalf("resolve input = %+v, want user 7 profile p1 without a PIN check", resolver.got)
	}
	if filter.UserID != 7 || filter.ProfileID != "p1" {
		t.Fatalf("filter identity = %d/%q", filter.UserID, filter.ProfileID)
	}
	if !slices.Equal(filter.AllowedLibraryIDs, []int{3, 8}) || !slices.Equal(filter.DisabledLibraryIDs, []int{5}) {
		t.Fatalf("libraries = allowed %v disabled %v, want [3 8] and [5]", filter.AllowedLibraryIDs, filter.DisabledLibraryIDs)
	}
	if !reflect.DeepEqual(filter.MaturityLimits, resolver.scope.MaturityLimits) {
		t.Fatalf("maturity limits = %+v, want %+v", filter.MaturityLimits, resolver.scope.MaturityLimits)
	}
	// Reads leave out movies with no version within the ceiling, so rows are
	// built without them too and keep their length.
	if filter.MaxPlaybackQuality != "720p" {
		t.Fatalf("MaxPlaybackQuality = %q, want the scope's 720p", filter.MaxPlaybackQuality)
	}
}

// A profile whose scope cannot be resolved gets no rows built under a guessed
// scope: the build stops and counts a failure, so the refresh is retried and
// the cached rows stay. A profile that no longer exists is skipped quietly.
func TestCacheUserRowsSkipsAProfileWhoseScopeIsUnknown(t *testing.T) {
	for _, tc := range []struct {
		name       string
		err        error
		wantFailed int
	}{
		{name: "resolve error", err: errors.New("access group store down"), wantFailed: 1},
		{name: "deleted profile", err: access.ErrProfileNotFound, wantFailed: 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resolver := &fakeScopeResolver{err: tc.err}
			w := newJobTestWorker(&fakeLocker{}, nil)
			w.engine = (&Engine{}).WithScopeResolver(resolver)

			// A nil repo proves nothing is read or written past the scope.
			built := w.cacheUserRows(context.Background(), nil, 7, "p1", cacheExpiry(time.Now()))
			if built.failed != tc.wantFailed || built.cached != 0 {
				t.Fatalf("build = %+v, want %d failed and nothing cached", built, tc.wantFailed)
			}
		})
	}
}

// Without a resolver the build falls back to the profile's own limits and
// fails closed: an unreadable profile is an error, not an unrestricted scope,
// and restrictions with no library allowed admit none.
func TestProfileAccessFilterFallbackFailsClosed(t *testing.T) {
	engine := &Engine{storeProvider: fakeSignalProvider{store: &fakeSignalStore{}}}
	if _, err := engine.profileAccessFilter(context.Background(), 7, "gone"); !errors.Is(err, access.ErrProfileNotFound) {
		t.Fatalf("missing profile: err = %v, want ErrProfileNotFound", err)
	}

	restricted := &userstore.Profile{ID: "p1", LibraryRestrictionsEnabled: true}
	engine = &Engine{storeProvider: fakeSignalProvider{store: &fakeSignalStore{profile: restricted}}}
	filter, err := engine.profileAccessFilter(context.Background(), 7, "p1")
	if err != nil {
		t.Fatal(err)
	}
	if filter.AllowedLibraryIDs == nil || len(filter.AllowedLibraryIDs) != 0 {
		t.Fatalf("AllowedLibraryIDs = %#v, want an empty allow-list", filter.AllowedLibraryIDs)
	}
}

type recordingAccountsMarker struct {
	mu          sync.Mutex
	got         [][]int
	generations []int64
	all         int
}

func (m *recordingAccountsMarker) MarkAccountsStale(_ context.Context, userIDs []int) (int64, error) {
	m.got = append(m.got, userIDs)
	return int64(len(userIDs)), nil
}

func (m *recordingAccountsMarker) MarkAllProfilesStale(context.Context) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.all++
	return 0, nil
}

func (m *recordingAccountsMarker) allMarks() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.all
}

func (m *recordingAccountsMarker) MarkAllProfilesStaleForPolicy(_ context.Context, generation int64) (int64, error) {
	m.generations = append(m.generations, generation)
	return 0, nil
}

// An account-wide access change marks the accounts' profiles stale in one
// call and queues nothing: the stale sweep rebuilds them, however many there
// are.
func TestNotifyAccountsScopeChangedMarksWithoutRefreshing(t *testing.T) {
	w, _ := newRefreshTestWorker()
	marker := &recordingAccountsMarker{}
	w.accountsMarker = marker

	w.NotifyAccountsScopeChanged(t.Context(), []int{3, 4})
	if len(marker.got) != 1 || !slices.Equal(marker.got[0], []int{3, 4}) {
		t.Fatalf("marks = %v, want one for accounts [3 4]", marker.got)
	}
	assertNothingQueued(t, w, "after an account scope change")

	var nilWorker *Worker
	nilWorker.NotifyAccountsScopeChanged(t.Context(), []int{3}) // recommendations disabled
}

// A change to access.unrated_content marks every profile stale at once, and
// again after the other servers' cached copy of the setting has expired.
func TestNotifyUnratedContentChangedMarksTwice(t *testing.T) {
	w, _ := newRefreshTestWorker()
	marker := &recordingAccountsMarker{}
	w.accountsMarker = marker

	w.NotifyUnratedContentChanged(t.Context(), 10*time.Millisecond)
	if n := marker.allMarks(); n != 1 {
		t.Fatalf("marks right after the change = %d, want 1", n)
	}
	deadline := time.Now().Add(5 * time.Second)
	for marker.allMarks() < 2 {
		if time.Now().After(deadline) {
			t.Fatal("no second mark after the settle delay")
		}
		time.Sleep(5 * time.Millisecond)
	}
	assertNothingQueued(t, w, "after an unrated content change")

	var nilWorker *Worker
	nilWorker.NotifyUnratedContentChanged(t.Context(), time.Millisecond) // recommendations disabled
}

// A policy change marks every profile stale, for its generation, in one
// call and queues nothing.
func TestNotifyPolicyChangedMarksEveryProfileWithoutRefreshing(t *testing.T) {
	w, _ := newRefreshTestWorker()
	marker := &recordingAccountsMarker{}
	w.accountsMarker = marker

	w.NotifyPolicyChanged(t.Context(), 9)
	if !slices.Equal(marker.generations, []int64{9}) {
		t.Fatalf("whole-server marks = %v, want one for generation 9", marker.generations)
	}
	assertNothingQueued(t, w, "after a policy change")

	var nilWorker *Worker
	nilWorker.NotifyPolicyChanged(t.Context(), 9) // recommendations disabled
}

// Highly Rated's cached title counts follow the playback-quality ceiling and
// the viewer libraries it counts files from: both change which movies count.
func TestTitleCountKeySeparatesPlaybackQualityScopes(t *testing.T) {
	uncapped := catalog.AccessFilter{AllowedLibraryIDs: []int{1}}
	capped := catalog.AccessFilter{AllowedLibraryIDs: []int{1}, MaxPlaybackQuality: "1080p"}
	if titleCountKey(uncapped) == titleCountKey(capped) {
		t.Error("capped and uncapped viewers share title counts")
	}
	wider := catalog.AccessFilter{AllowedLibraryIDs: []int{1, 2}, MaxPlaybackQuality: "1080p"}
	if titleCountKey(capped.WithLibraryScope([]int{1})) == titleCountKey(wider.WithLibraryScope([]int{1})) {
		t.Error("viewers counting files from different libraries share title counts")
	}
}
