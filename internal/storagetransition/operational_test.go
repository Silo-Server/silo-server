package storagetransition

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/adminjob"
	"github.com/Silo-Server/silo-server/internal/blobstore"
)

// A local root holds every blob kind under one namespace since operational
// storage became backend-neutral.
func localRootObjects() map[string][]byte {
	return map[string][]byte{
		"tmdb/movie/1/poster/a.webp":        []byte("artwork"),
		"branding/logo.webp":                []byte("logo"),
		"subtitles/7/en.srt":                []byte("subtitle"),
		"profile-avatars/1/avatar.webp":     []byte("avatar"),
		"diagnostics/1/report.tar.gz":       []byte("bundle"),
		"catalog-seeds/export/seed.json.gz": []byte("seed"),
	}
}

func stagedValues(t *testing.T, values map[string]string) *memorySettings {
	t.Helper()
	return stagedSettings(t, stagedTarget{Values: values})
}

func assertObjects(t *testing.T, name string, store *memoryStore, present, absent []string) {
	t.Helper()
	for _, key := range present {
		if _, ok := store.objects[key]; !ok {
			t.Errorf("%s is missing %s", name, key)
		}
	}
	for _, key := range absent {
		if _, ok := store.objects[key]; ok {
			t.Errorf("%s unexpectedly holds %s", name, key)
		}
	}
}

func TestLocalToS3MigrateAllSplitsSharedRootByOwner(t *testing.T) {
	objects := localRootObjects()
	objects["diagnostics/2/large.tar.gz"] = []byte("a bundle larger than the small-object limit")
	// Unencrypted local backups and an upload's parts never move.
	objects["backups/server-1/2026-11-01T040000Z-nightly/db.dump"] = []byte("dump")
	objects["backups/uploads/u1/00001"] = []byte("part")
	source := &memoryStore{identity: "local|/srv/silo", objects: objects}
	target := &memoryStore{identity: "s3|https://s3|public|", objects: map[string][]byte{}}
	targetPrivate := &memoryStore{identity: "s3|https://s3|private|", objects: map[string][]byte{}}
	service := testService(stagedValues(t, map[string]string{"artwork.storage_backend": "s3", "s3.public_bucket": "public", "s3.private_bucket": "private"}), source)
	service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }
	service.openPrivate = func(map[string]string) blobstore.Store { return targetPrivate }
	service.smallObjectBytes = 16

	if _, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{Policy: PolicyMigrateAll}, func(adminjob.StorageTransitionProgress) {}); err != nil {
		t.Fatal(err)
	}
	backups := []string{"backups/server-1/2026-11-01T040000Z-nightly/db.dump", "backups/uploads/u1/00001"}
	assertObjects(t, "public target", target,
		[]string{"tmdb/movie/1/poster/a.webp", "branding/logo.webp", "subtitles/7/en.srt"},
		append([]string{"profile-avatars/1/avatar.webp", "diagnostics/1/report.tar.gz", "catalog-seeds/export/seed.json.gz"}, backups...))
	assertObjects(t, "private target", targetPrivate,
		[]string{"profile-avatars/1/avatar.webp", "diagnostics/1/report.tar.gz", "catalog-seeds/export/seed.json.gz"},
		append([]string{"tmdb/movie/1/poster/a.webp", "branding/logo.webp", "subtitles/7/en.srt"}, backups...))
	// Small objects go through Put, which records the checksum S3 compares in
	// Matches; only objects over the limit stream.
	if target.streams != 0 || targetPrivate.streams != 1 {
		t.Fatalf("streamed copies: public=%d private=%d, want only the large bundle", target.streams, targetPrivate.streams)
	}
}

func TestS3ToLocalMigrateAllBringsOperationalDataIntoRoot(t *testing.T) {
	source := &memoryStore{identity: "s3|https://s3|public|", objects: map[string][]byte{
		"tmdb/movie/1/poster/a.webp": []byte("artwork"),
		"subtitles/7/en.srt":         []byte("subtitle"),
	}}
	private := &memoryStore{identity: "s3|https://s3|private|", objects: map[string][]byte{
		"profile-avatars/1/avatar.webp":                           []byte("avatar"),
		"diagnostics/1/report.tar.gz":                             []byte("bundle"),
		"catalog-seeds/export/seed.json.gz":                       []byte("seed"),
		"backups/server-1/2026-11-01T040000Z-nightly/db.dump.age": []byte("encrypted dump"),
	}}
	target := &memoryStore{identity: "local|/srv/silo", objects: map[string][]byte{}}
	service := New(nil, stagedValues(t, map[string]string{"artwork.storage_backend": "local", "artwork.local_path": "/srv/silo"}), nil, source, private)
	service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }

	if _, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{Policy: PolicyMigrateAll}, func(adminjob.StorageTransitionProgress) {}); err != nil {
		t.Fatal(err)
	}
	assertObjects(t, "local target", target, []string{
		"tmdb/movie/1/poster/a.webp", "subtitles/7/en.srt",
		"profile-avatars/1/avatar.webp", "diagnostics/1/report.tar.gz", "catalog-seeds/export/seed.json.gz",
	}, []string{"backups/server-1/2026-11-01T040000Z-nightly/db.dump.age"})
}

func TestLocalRemovingPrivateBucketBringsDataIntoRoot(t *testing.T) {
	for _, test := range []struct {
		policy string
		want   []string
	}{
		{PolicyPreserveUploads, []string{"profile-avatars/1/avatar.webp"}},
		{PolicyMigrateAll, []string{"profile-avatars/1/avatar.webp", "diagnostics/1/report.tar.gz"}},
	} {
		t.Run(test.policy, func(t *testing.T) {
			source := &memoryStore{identity: "local|/srv/silo", objects: map[string][]byte{}}
			private := &memoryStore{identity: "s3|https://s3|private|", objects: map[string][]byte{
				"profile-avatars/1/avatar.webp": []byte("avatar"),
				"diagnostics/1/report.tar.gz":   []byte("bundle"),
			}}
			settings := stagedValues(t, map[string]string{"artwork.storage_backend": "local", "artwork.local_path": "/srv/silo"})
			settings.values[blobstore.OperationalIdentitySettingKey] = private.Identity()
			service := New(nil, settings, nil, source, private)
			service.openPublic = func(map[string]string) (blobstore.Store, error) { return source, nil }

			if _, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{Policy: test.policy}, func(adminjob.StorageTransitionProgress) {}); err != nil {
				t.Fatal(err)
			}
			assertObjects(t, "local root", source, test.want, nil)
			if got := settings.values[blobstore.IdentitySettingKey]; got != source.Identity() {
				t.Fatalf("recorded local identity after copy = %q, want %q", got, source.Identity())
			}
			if got, ok := settings.values[blobstore.OperationalIdentitySettingKey]; !ok || got != "" {
				t.Fatalf("recorded private identity after removal = %q (set %v), want it cleared", got, ok)
			}
			if _, _, err := blobstore.Open(t.Context(), blobstore.Options{Backend: blobstore.BackendLocal, LocalPath: t.TempDir(), Settings: settings}); err == nil {
				t.Fatal("Open accepted another local root after the transition populated the original root")
			}
		})
	}
}

// The shared local root is both the assets and the operational store. Its
// fence takes the whole semaphore, so fencing it twice would hang forever.
func TestSharedLocalRootIsFencedOnce(t *testing.T) {
	fs, err := blobstore.NewFilesystem(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	source := blobstore.WithMutationFence(fs)
	if err := source.Put(t.Context(), "diagnostics/1/report.tar.gz", []byte("bundle")); err != nil {
		t.Fatal(err)
	}
	target := &memoryStore{identity: "s3|https://s3|public|", objects: map[string][]byte{}}
	targetPrivate := &memoryStore{identity: "s3|https://s3|private|", objects: map[string][]byte{}}
	service := New(nil, stagedValues(t, map[string]string{"artwork.storage_backend": "s3", "s3.public_bucket": "public", "s3.private_bucket": "private"}), nil, source, nil)
	service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }
	service.openPrivate = func(map[string]string) blobstore.Store { return targetPrivate }

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	if _, err := service.ExecuteStorageTransition(ctx, adminjob.StorageTransitionRequest{Policy: PolicyMigrateAll}, func(adminjob.StorageTransitionProgress) {}); err != nil {
		t.Fatalf("transition over a shared local root: %v", err)
	}
	if _, ok := targetPrivate.objects["diagnostics/1/report.tar.gz"]; !ok {
		t.Fatal("diagnostic bundle was not copied to private storage")
	}
}

func startStaged(t *testing.T, service *Service, settings *memorySettings, policy string, values map[string]string) (stagedTarget, error) {
	t.Helper()
	if _, _, err := service.Start(t.Context(), 1, StartRequest{Policy: policy, Values: values}); err != nil {
		return stagedTarget{}, err
	}
	var staged stagedTarget
	if err := json.Unmarshal([]byte(settings.values[StagedTargetSettingKey]), &staged); err != nil {
		t.Fatal(err)
	}
	return staged, nil
}

// A credential rotated or a read endpoint changed while a transition copies
// must survive its commit; only the location the copy verified is written.
func TestCommitKeepsSettingsSavedDuringTransition(t *testing.T) {
	settings := &memorySettings{values: map[string]string{
		"artwork.storage_backend": "s3", "s3.public_endpoint": "https://s3", "s3.public_bucket": "public",
		"s3.public_read_endpoint": "https://cdn-old", "s3.private_endpoint": "https://s3", "s3.private_bucket": "private",
		"s3.private_access_key": "OLD", "s3.private_secret_key": "OLD-SECRET",
	}}
	source := &memoryStore{identity: "s3|https://s3|public|", objects: map[string][]byte{}}
	private := &memoryStore{identity: "s3|https://s3|private|", objects: map[string][]byte{}}
	target := &memoryStore{identity: "s3|https://s3|public2|", objects: map[string][]byte{}}
	service := New(nil, settings, memoryJobs{}, source, private)
	service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }
	service.openPrivate = func(map[string]string) blobstore.Store { return private }
	if _, err := startStaged(t, service, settings, PolicyFresh, map[string]string{"s3.public_bucket": "public2"}); err != nil {
		t.Fatal(err)
	}
	settings.values["s3.private_access_key"] = "NEW"
	settings.values["s3.public_read_endpoint"] = "https://cdn-new"

	if _, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{Policy: PolicyFresh}, func(adminjob.StorageTransitionProgress) {}); err != nil {
		t.Fatal(err)
	}
	for key, want := range map[string]string{
		"s3.public_bucket":        "public2",
		"s3.private_access_key":   "NEW",
		"s3.private_secret_key":   "OLD-SECRET",
		"s3.public_read_endpoint": "https://cdn-new",
	} {
		if got := settings.values[key]; got != want {
			t.Errorf("%s = %q after commit, want %q", key, got, want)
		}
	}
}

func TestStartRejectsTargetEqualToActiveStorage(t *testing.T) {
	current := map[string]string{
		"artwork.storage_backend": "local", "artwork.local_path": "/srv/silo",
		"s3.private_endpoint": "https://S3.example", "s3.private_bucket": "private", "s3.private_key_prefix": "ops",
	}
	for name, values := range map[string]map[string]string{
		"retyped bucket":        {"artwork.storage_backend": "local", "artwork.local_path": "/srv/silo", "s3.private_bucket": "private "},
		"trailing prefix slash": {"artwork.storage_backend": "local", "artwork.local_path": "/srv/silo", "s3.private_key_prefix": "ops/"},
		"endpoint host case":    {"artwork.storage_backend": "local", "artwork.local_path": "/srv/silo", "s3.private_endpoint": "https://s3.example"},
	} {
		t.Run(name, func(t *testing.T) {
			settings := &memorySettings{values: clone(current)}
			source := &memoryStore{identity: "local|/srv/silo", objects: map[string][]byte{}}
			service := New(nil, settings, memoryJobs{}, source, openPrivateTarget(current))
			_, err := startStaged(t, service, settings, PolicyMigrateAll, values)
			if err == nil || !strings.Contains(err.Error(), "same as active storage") {
				t.Fatalf("Start error = %v, want the unchanged target rejected", err)
			}
		})
	}
}

// The client address reaches the old storage, so a move to another endpoint
// must not keep signing links for it. Another bucket there keeps it.
func TestStartKeepsTheClientAddressOnlyOnTheSameEndpoint(t *testing.T) {
	const key, address = "s3.public_signed_endpoint", "https://old.example"
	for name, tc := range map[string]struct {
		values map[string]string
		want   string
	}{
		"other endpoint": {map[string]string{"s3.public_endpoint": "https://new"}, ""},
		"other bucket":   {map[string]string{"s3.public_bucket": "public2"}, address},
		"new address":    {map[string]string{"s3.public_endpoint": "https://new", key: "https://new.example"}, "https://new.example"},
	} {
		settings := &memorySettings{values: map[string]string{
			"artwork.storage_backend": "s3", "s3.public_endpoint": "https://old", "s3.public_bucket": "public", key: address,
		}}
		source := &memoryStore{identity: "s3|https://old|public|", objects: map[string][]byte{}}
		staged, err := startStaged(t, New(nil, settings, memoryJobs{}, source, nil), settings, PolicyFresh, tc.values)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got := staged.Values[key]; got != tc.want {
			t.Errorf("%s: client address = %q, want %q", name, got, tc.want)
		}
	}
}

// A client address saved while a move to another endpoint copies is for the
// storage being left. One saved during a move on the same endpoint still fits.
func TestCommitDropsAClientAddressSavedForTheOldEndpoint(t *testing.T) {
	const key, address = "s3.public_signed_endpoint", "https://old.example"
	for _, tc := range []struct{ setting, value, identity, want string }{
		{"s3.public_endpoint", "https://new", "s3|https://new|public|", ""},
		{"s3.public_bucket", "public2", "s3|https://old|public2|", address},
	} {
		settings := &memorySettings{values: map[string]string{
			"artwork.storage_backend": "s3", "s3.public_endpoint": "https://old", "s3.public_bucket": "public",
		}}
		service := New(nil, settings, memoryJobs{}, &memoryStore{identity: "s3|https://old|public|", objects: map[string][]byte{}}, nil)
		target := &memoryStore{identity: tc.identity, objects: map[string][]byte{}}
		service.openPublic = func(map[string]string) (blobstore.Store, error) { return target, nil }
		if _, err := startStaged(t, service, settings, PolicyFresh, map[string]string{tc.setting: tc.value}); err != nil {
			t.Fatal(err)
		}
		settings.values[key] = address
		if _, err := service.ExecuteStorageTransition(t.Context(), adminjob.StorageTransitionRequest{Policy: PolicyFresh}, func(adminjob.StorageTransitionProgress) {}); err != nil {
			t.Fatal(err)
		}
		if got := settings.values[key]; got != tc.want {
			t.Errorf("%s changed: client address = %q, want %q", tc.setting, got, tc.want)
		}
	}
}
