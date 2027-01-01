package storagetransition

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/s3client"
	"github.com/Silo-Server/silo-server/internal/s3client/s3test"
)

// A failed destination check has to reach the job with a reason the admin can
// act on, whether the destination is a folder or a bucket.
func TestFailedTargetCheckCarriesReason(t *testing.T) {
	bucket := func(endpoint string) blobstore.Store {
		return blobstore.NewS3(s3client.NewClient(s3client.BucketConfig{
			Endpoint: endpoint, Region: "us-east-1", PathStyle: true, Bucket: "bucket", AccessKey: "key", SecretKey: "secret",
		}))
	}
	answering := func(t *testing.T, status int) blobstore.Store {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(status) }))
		t.Cleanup(server.Close)
		return bucket(server.URL)
	}
	refusing := func(t *testing.T, codes map[string]string) blobstore.Store {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if code := codes[r.Method]; code != "" {
				w.WriteHeader(http.StatusForbidden)
				_, _ = w.Write([]byte("<Error><Code>" + code + "</Code></Error>"))
			}
		}))
		t.Cleanup(server.Close)
		return bucket(server.URL)
	}
	for _, tc := range []struct {
		want   string
		target func(*testing.T) blobstore.Store
	}{
		{adminjob.StorageTargetNotWritable, func(t *testing.T) blobstore.Store {
			if os.Geteuid() == 0 {
				t.Skip("root ignores folder permissions")
			}
			parent := t.TempDir()
			if err := os.Chmod(parent, 0o555); err != nil {
				t.Fatal(err)
			}
			store, err := blobstore.NewFilesystem(filepath.Join(parent, "artwork"))
			if err != nil {
				t.Fatal(err)
			}
			return store
		}},
		// A network share can take the write and refuse only the chmod, because
		// the files belong to another user. Write access isn't what is missing.
		{"", func(*testing.T) blobstore.Store {
			refused := &fs.PathError{Op: "chmod", Path: ".tmp-1", Err: syscall.EPERM}
			return &failingTargetStore{memoryStore: &memoryStore{identity: "local|/target", objects: map[string][]byte{}}, putErr: refused}
		}},
		{adminjob.StorageTargetFull, func(*testing.T) blobstore.Store {
			return &failingTargetStore{memoryStore: &memoryStore{identity: "local|/target", objects: map[string][]byte{}}, putErr: blobstore.ErrStorageFull}
		}},
		{adminjob.StorageTargetAccessDenied, func(t *testing.T) blobstore.Store { return answering(t, http.StatusForbidden) }},
		// Ceph answers a full quota with a 403, which says nothing about the
		// keys, even when the cleanup is refused too.
		{"", func(t *testing.T) blobstore.Store {
			return refusing(t, map[string]string{http.MethodPut: "QuotaExceeded", http.MethodPost: "AccessDenied"})
		}},
		// Some providers refuse the whole delete request, others each key in it.
		{adminjob.StorageTargetAccessDenied, func(t *testing.T) blobstore.Store {
			return refusing(t, map[string]string{http.MethodPost: "AccessDenied"})
		}},
		// A delete that runs out of time comes back as a bare timeout. The
		// bucket answered before that, so the endpoint isn't the problem.
		{"", func(*testing.T) blobstore.Store {
			return &failingTargetStore{memoryStore: &memoryStore{identity: "s3|https://new.example|bucket|", objects: map[string][]byte{}}, putErr: context.DeadlineExceeded}
		}},
		// A key that may write but not delete fails only when the probe cleans up.
		{adminjob.StorageTargetAccessDenied, func(t *testing.T) blobstore.Store {
			server := s3test.New(t, "bucket")
			server.RefuseDeletes(true)
			return bucket(server.URL)
		}},
		{adminjob.StorageTargetBucketNotFound, func(t *testing.T) blobstore.Store { return answering(t, http.StatusNotFound) }},
		{adminjob.StorageTargetUnreachable, func(*testing.T) blobstore.Store {
			server := httptest.NewServer(http.NotFoundHandler())
			server.Close()
			return bucket(server.URL)
		}},
		// Nothing to act on without the certificate error, which only the log has.
		{"", func(t *testing.T) blobstore.Store {
			server := httptest.NewTLSServer(http.NotFoundHandler())
			t.Cleanup(server.Close)
			return bucket(server.URL)
		}},
	} {
		t.Run("reason="+tc.want, func(t *testing.T) {
			target := tc.target(t)
			source := &memoryStore{identity: "local|/source", objects: map[string][]byte{}}
			stage := stagedTarget{ID: "target-reason", Policy: PolicyFresh, SourceIdentity: source.Identity(), Phase: transitionPhaseStaged, Values: map[string]string{settingArtworkBackend: blobstore.BackendLocal}}
			service := New(nil, stagedSettings(t, stage), nil, source, nil)
			service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }
			service.openPrivate = func(map[string]string) blobstore.Store { return nil }
			_, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{TransitionID: stage.ID, Policy: PolicyFresh}, func(adminjob.StorageTransitionProgress) {})
			failure, ok := errors.AsType[*targetCheckError](err)
			if !ok || failure.StorageTransitionFailureReason() != tc.want {
				t.Fatalf("error %v carries no reason %q", err, tc.want)
			}
		})
	}
}

type unreadableStore struct {
	*memoryStore
	statErr error
}

func (s *unreadableStore) Stat(ctx context.Context, key string) (blobstore.ObjectInfo, error) {
	if s.statErr != nil {
		return blobstore.ObjectInfo{}, s.statErr
	}
	return s.memoryStore.Stat(ctx, key)
}

// Copying between providers that use one bucket name writes to the destination
// before its own check. A refusal there needs a reason too, but a failure to
// read the source must not be blamed on the destination.
func TestNamespaceCheckBlamesOnlyTheTargetItWritesTo(t *testing.T) {
	refused := fmt.Errorf("s3 PutObject: %w", s3client.ErrAccessDenied)
	source := &unreadableStore{memoryStore: &memoryStore{identity: "s3|https://old.example|shared|", objects: map[string][]byte{}}}
	target := &failingTargetStore{memoryStore: &memoryStore{identity: "s3|https://new.example|shared|", objects: map[string][]byte{}}, putErr: refused}
	failure, ok := errors.AsType[*targetCheckError](ensureNamespacesDistinct(t.Context(), source, target, "overlap"))
	if !ok || failure.reason != adminjob.StorageTargetAccessDenied {
		t.Fatalf("refused destination write carries no reason: %v", failure)
	}
	target.putErr = nil
	source.statErr = refused
	err := ensureNamespacesDistinct(t.Context(), source, target, "overlap")
	if _, ok := errors.AsType[*targetCheckError](err); ok || err == nil {
		t.Fatalf("source read failure = %v, want an error that does not blame the target", err)
	}
	// Both sides fail: the cleanup error has no known reason, and the source's
	// refusal must not stand in for it.
	target.shortDelete = true
	err = ensureNamespacesDistinct(t.Context(), source, target, "overlap")
	failure, ok = errors.AsType[*targetCheckError](err)
	if !ok || failure.reason != "" {
		t.Fatalf("source refusal reported as the target's reason: %+v", failure)
	}
	if !errors.Is(err, refused) || !strings.Contains(err.Error(), "deleted 0 of 1 target sentinels") {
		t.Fatalf("error %v lost one of its two causes", err)
	}
}

// Moving only public storage can still fail on the private storage that stays.
// That refusal must not be reported as the new storage's.
func TestPublicOnlyMoveDoesNotBlameDestinationForPrivateStorage(t *testing.T) {
	newStore := func(identity string) *memoryStore {
		return &memoryStore{identity: identity, objects: map[string][]byte{}}
	}
	// The refusal comes from the check of the new public store against the
	// private one, or first from the check between the two stores in use.
	for _, sourceBucket := range []string{"old", "shared"} {
		source, target := newStore("s3|https://old.example|"+sourceBucket+"|"), newStore("s3|https://new.example|shared|")
		private := &failingTargetStore{memoryStore: newStore("s3|https://private.example|shared|"), putErr: s3client.ErrAccessDenied}
		stage := stagedTarget{ID: "public-only", Policy: PolicyPreserveUploads, SourceIdentity: source.Identity(), Phase: transitionPhaseStaged, Values: map[string]string{settingArtworkBackend: blobstore.BackendS3, settingPrivateBucket: "shared"}}
		service := New(nil, stagedSettings(t, stage), nil, source, private)
		service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }
		service.openPrivate = func(map[string]string) blobstore.Store { return private }
		_, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{TransitionID: stage.ID, Policy: stage.Policy}, func(adminjob.StorageTransitionProgress) {})
		if _, ok := errors.AsType[*targetCheckError](err); ok || !errors.Is(err, s3client.ErrAccessDenied) {
			t.Fatalf("source bucket %q: refusal by the private storage that stays = %v, want it without blaming the destination", sourceBucket, err)
		}
	}
}
