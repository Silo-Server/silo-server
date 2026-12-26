package settingscontract

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"
)

// Keys referenced by more than one test. These are deliberately test-scoped:
// production code reads keys through generated bindings, not handwritten Go
// constants, so a parallel set of literals here would be a second source of
// truth for the very thing the manifest exists to own.
const (
	keyAudioLanguage      = "playback.audio_language"
	keyAutoPlayNext       = "playback.auto_play_next"
	keyNextUpPrompt       = "playback.next_up_prompt_seconds"
	keyPlaybackSpeed      = "player.playback_speed"
	keyPreferredQuality   = "playback.preferred_quality"
	keySubtitleAppearance = "playback.subtitle_appearance"
	keySubtitleMode       = "playback.subtitle_mode"

	jsonNull = "null"
)

// TestNumbersMatchECMAScript pins the cases where Go's own float formatting
// disagrees with ECMAScript's Number::toString, which is what RFC 8785
// requires. Every expectation below is the literal output of String(x) in
// node; a client running a conforming JCS library must agree byte for byte or
// its digest of the same manifest will differ from the server's.
func TestNumbersMatchECMAScript(t *testing.T) {
	cases := []struct{ in, want string }{
		// Go's 'g' would switch to exponential at 1e-5; ECMAScript holds off
		// until the exponent drops below -6.
		{"0.00001", "0.00001"},
		{"1e-5", "0.00001"},
		{"0.000001", "0.000001"},
		{"1e-6", "0.000001"},
		// Below the threshold both use exponential, but Go zero-pads.
		{"1e-7", "1e-7"},
		{"-1e-7", "-1e-7"},
		{"5e-324", "5e-324"},
		// Go prints negative zero as "-0"; JCS has no negative zero.
		{"-0", "0"},
		{"0", "0"},
		// Integers render without a fraction up to 1e21, exponential above.
		{"1e20", "100000000000000000000"},
		{"1e21", "1e+21"},
		{"1e22", "1e+22"},
		{"1e100", "1e+100"},
		{"3.0", "3"},
		{"1e2", "100"},
		// Shortest round-trip digits, not the exact binary value.
		{"1234567.5", "1234567.5"},
		{"0.1", "0.1"},
		{"2.50", "2.5"},
		{"-2.5", "-2.5"},
		{"1.5e300", "1.5e+300"},
		{"123.456", "123.456"},
	}

	for _, tc := range cases {
		got, err := canonicalize([]byte(tc.in))
		if err != nil {
			t.Errorf("canonicalize(%s): %v", tc.in, err)
			continue
		}
		if string(got) != tc.want {
			t.Errorf("canonicalize(%s) = %s, want %s (ECMAScript String())", tc.in, got, tc.want)
		}
	}
}

// TestStringsAreNotHTMLEscaped guards the other half of JCS string handling.
// encoding/json escapes <, > and & by default, which would silently fork the
// server's digest from every conforming client the first time a label contains
// an ampersand.
func TestStringsAreNotHTMLEscaped(t *testing.T) {
	got, err := canonicalize([]byte(`{"label":"Audio & subtitles","hint":"<auto> or >90%"}`))
	if err != nil {
		t.Fatalf("canonicalizing: %v", err)
	}
	want := `{"hint":"<auto> or >90%","label":"Audio & subtitles"}`
	if string(got) != want {
		t.Fatalf("canonicalize() = %s, want %s", got, want)
	}

	// The escapes JCS does require are still applied.
	got, err = canonicalize([]byte(`{"a":"q\"uote\\back\ttab\nline"}`))
	if err != nil {
		t.Fatalf("canonicalizing escapes: %v", err)
	}
	if want := `{"a":"q\"uote\\back\ttab\nline"}`; string(got) != want {
		t.Fatalf("canonicalize() = %s, want %s", got, want)
	}

	// Control characters below 0x20 with no short escape use \u00xx.
	got, err = canonicalize([]byte(`{"a":"\u0001"}`))
	if err != nil {
		t.Fatalf("canonicalizing control character: %v", err)
	}
	if want := `{"a":"\u0001"}`; string(got) != want {
		t.Fatalf("canonicalize() = %s, want %s", got, want)
	}
}

// TestETagCoversValueSchemas fails if the entity tag is ever narrowed back to
// manifest.json alone. The schemas decide which object values the server
// accepts, so a change to one changes the contract; if it did not move the tag,
// every client would 304 forever against validation rules that had shifted
// underneath them.
func TestETagCoversValueSchemas(t *testing.T) {
	schemas, err := SchemaBytes()
	if err != nil {
		t.Fatalf("reading value schemas: %v", err)
	}
	if len(schemas) == 0 {
		t.Fatal("no value schemas, so this test proves nothing")
	}

	manifest, err := CanonicalBytes()
	if err != nil {
		t.Fatalf("canonicalizing manifest: %v", err)
	}
	baseline, err := digestWithSchemas(manifest)
	if err != nil {
		t.Fatalf("digesting: %v", err)
	}

	live, err := ETag()
	if err != nil {
		t.Fatalf("computing ETag: %v", err)
	}
	if live != baseline {
		t.Fatalf("ETag() = %s, want the schema-inclusive digest %s", live, baseline)
	}

	if reference := sha256Of(manifest, schemas); reference != baseline {
		t.Fatalf("test digest helper disagrees with digestWithSchemas: %s vs %s",
			reference, baseline)
	}
}

func sha256Of(manifest []byte, schemas map[string][]byte) string {
	names := make([]string, 0, len(schemas))
	for name := range schemas {
		names = append(names, name)
	}
	sort.Strings(names)

	digest := sha256.New()
	digest.Write(manifest)
	for _, name := range names {
		canonical, err := canonicalize(schemas[name])
		if err != nil {
			// A deliberately-perturbed schema may not parse; hash the raw bytes
			// so the test still observes a change.
			canonical = schemas[name]
		}
		_, _ = fmt.Fprintf(digest, "\n%d:%s\n%d:", len(name), name, len(canonical))
		digest.Write(canonical)
	}
	return `"` + hex.EncodeToString(digest.Sum(nil)) + `"`
}

func TestRevisionAwareFilteringHidesNewerElements(t *testing.T) {
	optionSet := OptionSet{Options: []SuggestedOption{
		{Value: "en", IntroducedIn: 5},
		{Value: "fr", IntroducedIn: 9},
	}}
	if got := optionSet.OptionsAtRevision(5); len(got) != 1 || got[0].Value != "en" {
		t.Errorf("OptionsAtRevision(5) = %v, want [en]", got)
	}
	if got := optionSet.OptionsAtRevision(9); len(got) != 2 {
		t.Errorf("OptionsAtRevision(9) = %v, want both suggestions", got)
	}
}

// TestWidenedBoundsStayResolvableAtOlderRevisions is the case a bare scalar
// plus a revision tag could not express. player.sleep_timer_default_minutes
// ships with a 240 maximum; widening it to 480 later must not erase the 240,
// because a client pinned to the newer revision still has to talk to servers
// that enforce the older one.
func TestWidenedBoundsStayResolvableAtOlderRevisions(t *testing.T) {
	widened := &Bound{History: []BoundEntry{
		{Value: 240},
		{Value: 480, IntroducedIn: 3},
	}}

	for _, tc := range []struct {
		revision int
		want     float64
	}{
		{1, 240}, // the revision that introduced the definition
		{2, 240}, // still before the widening
		{3, 480}, // the widening itself
		{9, 480}, // and everything after it
	} {
		got, ok := widened.AtRevision(tc.revision)
		if !ok {
			t.Errorf("AtRevision(%d) found no bound", tc.revision)
			continue
		}
		if got != tc.want {
			t.Errorf("AtRevision(%d) = %g, want %g", tc.revision, got, tc.want)
		}
	}

	if got, _ := widened.Current(); got != 480 {
		t.Errorf("Current() = %g, want the newest bound 480", got)
	}

	// The server validates against its own newest bound regardless of any
	// peer's revision.
	schema := &ValueSchema{Type: TypeInteger, Minimum: fixedBound(0), Maximum: widened}
	if err := schema.ValidateValue(json.RawMessage(`480`), nil); err != nil {
		t.Errorf("ValidateValue(480) = %v, want nil", err)
	}
	if err := schema.ValidateValue(json.RawMessage(`481`), nil); err == nil {
		t.Error("481 was accepted above the widened maximum")
	}
}

// TestLoneSurrogatesAreRejected pins RFC 8785's requirement to terminate rather
// than substitute. encoding/json turns an unpaired escape into U+FFFD and
// reports success, which would have the server issue an ETag for bytes a
// conforming client must refuse.
func TestLoneSurrogatesAreRejected(t *testing.T) {
	for name, raw := range map[string]string{
		"leading alone":       `"\ud800"`,
		"trailing alone":      `"\udc00"`,
		"leading then normal": `"\ud800A"`,
		"nested in an object": `{"a":"x\udbffy"}`,
	} {
		t.Run(name, func(t *testing.T) {
			if _, err := canonicalize([]byte(raw)); err == nil {
				t.Fatalf("canonicalized %s despite a lone surrogate", raw)
			}
		})
	}

	// A well-formed pair is a real character and must survive untouched.
	encoded, err := canonicalize([]byte(`"😀"`))
	if err != nil {
		t.Fatalf("a valid surrogate pair was rejected: %v", err)
	}
	if want := "\"\U0001F600\""; string(encoded) != want {
		t.Errorf("canonicalized pair = %s, want %s", encoded, want)
	}
}

func TestValidateValueRejectsOutOfContractValues(t *testing.T) {
	manifest, err := Load()
	if err != nil {
		t.Fatalf("loading manifest: %v", err)
	}

	cases := []struct {
		name    string
		key     string
		value   string
		wantErr bool
	}{
		// The verified Android drift: the server contract stops at 3.0.
		{name: "speed at contract maximum", key: keyPlaybackSpeed, value: "3.0"},
		{name: "speed above contract maximum", key: keyPlaybackSpeed, value: "4.0", wantErr: true},

		{name: "prompt seconds not an integer", key: keyNextUpPrompt, value: "30.5", wantErr: true},

		{name: "stringly boolean rejected", key: keyAutoPlayNext, value: `"true"`, wantErr: true},

		{name: "unknown enum member", key: keySubtitleMode, value: `"sometimes"`, wantErr: true},
		{name: "legacy empty string is not a mode", key: keySubtitleMode, value: `""`, wantErr: true},

		{name: "language tag", key: keyAudioLanguage, value: `"en-US"`},
		{name: "nullable language tag", key: keyAudioLanguage, value: jsonNull},
		{name: "malformed language tag", key: keyAudioLanguage, value: `"not a language"`, wantErr: true},

		// The interface language is an open tag; null, not "", means follow the device.
		{name: "app language tag", key: "ui.app_language", value: `"pt-BR"`},
		{name: "app language follows the device", key: "ui.app_language", value: jsonNull},
		{name: "app language empty string rejected", key: "ui.app_language", value: `""`, wantErr: true},

		{name: "non-nullable boolean rejects null", key: keyAutoPlayNext, value: jsonNull, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			def, ok := manifest.Lookup(tc.key)
			if !ok {
				t.Fatalf("no definition for %q", tc.key)
			}
			err := def.ValueSchema.ValidateValue(json.RawMessage(tc.value), objSchemas)
			if tc.wantErr && err == nil {
				t.Fatalf("ValidateValue(%s) succeeded, want rejection", tc.value)
			}
			if !tc.wantErr && err != nil {
				t.Fatalf("ValidateValue(%s) = %v, want success", tc.value, err)
			}
		})
	}
}

// TestStrictUnmarshalRejectsTrailingContent covers the bytes a caller slicing a
// value out of a larger document is most likely to hand over. json.Decoder's
// More() answers false for a stray closing bracket, so relying on it let
// `true]` validate as a boolean.
func TestStrictUnmarshalRejectsTrailingContent(t *testing.T) {
	rejected := []string{
		`true]`, `true}`, `30]`, `30}`, `"always"}`, `"a" ]`,
		`true false`, `30 40`, `{} {}`, `[] []`,
	}
	for _, raw := range rejected {
		var value any
		if err := strictUnmarshal([]byte(raw), &value); err == nil {
			t.Errorf("strictUnmarshal(%s) accepted trailing content", raw)
		}
	}

	accepted := []string{`true`, `30`, `"always"`, `{"a":1}`, `[1,2]`, `null`, ` 30 `}
	for _, raw := range accepted {
		var value any
		if err := strictUnmarshal([]byte(raw), &value); err != nil {
			t.Errorf("strictUnmarshal(%s) = %v, want nil", raw, err)
		}
	}
}

// fixedBound is a bound that has never been widened, which is every bound built
// by hand in a test.
func fixedBound(value float64) *Bound {
	return &Bound{History: []BoundEntry{{Value: value}}}
}

// TestLanguageTagsAcceptWhatClientsProduce pins the shapes the narrower
// original pattern rejected. Every tag here is one a shipped client can emit
// without the user doing anything unusual.
func TestLanguageTagsAcceptWhatClientsProduce(t *testing.T) {
	wellFormed := map[string]string{
		"en":                 "en",
		"EN":                 "en",
		"en-US":              "en-US",
		"en-us":              "en-US",
		"EN-us":              "en-US",
		"en_US":              "en-US", // iOS Locale.identifier, Android Locale.toString()
		"zh-Hant-TW":         "zh-Hant-TW",
		"zh-hant-tw":         "zh-Hant-TW",
		"ca-ES-valencia":     "ca-ES-valencia",
		"ar-EG-u-nu-latn":    "ar-EG-u-nu-latn",
		"de-DE-u-co-phonebk": "de-DE-u-co-phonebk",
		"es-419":             "es-419",
		"en-US-x-private":    "en-US-x-private",
		// Extlang and private-use-only tags: the legacy length-only validator
		// accepted these, so the contract grammar must keep them storable.
		"zh-cmn":         "zh-cmn",
		"zh-yue":         "zh-yue",
		"zh-cmn-Hans-CN": "zh-cmn-Hans-CN",
		"zh-cmn-hans-cn": "zh-cmn-Hans-CN",
		"x-private":      "x-private",
		"X-Private":      "x-private",
		"x-abcd":         "x-abcd",
	}
	for input, want := range wellFormed {
		got, ok := NormalizeLanguageTag(input)
		if !ok {
			t.Errorf("NormalizeLanguageTag(%q) rejected a tag a client produces", input)
			continue
		}
		if got != want {
			t.Errorf("NormalizeLanguageTag(%q) = %q, want %q", input, got, want)
		}
	}

	// The empty string is not a language tag: "no preference" is null, which
	// the nullable flag on each language setting expresses.
	malformed := []string{"", " ", "e", "toolongprimary", "en-", "-US", "en--US", "123", "x", "x-", "x-toolongsubtag1"}
	for _, input := range malformed {
		if got, ok := NormalizeLanguageTag(input); ok {
			t.Errorf("NormalizeLanguageTag(%q) = %q, want rejection", input, got)
		}
	}
}

// TestValuesEncodingJSONWouldAcceptAreRejected covers values encoding/json
// decodes without complaint but the contract must refuse on both the validate
// and the store path.
func TestValuesEncodingJSONWouldAcceptAreRejected(t *testing.T) {
	for name, tc := range map[string]struct {
		schema *ValueSchema
		raw    json.RawMessage
	}{
		// json.Number is a string kind, so `"1.5"` unmarshals into it and Float64
		// parses the quoted digits. NormalizeValue would then store the quoted
		// form into jsonb, where every consumer reading a number disagrees.
		"quoted number":  {&ValueSchema{Type: TypeNumber}, json.RawMessage(`"1.5"`)},
		"quoted integer": {&ValueSchema{Type: TypeInteger}, json.RawMessage(`"3"`)},
		// A raw 0xff byte inside a quoted string (a client encoding text in the
		// wrong charset) is not an escape, so the surrogate scan never sees it,
		// but encoding/json turns it into U+FFFD and reports success. SQLite's
		// json_valid accepts the stored value and Postgres jsonb refuses it.
		"raw invalid UTF-8 string": {&ValueSchema{Type: TypeString}, json.RawMessage([]byte{'"', 0xff, '"'})},
		// A lone surrogate decodes to U+FFFD on SQLite and is refused outright by
		// Postgres jsonb, so every type on the validation path must refuse it.
		"lone surrogate string": {&ValueSchema{Type: TypeString}, json.RawMessage(`"\ud800"`)},
	} {
		t.Run(name, func(t *testing.T) {
			if err := tc.schema.ValidateValue(tc.raw, objSchemas); err == nil {
				t.Fatalf("%s was accepted for a %s setting", tc.raw, tc.schema.Type)
			}
			if _, err := tc.schema.NormalizeValue(tc.raw, objSchemas); err == nil {
				t.Fatalf("%s was stored for a %s setting", tc.raw, tc.schema.Type)
			}
		})
	}

	// The well-formed forms still validate, so the checks are not rejecting
	// numbers or non-ASCII text outright.
	for _, tc := range []struct {
		schema *ValueSchema
		raw    string
	}{
		{&ValueSchema{Type: TypeNumber}, `1.5`},
		{&ValueSchema{Type: TypeInteger}, `3`},
		{&ValueSchema{Type: TypeString}, `"日本語 — café 😀"`},
	} {
		if err := tc.schema.ValidateValue(json.RawMessage(tc.raw), nil); err != nil {
			t.Errorf("%s was rejected for a %s setting: %v", tc.raw, tc.schema.Type, err)
		}
	}
}

// TestObjectSchemasAcceptTheShapesClientsStore exercises every schema_ref
// against a real value.
//
// Defaults alone are insufficient: several definitions are nullable and stop
// at the null branch, while an empty-object default does not exercise dynamic
// properties. These real client shapes make every referenced schema prove its
// actual value vocabulary.
func TestObjectSchemasAcceptTheShapesClientsStore(t *testing.T) {
	manifest, err := Load()
	if err != nil {
		t.Fatalf("loading manifest: %v", err)
	}

	valid := map[string]string{
		"catalog.metadata_language_overrides": `{"ja":"en","no":"x-silo-original"}`,
		"ui.card_overlays": `{"version":2,"preset":"plate",` +
			`"style":{"size":1.4,"shape":"rounded","background":"#000000b3","textColor":"#ffffff",` +
			`"borderColor":"#ffffff26","borderWidth":1,"fontWeight":"extrabold","uppercase":false,"shadow":true},` +
			`"order":["hdr","year"],` +
			`"items":{"hdr":{"enabled":true,"position":"top-left","accentColor":"#f5c518"},` +
			`"resolution":{"enabled":true,"position":"left-edge",` +
			`"image":"` + strings.Repeat("ab", 32) + `.webp","valueImages":{"2160p":"` + strings.Repeat("cd", 32) + `.webp"}},` +
			`"rating_imdb":{"enabled":true,"position":"top-right"},` +
			`"year":{"enabled":false,"position":"right-edge","showIcon":true}}}`,
		"ui.sidebar_pins": `{"7":[{"type":"section","id":"recently-added","label":"Recently Added"}],` +
			`"12":[{"type":"collection","id":"c-9","label":"Marvel"}]}`,
		"ui.disabled_library_ids":      `[3,9]`,
		"ui.library_order":             `[9,3,1]`,
		"playback.subtitle_appearance": `{"fontSize":"large","position":"top"}`,
		// The web importer accepts computed CSS values, and multi-stop
		// gradients routinely pass 128 characters; a stored theme with one
		// must stay valid.
		"ui.custom_theme_vars": `{"color-bg":"#101014","gradient-hero":` +
			`"linear-gradient(135deg, rgba(16,16,20,0.98) 0%, rgba(28,20,44,0.94) 18%, ` +
			`rgba(44,24,64,0.9) 36%, rgba(64,28,84,0.86) 54%, rgba(84,32,104,0.82) 72%, ` +
			`rgba(104,36,124,0.78) 100%)"}`,
	}
	for key, value := range valid {
		t.Run(key, func(t *testing.T) {
			def, ok := manifest.Lookup(key)
			if !ok {
				t.Fatalf("%s is not registered", key)
			}
			if err := def.ValueSchema.ValidateValue(json.RawMessage(value), objSchemas); err != nil {
				t.Fatalf("a value the client stores was rejected: %v", err)
			}
		})
	}

	// Each schema must actually constrain something, or it is decoration.
	invalid := map[string]string{
		"catalog.metadata_language_overrides": `{"Norwegian":"not a language tag"}`,
		"ui.card_overlays":                    `{"version":2,"preset":"nonesuch","order":[],"items":{}}`,
		"ui.sidebar_pins":                     `{"7":[{"type":"bogus","id":"x","label":"L"}]}`,
		"ui.disabled_library_ids":             `[0,-1]`,
		"ui.library_order":                    `[1,1]`,
	}
	for key, value := range invalid {
		t.Run(key+" rejects", func(t *testing.T) {
			def, ok := manifest.Lookup(key)
			if !ok {
				t.Fatalf("%s is not registered", key)
			}
			if err := def.ValueSchema.ValidateValue(json.RawMessage(value), objSchemas); err == nil {
				t.Fatalf("%s was accepted", value)
			}
		})
	}
}

// The two free-position fields are bounded integers, and the default leaves
// positionY out: clients read its absence as "position decides the height".
func TestSubtitleFreePositionBounds(t *testing.T) {
	manifest, err := Load()
	if err != nil {
		t.Fatalf("loading manifest: %v", err)
	}
	def, ok := manifest.Lookup(keySubtitleAppearance)
	if !ok {
		t.Fatalf("%s is not registered", keySubtitleAppearance)
	}
	for _, value := range []string{
		`{"positionX":-20,"positionY":0}`,
		`{"positionX":20,"positionY":100,"position":"top"}`,
		`{"positionX":0}`,
	} {
		if err := def.ValueSchema.ValidateValue(json.RawMessage(value), objSchemas); err != nil {
			t.Errorf("%s was rejected: %v", value, err)
		}
	}
	for _, value := range []string{
		`{"positionX":-21}`, `{"positionX":21}`,
		`{"positionY":-1}`, `{"positionY":101}`,
		`{"positionX":1.5}`, `{"positionY":"40"}`,
		`{"positionX":null}`, `{"positionY":null}`,
	} {
		if err := def.ValueSchema.ValidateValue(json.RawMessage(value), objSchemas); err == nil {
			t.Errorf("%s was accepted", value)
		}
	}

	var defaults map[string]any
	if err := json.Unmarshal(def.DefaultValue, &defaults); err != nil {
		t.Fatalf("decoding the default: %v", err)
	}
	if defaults["positionX"] != float64(0) {
		t.Errorf("default positionX = %v, want 0", defaults["positionX"])
	}
	if y, present := defaults["positionY"]; present {
		t.Errorf("default positionY = %v, want it absent", y)
	}
}
