package handlers

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

// A false "changed" stops every artwork write until a restart that changes
// nothing; a missed one lets a server lock itself out of starting.
func TestStorageLocationChanged(t *testing.T) {
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "config"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(dir, "config"), filepath.Join(dir, "lib")); err != nil {
		t.Fatal(err)
	}
	folder := func(path string) map[string]string { return map[string]string{artworkLocalPathKey: path} }
	bucket := map[string]string{s3PublicEndpointKey: "https://s3.example", s3PublicBucketKey: "media"}
	for _, tc := range []struct {
		name           string
		running, saved map[string]string
		want           bool
	}{
		{name: "nothing saved"},
		{name: "other setting", saved: map[string]string{"server.name": "Casa"}},
		{name: "default folder saved", saved: folder(config.EffectiveAdminSettings(nil)[artworkLocalPathKey])},
		{name: "same folder by another path", running: folder(filepath.Join(dir, "lib", "artwork")), saved: folder(filepath.Join(dir, "config", "artwork"))},
		{name: "other folder", running: folder(filepath.Join(dir, "lib", "artwork")), saved: folder(filepath.Join(dir, "other")), want: true},
		{name: "bucket switches automatic storage", saved: bucket, want: true},
		{name: "same bucket, new key", running: bucket, saved: map[string]string{s3PublicEndpointKey: "https://S3.example", s3PublicBucketKey: "Media", "s3.public_access_key": "new"}},
		{name: "private bucket", saved: map[string]string{s3PrivateEndpointKey: "https://s3.example", s3PrivateBucketKey: "private"}, want: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := StorageLocationChanged(tc.running, tc.saved); got != tc.want {
				t.Fatalf("changed = %v, want %v", got, tc.want)
			}
		})
	}
}
