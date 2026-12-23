package blobstore

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/s3client"
)

type testSettings struct {
	values map[string]string
	writes int
}

func (s *testSettings) Get(_ context.Context, key string) (string, error) { return s.values[key], nil }
func (s *testSettings) Set(_ context.Context, key, value string) error {
	s.writes++
	if s.values == nil {
		s.values = map[string]string{}
	}
	s.values[key] = value
	return nil
}
func (s *testSettings) SetIfAbsent(_ context.Context, key, value string) (bool, error) {
	s.writes++
	if s.values[key] != "" {
		return false, nil
	}
	s.values[key] = value
	return true, nil
}

// newTestS3Client serves a bucket that accepts writes and reports every other
// key as absent. Open only needs the client's identity and a working Put.
func newTestS3Client(t *testing.T, bucket string) *s3client.Client {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodPut:
			_, _ = io.Copy(io.Discard, r.Body)
			w.Header().Set("ETag", `"etag"`)
		case http.MethodGet, http.MethodHead:
			w.WriteHeader(http.StatusNotFound)
			_, _ = io.WriteString(w, "<Error><Code>NoSuchKey</Code></Error>")
		default:
			t.Errorf("unexpected S3 request %s %s", r.Method, r.URL)
			w.WriteHeader(http.StatusMethodNotAllowed)
		}
	}))
	t.Cleanup(server.Close)
	return s3client.NewClient(s3client.BucketConfig{
		Endpoint: server.URL, Bucket: bucket, PathStyle: true, AccessKey: "test", SecretKey: "test",
	})
}

// recordingStore must forward every write method. A diagnostic bundle or job
// artifact is often the first thing a local install writes, and those arrive
// through PutStream; if it reached the embedded store directly the identity
// would never be recorded, the configured root would stay editable, and every
// key referencing it would be orphaned by the next change.
func TestOpenRecordsIdentityOnFirstStreamedWrite(t *testing.T) {
	for name, write := range map[string]func(Store) error{
		"put": func(s Store) error {
			return s.Put(context.Background(), "diagnostics/1/report.tar.gz", []byte("x"))
		},
		"put stream": func(s Store) error {
			return s.PutStream(context.Background(), "diagnostics/1/report.tar.gz", strings.NewReader("x"), "application/gzip")
		},
	} {
		t.Run(name, func(t *testing.T) {
			settings := &testSettings{values: map[string]string{}}
			stores, _, err := Open(context.Background(), Options{Backend: BackendLocal, LocalPath: t.TempDir(), Settings: settings})
			if err != nil {
				t.Fatal(err)
			}
			if err := write(stores.Operational); err != nil {
				t.Fatal(err)
			}
			if settings.values[IdentitySettingKey] != stores.Assets.Identity() {
				t.Fatalf("identity not recorded: %#v", settings.values)
			}
		})
	}
}

func TestOpenRejectsRecordedStorageMismatch(t *testing.T) {
	root := t.TempDir()
	current, err := NewFilesystem(root)
	if err != nil {
		t.Fatal(err)
	}
	for name, recorded := range map[string]string{
		"other backend": BackendS3 + "|https://s3.example|artwork|",
		"other root":    BackendLocal + "|" + filepath.Join(root, "elsewhere"),
	} {
		settings := &testSettings{values: map[string]string{IdentitySettingKey: recorded}}
		if _, _, err := Open(context.Background(), Options{Backend: BackendLocal, LocalPath: root, Settings: settings}); err == nil {
			t.Fatalf("%s: mismatch accepted", name)
		}
	}
	settings := &testSettings{values: map[string]string{IdentitySettingKey: current.Identity()}}
	if _, _, err := Open(context.Background(), Options{Backend: BackendLocal, LocalPath: root, Settings: settings}); err != nil {
		t.Fatalf("same root rejected: %v", err)
	}
}

// A local backend shares one root between the assets and operational stores.
// Open must fence it before sharing it, or operational writes (avatars,
// diagnostics, job artifacts) would slip past a storage transition's fence.
func TestOpenLocalFencesSharedOperationalStore(t *testing.T) {
	stores, _, err := Open(t.Context(), Options{Backend: BackendLocal, LocalPath: t.TempDir(), Settings: &testSettings{values: map[string]string{}}})
	if err != nil {
		t.Fatal(err)
	}
	fencer, ok := stores.Assets.(MutationFencer)
	if !ok {
		t.Fatalf("local assets store %T is not a MutationFencer", stores.Assets)
	}
	if _, ok := stores.Assets.(interface {
		Matches(context.Context, string, []byte) (bool, error)
	}); !ok {
		t.Fatal("fenced local store hid Matches from the image cache")
	}
	release, err := fencer.BeginMutationFence(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		done <- stores.Operational.Put(context.Background(), "diagnostics/1/report.tar.gz", []byte("bundle"))
	}()
	select {
	case err := <-done:
		t.Fatalf("operational write passed an active fence: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Second):
		t.Fatal("operational write did not resume after the fence was released")
	}
}

// A mismatch must stop startup before a changed bucket can serve old private
// references. Removing a recorded bucket without a transition is a mismatch.
func TestOpenRejectsPrivateLocationChangedOutsideTransition(t *testing.T) {
	private := newTestS3Client(t, "private")
	other := newTestS3Client(t, "other-private")
	settings := &testSettings{values: map[string]string{OperationalIdentitySettingKey: NewS3(private).Identity()}}
	for name, client := range map[string]*s3client.Client{"changed bucket": other, "removed bucket": nil} {
		t.Run(name, func(t *testing.T) {
			if _, _, err := Open(t.Context(), Options{Backend: BackendLocal, LocalPath: t.TempDir(), S3Private: client, Settings: settings}); err == nil {
				t.Fatal("Open accepted a private location different from the recorded identity")
			} else if !strings.Contains(err.Error(), OperationalIdentitySettingKey) || !strings.Contains(err.Error(), "restore") {
				t.Fatalf("mismatch error does not explain recovery: %v", err)
			}
			if got, want := settings.values[OperationalIdentitySettingKey], NewS3(private).Identity(); got != want {
				t.Fatalf("recorded private location changed during refusal: got %q, want %q", got, want)
			}
		})
	}
}

// A process that was cut off from the database while another node committed a
// transition must notice the move before it writes again.
func TestCheckRecordedLocation(t *testing.T) {
	const assets, private = "local|/srv/silo", "s3|https://s3|private|"
	for name, tc := range map[string]struct {
		recorded map[string]string
		private  string
		moved    bool
	}{
		"unchanged":                  {recorded: map[string]string{IdentitySettingKey: assets, OperationalIdentitySettingKey: private}, private: private},
		"artwork not written yet":    {recorded: map[string]string{OperationalIdentitySettingKey: private}, private: private},
		"no private bucket":          {recorded: map[string]string{IdentitySettingKey: assets}},
		"artwork moved":              {recorded: map[string]string{IdentitySettingKey: "s3|https://s3|public|", OperationalIdentitySettingKey: private}, private: private, moved: true},
		"private bucket moved":       {recorded: map[string]string{IdentitySettingKey: assets, OperationalIdentitySettingKey: "s3|https://s3|other|"}, private: private, moved: true},
		"private bucket removed":     {recorded: map[string]string{IdentitySettingKey: assets}, private: private, moved: true},
		"private bucket added":       {recorded: map[string]string{IdentitySettingKey: assets, OperationalIdentitySettingKey: private}, moved: true},
		"empty artwork, moved local": {recorded: map[string]string{IdentitySettingKey: "local|/srv/new"}, moved: true},
	} {
		t.Run(name, func(t *testing.T) {
			err := CheckRecordedLocation(tc.recorded, assets, tc.private)
			if moved := errors.Is(err, ErrLocationMoved); moved != tc.moved || (err != nil && !moved) {
				t.Fatalf("CheckRecordedLocation = %v, want moved=%t", err, tc.moved)
			}
		})
	}
}
