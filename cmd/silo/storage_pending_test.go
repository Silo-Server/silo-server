package main

import (
	"maps"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

// A false "changed" here would stop every artwork write until a restart that
// changes nothing; a missed one lets a server lock itself out of starting.
func TestStorageLocationPending(t *testing.T) {
	bucket := map[string]string{"s3.public_endpoint": "https://s3.example", "s3.public_bucket": "media"}
	for _, tc := range []struct {
		name         string
		start, saved map[string]string
		env          config.EnvSettings
		want         bool
	}{
		{name: "nothing saved"},
		{name: "other setting", saved: map[string]string{"server.name": "Casa"}},
		{name: "default folder saved", saved: map[string]string{"artwork.local_path": config.EffectiveAdminSettings(nil)["artwork.local_path"]}},
		{name: "other folder", saved: map[string]string{"artwork.local_path": "/srv/other"}, want: true},
		{name: "bucket switches automatic storage", saved: bucket, want: true},
		{name: "same bucket, new key", start: bucket, saved: map[string]string{"s3.public_endpoint": "https://S3.example", "s3.public_bucket": "media", "s3.public_access_key": "new"}},
		{name: "private bucket", saved: map[string]string{"s3.private_endpoint": "https://s3.example", "s3.private_bucket": "private"}, want: true},
		{name: "environment wins over a saved folder", saved: map[string]string{"artwork.local_path": "/srv/other"},
			start: map[string]string{"artwork.local_path": "/srv/env"},
			env:   config.EnvSettings{{Var: "SILO_ARTWORK_PATH", Key: "artwork.local_path", Value: "/srv/env"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			saved := maps.Clone(tc.saved)
			if got := storageLocationPending(tc.start, tc.env)(saved); got != tc.want {
				t.Fatalf("pending = %v, want %v", got, tc.want)
			}
			if !maps.Equal(saved, tc.saved) {
				t.Fatal("the saved settings were changed")
			}
		})
	}
}
