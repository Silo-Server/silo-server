package profileavatar

import (
	"context"
	"errors"
	"io"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/blobstore/blobstoretest"
)

const (
	testUser    = 7
	testProfile = "p-1"
	testPrefix  = "profile-avatars/7/p-1"
	// flatRef names the legacy flat pair of the test profile.
	flatRef = "upload:profile-avatars/7/p-1/original.webp"
)

var testEpoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

// revOf is a 64-digit lowercase hex revision made of one repeated digit.
func revOf(digit string) string { return strings.Repeat(digit, 64) }

func refFor(rev string) string {
	return "upload:" + artworkkey.AvatarKey(testUser, testProfile, rev, "original")
}

func markerKey(name string) string { return testPrefix + "/retired/" + name }

func setKeys(rev string) []string {
	return []string{
		artworkkey.AvatarKey(testUser, testProfile, rev, "original"),
		artworkkey.AvatarKey(testUser, testProfile, rev, "w256"),
	}
}

func flatKeys() []string {
	return []string{testPrefix + "/original.webp", testPrefix + "/w256.webp"}
}

func stamp(at time.Time) string { return at.UTC().Format(time.RFC3339) }

func okCheck(context.Context) error { return nil }

// faultStore decorates a memory store with the faults the pass must survive.
type faultStore struct {
	*blobstoretest.Memory
	mu               sync.Mutex
	failPutKey       string
	failGetKey       string
	failImageDeletes bool
	// blockImageDelete makes the nth delete of image keys wait for its context
	// to end; zero never blocks.
	blockImageDelete int
	imageDeletes     int
}

func (s *faultStore) Put(ctx context.Context, key string, data []byte) error {
	s.mu.Lock()
	fail := key == s.failPutKey
	s.mu.Unlock()
	if fail {
		return errors.New("injected put failure")
	}
	return s.Memory.Put(ctx, key, data)
}

func (s *faultStore) Get(ctx context.Context, key string) (io.ReadCloser, blobstore.ObjectInfo, error) {
	s.mu.Lock()
	fail := key == s.failGetKey
	s.mu.Unlock()
	if fail {
		return nil, blobstore.ObjectInfo{}, errors.New("injected get failure")
	}
	return s.Memory.Get(ctx, key)
}

func (s *faultStore) DeleteChecked(ctx context.Context, keys []string, check func(context.Context) error) (int, error) {
	if slices.ContainsFunc(keys, func(key string) bool { return strings.HasSuffix(key, ".webp") }) {
		s.mu.Lock()
		s.imageDeletes++
		nth, failAll, block := s.imageDeletes, s.failImageDeletes, s.blockImageDelete
		s.mu.Unlock()
		if failAll {
			return 0, errors.New("injected delete failure")
		}
		if block != 0 && nth == block {
			<-ctx.Done()
			return 0, ctx.Err()
		}
	}
	return s.Memory.DeleteChecked(ctx, keys, check)
}

var _ blobstore.CheckedDeleter = (*faultStore)(nil)

// PutChecked runs the check, then the store's own Put, so a put fault still
// fires on a checked write.
func (s *faultStore) PutChecked(ctx context.Context, key string, data []byte, check func(context.Context) error) error {
	if err := check(ctx); err != nil {
		return err
	}
	return s.Put(ctx, key, data)
}

// object reads a stored object straight from the memory store.
func object(mem *blobstoretest.Memory, key string) (string, bool) {
	mem.Mu.Lock()
	defer mem.Mu.Unlock()
	data, ok := mem.Objects[key]
	return string(data), ok
}

func seed(t *testing.T, mem *blobstoretest.Memory, key, body string) {
	t.Helper()
	if err := mem.Put(t.Context(), key, []byte(body)); err != nil {
		t.Fatal(err)
	}
}

func seedSet(t *testing.T, mem *blobstoretest.Memory, rev string) {
	t.Helper()
	for _, key := range setKeys(rev) {
		seed(t, mem, key, "image-"+rev)
	}
}

func seedFlat(t *testing.T, mem *blobstoretest.Memory) {
	t.Helper()
	for _, key := range flatKeys() {
		seed(t, mem, key, "flat-image")
	}
}

func seedMarker(t *testing.T, mem *blobstoretest.Memory, name string, at time.Time) {
	t.Helper()
	seed(t, mem, markerKey(name), stamp(at))
}

// wantSet fails unless both files of the version are present (or both gone).
func wantSet(t *testing.T, mem *blobstoretest.Memory, label string, keys []string, present bool) {
	t.Helper()
	for _, key := range keys {
		if _, ok := object(mem, key); ok != present {
			t.Errorf("%s: %s present = %v, want %v", label, key, ok, present)
		}
	}
}

// wantMarker fails unless the marker holds body, or is absent when body is "".
func wantMarker(t *testing.T, mem *blobstoretest.Memory, name, body string) {
	t.Helper()
	got, ok := object(mem, markerKey(name))
	switch {
	case body == "" && ok:
		t.Errorf("marker %s = %q, want none", name, got)
	case body != "" && !ok:
		t.Errorf("marker %s is missing, want %q", name, body)
	case body != "" && got != body:
		t.Errorf("marker %s = %q, want %q", name, got, body)
	}
}

// upload runs what an upload does to the store: the production marker delete,
// the two writes, then the pass for (current, displaced).
func upload(t *testing.T, store blobstore.Store, rev, displaced string, now time.Time, check func(context.Context) error) {
	t.Helper()
	ctx := t.Context()
	if _, err := blobstore.DeleteChecked(ctx, store, publishMarkerKeys(testUser, testProfile, rev, displaced), check); err != nil {
		t.Fatal(err)
	}
	for _, key := range setKeys(rev) {
		if err := store.Put(ctx, key, []byte("image-"+key)); err != nil {
			t.Fatal(err)
		}
	}
	retire(ctx, store, testPrefix, refFor(rev), displaced, now, check)
}

//nolint:funlen // One subtest per retention case over one shared set of helpers.
func TestRetirePass(t *testing.T) {
	a, b, c, d := revOf("a"), revOf("b"), revOf("c"), revOf("d")
	errLost := errors.New("lock lost")

	t.Run("burst then a late upload", func(t *testing.T) {
		mem := blobstoretest.New()
		upload(t, mem, a, "", testEpoch, okCheck)
		upload(t, mem, b, refFor(a), testEpoch.Add(time.Hour), okCheck)
		upload(t, mem, c, refFor(b), testEpoch.Add(2*time.Hour), okCheck)
		wantSet(t, mem, "A before D", setKeys(a), true)
		wantSet(t, mem, "B before D", setKeys(b), true)

		late := testEpoch.Add(90 * time.Hour)
		upload(t, mem, d, refFor(c), late, okCheck)
		wantSet(t, mem, "A", setKeys(a), false)
		wantSet(t, mem, "B", setKeys(b), false)
		wantMarker(t, mem, a, "")
		wantMarker(t, mem, b, "")
		wantSet(t, mem, "C", setKeys(c), true)
		wantMarker(t, mem, c, stamp(late))
		wantSet(t, mem, "D", setKeys(d), true)
		wantMarker(t, mem, d, "")
	})

	t.Run("an old mark on a version that was current", func(t *testing.T) {
		mem := blobstoretest.New()
		seedSet(t, mem, a)
		seedMarker(t, mem, a, testEpoch.Add(-81*time.Hour))
		upload(t, mem, b, refFor(a), testEpoch, okCheck)
		wantSet(t, mem, "A", setKeys(a), true)
		wantMarker(t, mem, a, stamp(testEpoch))
	})

	t.Run("the displacing pass fails to mark", func(t *testing.T) {
		mem := blobstoretest.New()
		store := &faultStore{Memory: mem, failPutKey: markerKey(a)}
		seedSet(t, mem, a)
		seedMarker(t, mem, a, testEpoch.Add(-81*time.Hour))
		upload(t, store, b, refFor(a), testEpoch, okCheck)
		wantSet(t, mem, "A after the failed mark", setKeys(a), true)
		wantMarker(t, mem, a, "")

		store.mu.Lock()
		store.failPutKey = ""
		store.mu.Unlock()
		later := testEpoch.Add(90 * time.Hour)
		upload(t, store, c, refFor(b), later, okCheck)
		wantSet(t, mem, "A after the later upload", setKeys(a), true)
		wantMarker(t, mem, a, stamp(later))
	})

	t.Run("a marked version uploaded again", func(t *testing.T) {
		mem := blobstoretest.New()
		upload(t, mem, a, "", testEpoch, okCheck)
		upload(t, mem, b, refFor(a), testEpoch.Add(time.Hour), okCheck)
		wantMarker(t, mem, a, stamp(testEpoch.Add(time.Hour)))

		later := testEpoch.Add(90 * time.Hour)
		upload(t, mem, a, refFor(b), later, okCheck)
		wantSet(t, mem, "A", setKeys(a), true)
		wantMarker(t, mem, a, "")
		wantSet(t, mem, "B", setKeys(b), true)
		wantMarker(t, mem, b, stamp(later))
	})

	t.Run("the current version keeps its files", func(t *testing.T) {
		mem := blobstoretest.New()
		seedSet(t, mem, a)
		seedMarker(t, mem, a, testEpoch.Add(-100*time.Hour))
		retire(t.Context(), mem, testPrefix, refFor(a), "", testEpoch, okCheck)
		wantSet(t, mem, "A", setKeys(a), true)
		wantMarker(t, mem, a, "")
	})

	t.Run("an unmarked stray version is marked", func(t *testing.T) {
		mem := blobstoretest.New()
		seedSet(t, mem, a)
		seedSet(t, mem, b)
		retire(t.Context(), mem, testPrefix, refFor(a), "", testEpoch, okCheck)
		wantSet(t, mem, "stray B", setKeys(b), true)
		wantMarker(t, mem, b, stamp(testEpoch))
	})

	t.Run("a marker that cannot be read leaves its version alone", func(t *testing.T) {
		mem := blobstoretest.New()
		store := &faultStore{Memory: mem, failGetKey: markerKey(b)}
		seedSet(t, mem, a)
		seedSet(t, mem, b)
		old := stamp(testEpoch.Add(-100 * time.Hour))
		seed(t, mem, markerKey(b), old)
		retire(t.Context(), store, testPrefix, refFor(a), "", testEpoch, okCheck)
		wantSet(t, mem, "B", setKeys(b), true)
		wantMarker(t, mem, b, old)
	})

	t.Run("a marker body over 64 bytes is rewritten", func(t *testing.T) {
		mem := blobstoretest.New()
		seedSet(t, mem, a)
		seedSet(t, mem, b)
		body := stamp(testEpoch.Add(-100 * time.Hour))
		body += strings.Repeat(" ", 65-len(body))
		seed(t, mem, markerKey(b), body)
		retire(t.Context(), mem, testPrefix, refFor(a), "", testEpoch, okCheck)
		wantSet(t, mem, "B", setKeys(b), true)
		wantMarker(t, mem, b, stamp(testEpoch))
	})

	t.Run("other keys are never touched", func(t *testing.T) {
		mem := blobstoretest.New()
		seedSet(t, mem, a)
		seedSet(t, mem, b)
		seedMarker(t, mem, b, testEpoch.Add(-100*time.Hour))
		seed(t, mem, markerKey("other"), "keep")
		seed(t, mem, testPrefix+"/notes.txt", "keep")
		retire(t.Context(), mem, testPrefix, refFor(a), "", testEpoch, okCheck)
		wantSet(t, mem, "B", setKeys(b), false)
		for _, key := range []string{markerKey("other"), testPrefix + "/notes.txt"} {
			if got, ok := object(mem, key); !ok || got != "keep" {
				t.Errorf("%s = %q, %v; want it untouched", key, got, ok)
			}
		}
	})

	t.Run("a flat pair retires as legacy", func(t *testing.T) {
		mem := blobstoretest.New()
		seedFlat(t, mem)
		if got, want := publishMarkerKeys(testUser, testProfile, a, flatRef), []string{markerKey(a), markerKey("legacy")}; !slices.Equal(got, want) {
			t.Fatalf("publishMarkerKeys(flat) = %v, want %v", got, want)
		}
		upload(t, mem, a, flatRef, testEpoch, okCheck)
		wantSet(t, mem, "flat pair", flatKeys(), true)
		wantMarker(t, mem, "legacy", stamp(testEpoch))

		// A pass exactly 80 hours later deletes it: "at or before" the cutoff.
		upload(t, mem, b, refFor(a), testEpoch.Add(80*time.Hour), okCheck)
		wantSet(t, mem, "flat pair after 80 hours", flatKeys(), false)
		wantMarker(t, mem, "legacy", "")
		wantSet(t, mem, "A", setKeys(a), true)
	})

	t.Run("a failed check after the first delete stops the pass", func(t *testing.T) {
		mem := blobstoretest.New()
		seedSet(t, mem, c)
		for _, rev := range []string{a, b} {
			seedSet(t, mem, rev)
			seedMarker(t, mem, rev, testEpoch.Add(-100*time.Hour))
		}
		check := func(context.Context) error {
			for _, rev := range []string{a, b} {
				if _, ok := object(mem, setKeys(rev)[0]); !ok {
					return errLost
				}
			}
			return nil
		}
		retire(t.Context(), mem, testPrefix, refFor(c), "", testEpoch, check)
		gone := 0
		for _, rev := range []string{a, b} {
			if _, ok := object(mem, setKeys(rev)[0]); !ok {
				gone++
			}
		}
		if gone != 1 {
			t.Errorf("%d of the 2 expired versions were deleted, want exactly 1 (the pass stops at the failed check)", gone)
		}
		wantSet(t, mem, "current C", setKeys(c), true)
	})

	t.Run("a pass whose bound runs out keeps the deletes it finished", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			mem := blobstoretest.New()
			store := &faultStore{Memory: mem, blockImageDelete: 2}
			seedSet(t, mem, c)
			for _, rev := range []string{a, b} {
				seedSet(t, mem, rev)
				seedMarker(t, mem, rev, testEpoch.Add(-100*time.Hour))
			}
			ctx, cancel := context.WithTimeout(t.Context(), passBound)
			defer cancel()
			retire(ctx, store, testPrefix, refFor(c), "", testEpoch, okCheck)
			if ctx.Err() == nil {
				t.Error("the pass returned before its bound ended; the second delete should have waited for it")
			}
			gone := 0
			for _, rev := range []string{a, b} {
				if _, ok := object(mem, setKeys(rev)[0]); !ok {
					gone++
				}
			}
			if gone != 1 {
				t.Errorf("%d of the 2 expired versions were deleted, want exactly 1", gone)
			}
			wantSet(t, mem, "current C", setKeys(c), true)
		})
	})

	t.Run("a failed image delete keeps the marker", func(t *testing.T) {
		mem := blobstoretest.New()
		store := &faultStore{Memory: mem, failImageDeletes: true}
		seedSet(t, mem, c)
		seedSet(t, mem, a)
		old := stamp(testEpoch.Add(-100 * time.Hour))
		seed(t, mem, markerKey(a), old)
		retire(t.Context(), store, testPrefix, refFor(c), "", testEpoch, okCheck)
		wantSet(t, mem, "A", setKeys(a), true)
		wantMarker(t, mem, a, old)
	})

	t.Run("an orphan marker is removed after 80 hours", func(t *testing.T) {
		mem := blobstoretest.New()
		seedSet(t, mem, c)
		seedMarker(t, mem, a, testEpoch.Add(-100*time.Hour))
		seedMarker(t, mem, b, testEpoch.Add(-10*time.Hour))
		retire(t.Context(), mem, testPrefix, refFor(c), "", testEpoch, okCheck)
		wantMarker(t, mem, a, "")
		wantMarker(t, mem, b, stamp(testEpoch.Add(-10*time.Hour)))
	})

	t.Run("the keys an upload clears", func(t *testing.T) {
		otherProfile := "upload:" + artworkkey.AvatarKey(testUser, "other", b, "original")
		otherUser := "upload:" + artworkkey.AvatarKey(testUser+1, testProfile, b, "original")
		for _, tc := range []struct {
			name      string
			displaced string
			want      []string
		}{
			{"no displaced ref", "", []string{markerKey(a)}},
			{"a preset", "preset:avatar-1", []string{markerKey(a)}},
			{"a versioned ref", refFor(b), []string{markerKey(a), markerKey(b)}},
			{"the same version again", refFor(a), []string{markerKey(a)}},
			{"a flat ref", flatRef, []string{markerKey(a), markerKey("legacy")}},
			{"a ref of another profile", otherProfile, []string{markerKey(a)}},
			{"a ref of another account", otherUser, []string{markerKey(a)}},
			{"a ref that is no avatar key", "upload:avatars/7/p-1/original", []string{markerKey(a)}},
		} {
			if got := publishMarkerKeys(testUser, testProfile, a, tc.displaced); !slices.Equal(got, tc.want) {
				t.Errorf("%s: publishMarkerKeys(%q) = %v, want %v", tc.name, tc.displaced, got, tc.want)
			}
		}
	})
}

// A marker write queued at a held mutation fence runs the pass's lock check
// after the fence opens: a lock that died during the wait stops the write, and
// no marker lands.
func TestRetireMarkQueuedAtFenceStopsWhenTheLockDies(t *testing.T) {
	a, b := revOf("a"), revOf("b")
	synctest.Test(t, func(t *testing.T) {
		mem := blobstoretest.New()
		seedSet(t, mem, a)
		seedSet(t, mem, b)
		store := blobstore.WithMutationFence(mem)
		var lost atomic.Bool
		check := func(context.Context) error {
			if lost.Load() {
				return errors.New("lock lost")
			}
			return nil
		}

		resume, err := blobstore.PauseMutations(t.Context(), store)
		if err != nil {
			t.Fatal(err)
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			retire(t.Context(), store, testPrefix, refFor(b), refFor(a), testEpoch, check)
		}()
		synctest.Wait()
		select {
		case <-done:
			t.Fatal("the pass finished while the fence was held")
		default:
		}
		lost.Store(true)
		resume()
		<-done
		wantMarker(t, mem, a, "")
		wantSet(t, mem, "displaced A", setKeys(a), true)
		wantSet(t, mem, "current B", setKeys(b), true)
	})
}
