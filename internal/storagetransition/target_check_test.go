package storagetransition

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/s3client"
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
		{adminjob.StorageTargetFull, func(*testing.T) blobstore.Store {
			return &failingTargetStore{memoryStore: &memoryStore{identity: "local|/target", objects: map[string][]byte{}}, putErr: blobstore.ErrStorageFull}
		}},
		{adminjob.StorageTargetAccessDenied, func(t *testing.T) blobstore.Store { return answering(t, http.StatusForbidden) }},
		{adminjob.StorageTargetBucketNotFound, func(t *testing.T) blobstore.Store { return answering(t, http.StatusNotFound) }},
		{adminjob.StorageTargetUnreachable, func(*testing.T) blobstore.Store {
			server := httptest.NewServer(http.NotFoundHandler())
			server.Close()
			return bucket(server.URL)
		}},
		{"", func(*testing.T) blobstore.Store {
			return &failingTargetStore{memoryStore: &memoryStore{identity: "s3|target|bucket|", objects: map[string][]byte{}}, putErr: errors.New("unexpected")}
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
			failure, ok := errors.AsType[interface {
				error
				StorageTransitionFailureReason() string
			}](err)
			if !ok || failure.StorageTransitionFailureReason() != tc.want {
				t.Fatalf("error %v carries no reason %q", err, tc.want)
			}
		})
	}
}
