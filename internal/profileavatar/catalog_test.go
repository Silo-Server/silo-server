package profileavatar

import (
	"bytes"
	"encoding/json"
	"flag"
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

func TestCatalogServesPseudoLocalesOnlyByExactName(t *testing.T) {
	labels := loadLabels().labels
	for locale, want := range map[string]string{
		"en-GB": labels["en"]["animals"],
		"ar-SA": labels["ar"]["animals"],
		"en-XA": labels["en-XA"]["animals"], // debug builds ask for it by name
	} {
		if got := Catalog(locale, nil).Categories[0].Label; got != want {
			t.Errorf("Catalog(%q) animals label = %q, want %q", locale, got, want)
		}
	}
}
