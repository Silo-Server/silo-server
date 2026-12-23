package profileavatar

import (
	"bytes"
	"encoding/json"
	"flag"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var updateLabels = flag.Bool("update-avatar-labels", false, "refresh the server's avatar names from the synced translation catalog")

// Embedding all web messages would add the entire web translation bundle to
// the server. Keep only the literal names the picker needs.
func TestAvatarLabels(t *testing.T) {
	const sources = "../../web/src/locales"
	if _, err := os.Stat(sources); os.IsNotExist(err) && !*updateLabels {
		t.Skip("Go CI omits web/src/locales from its sparse checkout. Comparing with the translation sources requires a full checkout.")
	}
	paths, err := filepath.Glob(filepath.Join(sources, "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	if len(paths) == 0 {
		t.Fatalf("no translation sources in %s. Refresh avatar labels from a full checkout", sources)
	}
	// Preserve the catalog’s JSON escapes for bidirectional text in pseudo-locales.
	all := make(map[string]map[string]json.RawMessage)
	for _, path := range paths {
		raw, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		var messages map[string]json.RawMessage
		if err := json.Unmarshal(raw, &messages); err != nil {
			t.Fatal(err)
		}
		names := make(map[string]json.RawMessage)
		for key, message := range messages {
			name, ok := strings.CutPrefix(key, "profiles.farm.")
			if !ok {
				continue
			}
			var parts []struct {
				Type  int             `json:"type"`
				Value json.RawMessage `json:"value"`
			}
			if err := json.Unmarshal(message, &parts); err != nil || len(parts) != 1 || parts[0].Type != 0 || len(parts[0].Value) <= 2 || parts[0].Value[0] != '"' {
				t.Fatalf("%s: %s must be a plain label", path, key)
			}
			names[strings.ReplaceAll(name, "_", "-")] = parts[0].Value
		}
		all[strings.TrimSuffix(filepath.Base(path), ".json")] = names
	}
	data, err := json.MarshalIndent(all, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	data = append(data, '\n')
	if *updateLabels {
		if err := os.WriteFile("labels.json", data, 0644); err != nil {
			t.Fatal(err)
		}
	} else if !bytes.Equal(data, labelData) {
		t.Fatal("run go test ./internal/profileavatar -run '^TestAvatarLabels$' -update-avatar-labels")
	}
}

// Check every shipped language independently of the source catalogs. An
// incomplete projection would leave accessible names blank on every client.
func TestEmbeddedAvatarLabels(t *testing.T) {
	if labels["en"] == nil {
		t.Fatal("missing English fallback")
	}
	for locale, names := range labels {
		for _, group := range groups {
			if names[group.category] == "" {
				t.Errorf("%s: missing category %s", locale, group.category)
			}
			for _, icon := range group.icons {
				if names[icon] == "" {
					t.Errorf("%s: missing preset %s", locale, icon)
				}
			}
		}
	}
}

func TestCatalogArtwork(t *testing.T) {
	seen := map[string]bool{}
	for _, category := range Catalog("en", nil).Categories {
		for _, preset := range category.Presets {
			if seen[preset.ID] || preset.URL != "/profile-avatars/"+preset.ID+".png" || Reference("p", preset.ID) != PresetPrefix+preset.ID {
				t.Fatalf("invalid or duplicate preset %v", preset)
			}
			seen[preset.ID] = true
			data, err := os.ReadFile("../../web/public" + preset.URL)
			if err != nil {
				t.Fatal(err)
			}
			cfg, err := png.DecodeConfig(bytes.NewReader(data))
			if err != nil || cfg.Width != 256 || cfg.Height != 256 {
				t.Fatalf("%s: expected a 256x256 PNG: %v", preset.ID, err)
			}
		}
	}
	files, err := filepath.Glob("../../web/public/profile-avatars/*.png")
	if err != nil || len(files) != len(seen) {
		t.Fatalf("%d images for %d presets: %v", len(files), len(seen), err)
	}
}
