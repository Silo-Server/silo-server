package contract

import (
	"bufio"
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
)

const contractSchemaRoot = "../../../docs/design/schemas/client-diagnostics"

func TestValidFixtures(t *testing.T) {
	fixtures := mustGlob(t, "v1/fixtures/valid/*")
	if len(fixtures) == 0 {
		t.Fatal("valid fixtures missing")
	}

	for _, fixture := range fixtures {
		fixture := fixture
		t.Run(filepath.Base(fixture), func(t *testing.T) {
			data := mustReadFixture(t, fixture)
			switch {
			case strings.HasSuffix(fixture, "device.json"):
				if _, err := ValidateDevice(data); err != nil {
					t.Fatalf("ValidateDevice() error = %v", err)
				}
			case strings.HasSuffix(fixture, ".jsonl"):
				validateLogLinesFixture(t, data)
			case strings.HasSuffix(fixture, ".json"):
				if _, err := ValidateManifest(data); err != nil {
					t.Fatalf("ValidateManifest() error = %v", err)
				}
			default:
				t.Fatalf("unexpected fixture extension: %s", fixture)
			}
		})
	}
}

func TestInvalidManifestFixtures(t *testing.T) {
	fixtures := mustGlob(t, "v1/fixtures/invalid/*.json")
	if len(fixtures) < 6 {
		t.Fatalf("invalid fixtures = %d, want at least 6", len(fixtures))
	}

	seenErrors := map[string]string{}
	for _, fixture := range fixtures {
		fixture := fixture
		t.Run(filepath.Base(fixture), func(t *testing.T) {
			_, err := ValidateManifest(mustReadFixture(t, fixture))
			if err == nil {
				t.Fatal("ValidateManifest() error = nil, want failure")
			}
			msg := err.Error()
			if prior := seenErrors[msg]; prior != "" {
				t.Fatalf("error %q also used by %s", msg, prior)
			}
			seenErrors[msg] = filepath.Base(fixture)
		})
	}
}

// The manifest is stored whole as jsonb, which writes numbers out in full, so a
// few bytes of exponent in any field, known or not, can become a huge row.
func TestValidateManifestBoundsExpandedNumbers(t *testing.T) {
	withExtension := func(t *testing.T, extension string) []byte {
		t.Helper()
		base := strings.TrimSpace(string(mustReadFixture(t, "v1/fixtures/valid/android-tv-crash-ueh.json")))
		return []byte(strings.TrimSuffix(base, "}") + `,"extension":` + extension + "}")
	}

	for name, extension := range map[string]string{
		"float64 range":     `[1e308, 1.7976931348623157E+308, 5e-324, -2.5e-10, 1.5E+3]`,
		"long plain digits": strings.Repeat("9", 400),
		"exponent in text":  `"1e100000"`,
	} {
		t.Run("accepts "+name, func(t *testing.T) {
			if _, err := ValidateManifest(withExtension(t, extension)); err != nil {
				t.Fatalf("ValidateManifest() error = %v", err)
			}
		})
	}

	const exponentErr = "manifest: number exponents must be between -400 and 400"
	for name, tc := range map[string]struct{ extension, wantErr string }{
		"large exponent":          {`1e100000`, exponentErr},
		"small exponent":          {`0E-16000`, exponentErr},
		"nested":                  {`{"a":[{"b":1e401}]}`, exponentErr},
		"repeated key":            {`{"a":1e401,"a":1}`, exponentErr},
		"exponent past int range": {`1e99999999999999999999`, exponentErr},
		"many large numbers":      {"[" + strings.Repeat("1e400,", 1000) + "1]", "manifest: numbers are too large in total"},
	} {
		t.Run("rejects "+name, func(t *testing.T) {
			_, err := ValidateManifest(withExtension(t, tc.extension))
			if err == nil || err.Error() != tc.wantErr {
				t.Fatalf("ValidateManifest() error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

func TestAttrRegistryStaysInSync(t *testing.T) {
	var registry struct {
		Categories map[string]map[string]struct {
			Type string `json:"type"`
		} `json:"categories"`
	}
	if err := json.Unmarshal(mustReadFixture(t, "v1/attr-registry.json"), &registry); err != nil {
		t.Fatalf("parse attr-registry.json: %v", err)
	}

	got := make(map[string]map[string]string, len(registry.Categories))
	for category, keys := range registry.Categories {
		got[category] = make(map[string]string, len(keys))
		for key, spec := range keys {
			got[category][key] = spec.Type
		}
	}
	want := make(map[string]map[string]string, len(attrRegistry))
	for category, keys := range attrRegistry {
		want[category] = make(map[string]string, len(keys))
		for key, valueType := range keys {
			want[category][key] = string(valueType)
		}
	}

	if !mapsEqual(got, want) {
		t.Fatalf("attr registry mismatch\ngot:  %#v\nwant: %#v", got, want)
	}
}

func TestValidateLogLineDropsUnregisteredAttrs(t *testing.T) {
	line := []byte(`{"ts":"2026-07-19T18:22:29Z","run":"run_1","lvl":"I","cat":"playback","tag":"Player","msg":"started","attrs":{"sink":"HDMI","unregistered":"drop-me"}}`)
	got, err := ValidateLogLine(line)
	if err != nil {
		t.Fatalf("ValidateLogLine() error = %v", err)
	}
	if _, ok := got.Attrs["sink"]; !ok {
		t.Fatalf("registered attr missing: %#v", got.Attrs)
	}
	if _, ok := got.Attrs["unregistered"]; ok {
		t.Fatalf("unregistered attr was not dropped: %#v", got.Attrs)
	}
}

func validateLogLinesFixture(t *testing.T, data []byte) {
	t.Helper()

	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 1024), 1024*1024)
	lineCount := 0
	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		lineCount++
		if _, err := ValidateLogLine(line); err != nil {
			t.Fatalf("line %d: ValidateLogLine() error = %v", lineCount, err)
		}
	}
	if err := scanner.Err(); err != nil {
		t.Fatalf("scan loglines fixture: %v", err)
	}
	if lineCount == 0 {
		t.Fatal("loglines fixture has no log lines")
	}
}

func mustGlob(t *testing.T, pattern string) []string {
	t.Helper()
	matches, err := filepath.Glob(filepath.Join(contractSchemaRoot, filepath.FromSlash(pattern)))
	if err != nil {
		t.Fatalf("glob %s: %v", pattern, err)
	}
	for i, match := range matches {
		rel, err := filepath.Rel(contractSchemaRoot, match)
		if err != nil {
			t.Fatalf("rel %s: %v", match, err)
		}
		matches[i] = filepath.ToSlash(rel)
	}
	sort.Strings(matches)
	return matches
}

func mustReadFixture(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(filepath.Join(contractSchemaRoot, filepath.FromSlash(path)))
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func mapsEqual(got, want map[string]map[string]string) bool {
	if len(got) != len(want) {
		return false
	}
	for category, gotKeys := range got {
		wantKeys, ok := want[category]
		if !ok || len(gotKeys) != len(wantKeys) {
			return false
		}
		for key, gotType := range gotKeys {
			if wantKeys[key] != gotType {
				return false
			}
		}
	}
	return true
}
