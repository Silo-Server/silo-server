package jellycompat

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/Silo-Server/silo-server/internal/config"
)

// A stored address nobody can open reaches apps as if none were set.
func TestAppsGetOnlyAnAddressTheyCanOpen(t *testing.T) {
	for stored, want := range map[string]string{
		"":                               "",
		"http://media.example.org:80960": "",
		"http://*:8096":                  "",
		"http://192.168.1.20:8096":       "http://192.168.1.20:8096",
		"http://127.0.0.1:8096":          "http://127.0.0.1:8096",
	} {
		cfg := &config.Config{JellyfinCompat: config.JellyfinCompatConfig{PublicURL: stored}}
		h := NewSystemHandler(func() *config.Config { return cfg })
		for field, serve := range map[string]http.HandlerFunc{"LocalAddress": h.HandlePublicInfo, "Address": h.HandleEndpoint} {
			rec := httptest.NewRecorder()
			serve(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			var body map[string]any
			if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
				t.Fatal(err)
			}
			if got, _ := body[field].(string); got != want {
				t.Errorf("%q: %s = %q, want %q", stored, field, got, want)
			}
		}
		if got := ConnectInfoForConfig(nil, map[string]string{"jellyfin_compat.public_url": stored}).PublicURL; got != want {
			t.Errorf("%q: connect info = %q, want %q", stored, got, want)
		}
	}
}
