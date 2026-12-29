package handlers

import (
	"errors"
	"testing"

	"github.com/Silo-Server/silo-server/internal/blobstore"
)

// requireArtworkLockAnswer fails unless a settings save answered as wanted:
// accepted, or refused as a locked storage location.
func requireArtworkLockAnswer(t *testing.T, name string, err error, locked bool) {
	t.Helper()
	if !locked {
		if err != nil {
			t.Fatalf("%s: %v, want accepted", name, err)
		}
		return
	}
	if apiErr, ok := errors.AsType[*APIError](err); !ok || apiErr.Status != 409 || apiErr.Code != "artwork_storage_locked" {
		t.Fatalf("%s: %v, want artwork_storage_locked", name, err)
	}
}

// Every setting the recorded identity is built from is locked, not only the
// backend selector: the local root, and for S3 the endpoint, bucket, and key
// prefix. An auto backend that resolved to local also may not gain a bucket,
// because that flips the resolution on restart.
func TestArtworkIdentityFieldsLockOnceStorageIsRecorded(t *testing.T) {
	batch := func(stored map[string]string, values map[string]string) error {
		_, err := (&AdminHandler{SettingsRepo: &fakeServerSettingsStore{values: stored}}).UpdateAdminSettings(t.Context(), values, nil)
		return err
	}
	single := func(stored map[string]string, key, value string) error {
		_, err := (&AdminHandler{SettingsRepo: &fakeServerSettingsStore{values: stored}}).UpdateAdminSetting(t.Context(), key, value, nil)
		return err
	}
	local := func() map[string]string {
		return map[string]string{"artwork.storage_backend": "local", blobstore.IdentitySettingKey: "local|/var/lib/silo/artwork"}
	}
	localPrivate := func() map[string]string {
		stored := local()
		stored["s3.private_endpoint"] = "https://private-s3.example"
		stored["s3.private_bucket"] = "private"
		return stored
	}
	withPrefix := localPrivate()
	withPrefix["s3.private_key_prefix"] = "ops"
	// A private bucket that holds data locks before any artwork is stored,
	// while the assets location stays free to choose.
	privateOnly := func() map[string]string {
		return map[string]string{
			"artwork.storage_backend":               "local",
			"s3.private_endpoint":                   "https://private-s3.example",
			"s3.private_bucket":                     "private",
			blobstore.OperationalIdentitySettingKey: "s3|https://private-s3.example|private|",
		}
	}
	s3 := func() map[string]string {
		return map[string]string{
			"artwork.storage_backend":    "s3",
			"s3.public_endpoint":         "https://s3.example",
			"s3.public_bucket":           "artwork",
			"s3.public_key_prefix":       "cache",
			"s3.private_endpoint":        "https://private-s3.example",
			"s3.private_bucket":          "private",
			"s3.private_key_prefix":      "operations",
			blobstore.IdentitySettingKey: "s3|https://s3.example|artwork|cache",
		}
	}

	for _, tc := range []struct {
		name   string
		err    error
		locked bool
	}{
		{"local path", single(local(), "artwork.local_path", "/srv/artwork"), true},
		{"same local path", single(local(), "artwork.local_path", "/var/lib/silo/artwork"), false},
		// An explicit local backend ignores the public bucket, so adding one
		// is allowed: the artwork location does not move.
		{"bucket under explicit local", batch(local(), map[string]string{"s3.public_endpoint": "https://s3.example", "s3.public_bucket": "media"}), false},
		// A private bucket owns avatars, diagnostics, and job artifacts on a
		// local backend too, so adding, changing, or removing one is a
		// managed transition.
		{"private bucket under local", batch(local(), map[string]string{"s3.private_endpoint": "https://private-s3.example", "s3.private_bucket": "private"}), true},
		{"changed private bucket under local", single(localPrivate(), "s3.private_bucket", "other-private"), true},
		{"legacy operational bucket under local", single(local(), "s3.operational_bucket", "legacy"), true},
		{"private credentials under local", single(localPrivate(), "s3.private_region", "eu-central-1"), false},
		// A leftover prefix with no bucket names no location, and a prefix
		// that normalizes to the same value names the same one.
		{"prefix without a bucket", single(local(), "s3.private_key_prefix", "ops"), false},
		{"equivalent prefix", single(withPrefix, "s3.private_key_prefix", "ops/"), false},
		{"changed prefix", single(localPrivate(), "s3.private_key_prefix", "other"), true},
		// Host and bucket case do not matter to S3.
		{"private endpoint host case", single(localPrivate(), "s3.private_endpoint", "https://PRIVATE-S3.example"), false},
		{"recorded private bucket", single(privateOnly(), "s3.private_bucket", "other-private"), true},
		{"unrecorded assets location", single(privateOnly(), "artwork.local_path", "/srv/artwork"), false},
		{"s3.public_endpoint", single(s3(), "s3.public_endpoint", "https://other.example"), true},
		{"s3.public_bucket", single(s3(), "s3.public_bucket", "other"), true},
		{"s3.public_key_prefix", single(s3(), "s3.public_key_prefix", "elsewhere"), true},
		{"s3.private_endpoint", single(s3(), "s3.private_endpoint", "https://other-private.example"), true},
		{"s3.private_bucket", single(s3(), "s3.private_bucket", "other-private"), true},
		{"s3.private_key_prefix", single(s3(), "s3.private_key_prefix", "other-operations"), true},
		// The identity does not include credentials or the read endpoint.
		{"read endpoint", single(s3(), "s3.public_read_endpoint", "https://cdn.example"), false},
		{"public endpoint host case", single(s3(), "s3.public_endpoint", "https://S3.example"), false},
		{"public bucket case", single(s3(), "s3.public_bucket", "Artwork"), false},
		{"same bucket", batch(s3(), map[string]string{"s3.public_endpoint": "https://s3.example", "s3.public_bucket": "artwork", "s3.public_key_prefix": "cache"}), false},
	} {
		requireArtworkLockAnswer(t, tc.name, tc.err, tc.locked)
	}

	autoLocal := &fakeServerSettingsStore{values: map[string]string{blobstore.IdentitySettingKey: "local|/var/lib/silo/artwork"}}
	_, err := (&AdminHandler{SettingsRepo: autoLocal}).UpdateAdminSettings(t.Context(), map[string]string{"s3.public_endpoint": "https://s3.example", "s3.public_bucket": "media"}, nil)
	requireArtworkLockAnswer(t, "bucket under auto-local", err, true)
	if autoLocal.values["s3.public_bucket"] != "" {
		t.Fatalf("rejected write persisted: %#v", autoLocal.values)
	}
	// Clearing the bucket would resolve the s3 backend to nothing.
	if err := single(s3(), "s3.public_bucket", ""); err == nil {
		t.Fatal("clearing the recorded bucket was accepted")
	}
}
