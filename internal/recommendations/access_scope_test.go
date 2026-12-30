package recommendations

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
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
