// Package contract holds the conformance gate for the checked-in playback
// protocol v3 JSON Schemas.
//
// The schemas under docs/design/schemas/playback-v3 are what Android, Apple and
// web vendor to prove conformance, so they are only worth anything while they
// still describe the Go types that actually serve traffic. Nothing else forces
// that: a schema is data, and data does not fail to compile when a struct tag
// or a bound moves. These tests are the force — they compile every schema,
// validate the server-generated golden bodies against it, and pin the
// required-field sets to the Go contract they were derived from.
package contract

import (
	"bytes"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/Silo-Server/silo-server/internal/playback"
)

const (
	schemaRootV3 = "../../../docs/design/schemas/playback-v3"
	goldenRootV3 = "../testdata/protocol_v3"
)

// fixtureSchemasV3 dispatches a fixture to its schema by filename suffix, which
// is what lets an invalid fixture carry a descriptive prefix
// ("bandwidth-below-minimum-start_request.json") without a second index to keep
// in step.
var fixtureSchemasV3 = map[string]string{
	"start_request.json":       "start-request.schema.json",
	"replan_request.json":      "replan-request.schema.json",
	"decision_response.json":   "decision-response.schema.json",
	"capability_response.json": "capability-response.schema.json",
	"error_response.json":      "error-response.schema.json",
	"route_event.json":         "route-event.schema.json",
}

func TestValidFixtures(t *testing.T) {
	schemas := compileSchemasV3(t)
	fixtures := mustGlob(t, filepath.Join(schemaRootV3, "v3", "fixtures", "valid", "*.json"))
	for name := range fixtureSchemasV3 {
		if _, err := os.Stat(filepath.Join(schemaRootV3, "v3", "fixtures", "valid", name)); err != nil {
			t.Fatalf("missing canonical valid fixture %s: %v", name, err)
		}
	}

	for _, fixture := range fixtures {
		t.Run(filepath.Base(fixture), func(t *testing.T) {
			if err := validateFixture(t, schemas, fixture); err != nil {
				t.Fatalf("validate: %v", err)
			}
		})
	}
}

// The conformance matrix embeds complete wire requests and responses inside a
// larger cross-message document. Validate those nested bodies too: decoding
// through Go structs first would normalize JSON null arrays to nil and conceal
// a corpus that strict client decoders cannot consume.
func TestConformanceMatrixEmbeddedWireBodiesSatisfySchemas(t *testing.T) {
	schemas := compileSchemasV3(t)
	matrix := decodeJSONValue(t, mustReadFile(t, filepath.Join(goldenRootV3, "conformance_matrix.json"))).(map[string]any)

	validate := func(scenarioName, schemaName string, value any) {
		t.Helper()
		if err := schemas[schemaName].Validate(value); err != nil {
			t.Errorf("scenario %q embedded %s: %v", scenarioName, schemaName, err)
		}
	}
	reject := func(scenarioName, schemaName string, value any) {
		t.Helper()
		if err := schemas[schemaName].Validate(value); err == nil {
			t.Errorf("scenario %q embedded %s is expected to be rejected", scenarioName, schemaName)
		}
	}
	for _, raw := range matrix["planner_scenarios"].([]any) {
		scenario := raw.(map[string]any)
		validate(scenario["name"].(string), "start-request.schema.json", scenario["request"])
	}
	for _, raw := range matrix["replan_scenarios"].([]any) {
		scenario := raw.(map[string]any)
		name := scenario["name"].(string)
		request := scenario["request"].(map[string]any)
		validate(name, "replan-request.schema.json", request)
		switch request["operation"] {
		case string(playback.ReplanOperationTrackChangeV3), string(playback.ReplanOperationQualityChangeV3), string(playback.ReplanOperationOutputChangeV3), string(playback.ReplanOperationSeekReanchorV3):
			if failure, ok := request["failure"]; ok {
				t.Errorf("scenario %q intent-only replan carries failure = %#v", name, failure)
			}
		}
	}
	protocolSchemas := map[string]string{
		"start_request":      "start-request.schema.json",
		"replan_request":     "replan-request.schema.json",
		"route_event":        "route-event.schema.json",
		"persisted_decision": "decision-response.schema.json",
	}
	for _, raw := range matrix["protocol_scenarios"].([]any) {
		scenario := raw.(map[string]any)
		input := scenario["input"].(map[string]any)
		expected := scenario["expected"].(map[string]any)
		expectsRejection := expected["error"] != nil && expected["http_status"].(float64) >= http.StatusBadRequest
		for field, schemaName := range protocolSchemas {
			if value, ok := input[field]; ok {
				if expectsRejection {
					reject(scenario["name"].(string), schemaName, value)
				} else {
					validate(scenario["name"].(string), schemaName, value)
				}
			}
		}
	}
}

// TestInvalidFixturesAreRejected requires each negative fixture to fail for its
// own reason. Distinct messages are the point: the corpus is how a client
// proves its validator rejects the same bodies for the same causes, and two
// fixtures collapsing onto one error would let a whole class of violation go
// untested on every platform.
func TestInvalidFixturesAreRejected(t *testing.T) {
	schemas := compileSchemasV3(t)
	fixtures := mustGlob(t, filepath.Join(schemaRootV3, "v3", "fixtures", "invalid", "*.json"))
	// A floor rather than an exact count: adding a negative case is free,
	// while quietly deleting the corpus would leave this test passing on
	// nothing.
	if len(fixtures) < 12 {
		t.Fatalf("invalid fixtures = %d, want at least 12", len(fixtures))
	}

	seenErrors := map[string]string{}
	for _, fixture := range fixtures {
		name := filepath.Base(fixture)
		t.Run(name, func(t *testing.T) {
			err := validateFixture(t, schemas, fixture)
			if err == nil {
				t.Fatal("validate error = nil, want failure")
			}
			msg := err.Error()
			if prior := seenErrors[msg]; prior != "" {
				t.Fatalf("error %q also used by %s", msg, prior)
			}
			seenErrors[msg] = name
		})
	}
}

// TestResponseSchemaRequiredFieldsMatchGoTags derives the required set from the
// Go structs instead of restating it. A response field without `omitempty` is
// always on the wire, so it must be required; one with `omitempty` can vanish,
// so it must not be. That equivalence is what makes adding a field to a
// response struct a compile-clean but test-failing change until the schema
// catches up.
func TestResponseSchemaRequiredFieldsMatchGoTags(t *testing.T) {
	cases := []struct {
		schema string
		path   []string
		value  any
	}{
		{"decision-response.schema.json", nil, playback.DecisionResponseV3{}},
		{"decision-response.schema.json", []string{"$defs", "terminal"}, playback.TerminalV3{}},
		{"decision-response.schema.json", []string{"$defs", "track_identity"}, playback.TrackIdentityV3{}},
		{"decision-response.schema.json", []string{"$defs", "transformation"}, playback.TransformationV3{}},
		{"decision-response.schema.json", []string{"$defs", "plan"}, playback.PlanV3{}},
		{"decision-response.schema.json", []string{"$defs", "plan", "properties", "bandwidth_limit"}, playback.BandwidthLimitV3{}},
		{"decision-response.schema.json", []string{"$defs", "plan", "properties", "selected_tracks"}, playback.SelectedTracksV3{}},
		{"decision-response.schema.json", []string{"$defs", "stream"}, playback.StreamV3{}},
		{"decision-response.schema.json", []string{"$defs", "timeline"}, playback.TimelineV3{}},
		{"decision-response.schema.json", []string{"$defs", "effective_recipe"}, playback.EffectiveRecipeV3{}},
		{"decision-response.schema.json", []string{"$defs", "claims"}, playback.ValidationClaimsV3{}},
		{"decision-response.schema.json", []string{"$defs", "claims", "properties", "video"}, playback.VideoClaimsV3{}},
		{"decision-response.schema.json", []string{"$defs", "claims", "properties", "audio"}, playback.AudioClaimsV3{}},
		{"decision-response.schema.json", []string{"$defs", "claims", "properties", "subtitles"}, playback.SubtitleClaimsV3{}},
		{"decision-response.schema.json", []string{"$defs", "subtitle_decision"}, playback.SubtitleDecisionV3{}},
		{"decision-response.schema.json", []string{"$defs", "subtitle_decision", "properties", "artifact"}, playback.SubtitleArtifactV3{}},
		{"decision-response.schema.json", []string{"$defs", "subtitle_decision", "properties", "embedded"}, playback.EmbeddedSubtitleV3{}},
		{"decision-response.schema.json", []string{"$defs", "subtitle_inventory_item"}, playback.SubtitleInventoryItemV3{}},
		{"decision-response.schema.json", []string{"$defs", "applied_quirk"}, playback.AppliedQuirkV3{}},
		{"decision-response.schema.json", []string{"$defs", "available_quality"}, playback.AvailableQualityV3{}},
		{"decision-response.schema.json", []string{"$defs", "degradation_warning"}, playback.DegradationWarningV3{}},
		{"decision-response.schema.json", []string{"$defs", "source_descriptor"}, playback.SourceDescriptorV3{}},
		{"capability-response.schema.json", nil, playback.CapabilityResponseV3{}},
		{"capability-response.schema.json", []string{"$defs", "transformation"}, playback.TransformationV3{}},
		{"error-response.schema.json", nil, playback.ErrorResponseV3{}},
	}

	for _, tc := range cases {
		label := tc.schema
		if len(tc.path) > 0 {
			label += ":" + strings.Join(tc.path, ".")
		}
		t.Run(label, func(t *testing.T) {
			node := schemaValue(t, mustReadObject(t, filepath.Join(schemaRootV3, "v3", tc.schema)), tc.path...)
			assertStringsEqual(t, label+".required", optionalSchemaStrings(t, node, "required"), alwaysSerializedFields(t, tc.value))
		})
	}
}

// TestRequestSchemasShareIdenticalDefs pins the one thing two copies of a
// definition can never be trusted to keep on their own. Start and replan
// deserialize the *same* Go types — ClientCodecCapabilitiesV3 and
// ClientPlaybackContextV3 — through the same validator, so any $def they both
// declare must be byte-identical. Adding a field to one schema and not the
// other compiles, validates, and ships a contract that lies about one of the
// two endpoints; this is what catches it.
func TestRequestSchemasShareIdenticalDefs(t *testing.T) {
	start := schemaValue(t, mustReadObject(t, filepath.Join(schemaRootV3, "v3", "start-request.schema.json")), "$defs").(map[string]any)
	replan := schemaValue(t, mustReadObject(t, filepath.Join(schemaRootV3, "v3", "replan-request.schema.json")), "$defs").(map[string]any)

	shared := make([]string, 0, len(start))
	for name := range start {
		if _, ok := replan[name]; ok {
			shared = append(shared, name)
		}
	}
	sort.Strings(shared)
	if !slices.Contains(shared, "client_playback_context") || !slices.Contains(shared, "client_capabilities") {
		t.Fatalf("shared $defs = %v, want the client contract definitions in both request schemas", shared)
	}
	for _, name := range shared {
		if !reflect.DeepEqual(start[name], replan[name]) {
			t.Errorf("$defs.%s differs between start-request and replan-request; both deserialize the same Go type", name)
		}
	}
}

func compileSchemasV3(t *testing.T) map[string]*jsonschema.Schema {
	t.Helper()

	paths := mustGlob(t, filepath.Join(schemaRootV3, "v3", "*.schema.json"))
	if len(paths) != len(fixtureSchemasV3) {
		t.Fatalf("schemas = %d, want %d", len(paths), len(fixtureSchemasV3))
	}

	compiled := make(map[string]*jsonschema.Schema, len(paths))
	for _, path := range paths {
		name := filepath.Base(path)
		compiler := jsonschema.NewCompiler()
		doc, err := jsonschema.UnmarshalJSON(bytes.NewReader(mustReadFile(t, path)))
		if err != nil {
			t.Fatalf("parse %s: %v", name, err)
		}
		if err := compiler.AddResource(name, doc); err != nil {
			t.Fatalf("register %s: %v", name, err)
		}
		schema, err := compiler.Compile(name)
		if err != nil {
			t.Fatalf("compile %s: %v", name, err)
		}
		compiled[name] = schema
	}
	return compiled
}

func validateFixture(t *testing.T, schemas map[string]*jsonschema.Schema, path string) error {
	t.Helper()

	name := filepath.Base(path)
	schemaName := ""
	for suffix, candidate := range fixtureSchemasV3 {
		if strings.HasSuffix(name, suffix) {
			schemaName = candidate
			break
		}
	}
	if schemaName == "" {
		t.Fatalf("no schema dispatches %s", name)
	}
	schema, ok := schemas[schemaName]
	if !ok {
		t.Fatalf("schema %s was not compiled", schemaName)
	}
	instance, err := jsonschema.UnmarshalJSON(bytes.NewReader(mustReadFile(t, path)))
	if err != nil {
		t.Fatalf("parse %s: %v", name, err)
	}
	return schema.Validate(instance)
}

// alwaysSerializedFields returns the JSON names encoding/json always writes for
// value: every tagged field without `omitempty`.
func alwaysSerializedFields(t *testing.T, value any) []string {
	t.Helper()

	typ := reflect.TypeOf(value)
	if typ.Kind() != reflect.Struct {
		t.Fatalf("%T is not a struct", value)
	}
	names := make([]string, 0, typ.NumField())
	for i := range typ.NumField() {
		field := typ.Field(i)
		if !field.IsExported() {
			continue
		}
		parts := strings.Split(field.Tag.Get("json"), ",")
		if parts[0] == "-" || parts[0] == "" {
			t.Fatalf("%s.%s has no json name", typ.Name(), field.Name)
		}
		if slices.Contains(parts[1:], "omitempty") {
			continue
		}
		names = append(names, parts[0])
	}
	return names
}

func mustGlob(t *testing.T, pattern string) []string {
	t.Helper()
	matches, err := filepath.Glob(pattern)
	if err != nil {
		t.Fatalf("glob %s: %v", pattern, err)
	}
	sort.Strings(matches)
	return matches
}

func mustReadFile(t *testing.T, path string) []byte {
	t.Helper()
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read %s: %v", path, err)
	}
	return data
}

func decodeJSONValue(t *testing.T, body []byte) any {
	t.Helper()
	var value any
	if err := json.Unmarshal(body, &value); err != nil {
		t.Fatal(err)
	}
	return value
}

func mustReadObject(t *testing.T, path string) map[string]any {
	t.Helper()
	var obj map[string]any
	if err := json.Unmarshal(mustReadFile(t, path), &obj); err != nil {
		t.Fatalf("parse %s: %v", path, err)
	}
	return obj
}

func schemaStrings(t *testing.T, root any, path ...string) []string {
	t.Helper()
	value := schemaValue(t, root, path...)
	items, ok := value.([]any)
	if !ok {
		t.Fatalf("%s is %T, want array", strings.Join(path, "."), value)
	}
	out := make([]string, 0, len(items))
	for _, item := range items {
		s, ok := item.(string)
		if !ok {
			t.Fatalf("%s item is %T, want string", strings.Join(path, "."), item)
		}
		out = append(out, s)
	}
	return out
}

// optionalSchemaStrings reads a string array that may be absent, so a schema
// object with no required fields compares as an empty set rather than failing
// the lookup.
func optionalSchemaStrings(t *testing.T, root any, key string) []string {
	t.Helper()
	obj, ok := root.(map[string]any)
	if !ok {
		t.Fatalf("schema node is %T, want object", root)
	}
	if _, present := obj[key]; !present {
		return nil
	}
	return schemaStrings(t, root, key)
}

// schemaValue walks a schema document by literal keys. Array positions are
// addressed by their decimal index ("allOf", "0"), which keeps conditional
// subschemas reachable without a second traversal shape.
func schemaValue(t *testing.T, root any, path ...string) any {
	t.Helper()
	current := root
	for i, key := range path {
		switch node := current.(type) {
		case map[string]any:
			next, ok := node[key]
			if !ok {
				t.Fatalf("missing schema path %s", strings.Join(path[:i+1], "."))
			}
			current = next
		case []any:
			index, err := strconv.Atoi(key)
			if err != nil || index < 0 || index >= len(node) {
				t.Fatalf("schema path %s does not index an array of %d", strings.Join(path[:i+1], "."), len(node))
			}
			current = node[index]
		default:
			t.Fatalf("schema path %s traverses a %T", strings.Join(path[:i+1], "."), current)
		}
	}
	return current
}

func assertStringsEqual(t *testing.T, label string, got, want []string) {
	t.Helper()
	got = append([]string(nil), got...)
	want = append([]string(nil), want...)
	sort.Strings(got)
	sort.Strings(want)
	if !slices.Equal(got, want) {
		t.Fatalf("%s mismatch\ngot:  %v\nwant: %v", label, got, want)
	}
}
