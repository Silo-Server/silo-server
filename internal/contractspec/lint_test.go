package contractspec

import (
	"encoding/json"
	"fmt"
	"strings"
	"sync"
	"testing"

	contracts "github.com/Silo-Server/silo-server/contracts/api/v2"
)

// TestCommittedArtifactPassesLint is the spec-lint gate over the committed
// artifact and its breaking-change approvals, which the compatibility check
// reads only when a change touches either.
func TestCommittedArtifactPassesLint(t *testing.T) {
	if _, err := LoadApprovals(contracts.FS); err != nil {
		t.Errorf("committed breaking-change approvals: %v", err)
	}
	if findings := Lint(contracts.OpenAPI); len(findings) != 0 {
		t.Fatalf("committed openapi.json fails lint:\n  %s", strings.Join(findings, "\n  "))
	}
	if findings := Lint(seedDocument(t)); len(findings) != 0 {
		t.Fatalf("seed document fails lint: %v", findings)
	}
	// A shapePending entry must name a member, so it can't outlive a rename.
	var doc document
	if err := json.Unmarshal(contracts.OpenAPI, &doc); err != nil {
		t.Fatal(err)
	}
	for where := range shapePending {
		name, member, _ := strings.Cut(strings.TrimPrefix(where, "components.schemas."), ".")
		if s := doc.Components.Schemas[name]; s == nil || s.Properties[member] == nil {
			t.Errorf("%s: shapePending entry names no member", where)
		}
	}
}

// Seeded rule tests need only the operations they mutate. The committed artifact
// gates above and in diff_test.go still validate the complete document.
var seededDocument = sync.OnceValues(func() ([]byte, error) {
	var doc map[string]any
	if err := json.Unmarshal(contracts.OpenAPI, &doc); err != nil {
		return nil, err
	}
	paths := doc["paths"].(map[string]any)
	keptPaths := map[string]any{}
	for _, path := range []string{"/api/v2/system/info", "/api/v2/openapi.json", "/api/v2/profiles/{id}", "/api/v2/progress", "/api/v2/system/setup"} {
		operation, ok := paths[path]
		if !ok {
			return nil, fmt.Errorf("seed operation missing: %s", path)
		}
		keptPaths[path] = operation
	}
	allSchemas := schemas(doc)
	keptSchemas := map[string]any{}
	var retainReferences func(any)
	retainReferences = func(value any) {
		switch v := value.(type) {
		case map[string]any:
			if ref, ok := v["$ref"].(string); ok && strings.HasPrefix(ref, "#/components/schemas/") {
				name := strings.TrimPrefix(ref, "#/components/schemas/")
				if _, seen := keptSchemas[name]; !seen {
					keptSchemas[name] = allSchemas[name]
					retainReferences(allSchemas[name])
				}
			}
			for _, child := range v {
				retainReferences(child)
			}
		case []any:
			for _, child := range v {
				retainReferences(child)
			}
		}
	}
	retainReferences(keptPaths)
	doc["paths"] = keptPaths
	doc["components"].(map[string]any)["schemas"] = keptSchemas
	return json.Marshal(doc)
})

func seedDocument(t *testing.T) []byte {
	t.Helper()
	data, err := seededDocument()
	if err != nil {
		t.Fatal(err)
	}
	return data
}

// mutate decodes a fresh seeded document, applies fn, and re-encodes it.
func mutate(t *testing.T, fn func(doc map[string]any)) []byte {
	t.Helper()
	var doc map[string]any
	if err := json.Unmarshal(seedDocument(t), &doc); err != nil {
		t.Fatal(err)
	}
	fn(doc)
	out, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func op(doc map[string]any, path, method string) map[string]any {
	return doc["paths"].(map[string]any)[path].(map[string]any)[method].(map[string]any)
}

func schemas(doc map[string]any) map[string]any {
	return doc["components"].(map[string]any)["schemas"].(map[string]any)
}

// TestLintSeededFailures seeds each rule violation into a copy of the
// committed artifact and proves the lint names it.
func TestLintSeededFailures(t *testing.T) {
	const info = "/api/v2/system/info"
	cases := map[string]struct {
		seed func(doc map[string]any)
		want string
	}{
		"deprecated flag without the extension": {
			seed: func(doc map[string]any) { op(doc, info, "get")["deprecated"] = true },
			want: "GET /api/v2/system/info: deprecated: true without x-silo-deprecation",
		},
		"duplicate operation id": {
			seed: func(doc map[string]any) { op(doc, info, "get")["operationId"] = "getOpenAPIDocument" },
			want: `operationId "getOpenAPIDocument" duplicates`,
		},
		"anonymous response schema": {
			seed: func(doc map[string]any) {
				content := op(doc, info, "get")["responses"].(map[string]any)["200"].(map[string]any)["content"].(map[string]any)
				content["application/json"] = map[string]any{"schema": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}, "additionalProperties": false}}
			},
			want: "anonymous object schema",
		},
		"undocumented implied status": {
			seed: func(doc map[string]any) { delete(op(doc, info, "get")["responses"].(map[string]any), "406") },
			want: "status 406 is implied by class public but not documented",
		},
		"undocumented gated status": {
			seed: func(doc map[string]any) {
				o := op(doc, info, "get")
				o["x-silo-class"] = "authenticated"
				o["security"] = []any{map[string]any{"bearerAuth": []any{}}}
			},
			want: "status 401 is implied by class authenticated but not documented",
		},
		"missing success status": {
			seed: func(doc map[string]any) { delete(op(doc, info, "get")["responses"].(map[string]any), "200") },
			want: "no success status is documented",
		},
		"default response": {
			seed: func(doc map[string]any) {
				op(doc, info, "get")["responses"].(map[string]any)["default"] = map[string]any{"description": "Error"}
			},
			want: "a default response hides undocumented statuses",
		},
		"missing class extension": {
			seed: func(doc map[string]any) { delete(op(doc, info, "get"), "x-silo-class") },
			want: "x-silo-class is missing",
		},
		"missing security on non-public operation": {
			seed: func(doc map[string]any) { op(doc, info, "get")["x-silo-class"] = "authenticated" },
			want: "class authenticated requires the bearerAuth security scheme",
		},
		"guest operation that takes an account": {
			seed: func(doc map[string]any) {
				op(doc, info, "get")["x-silo-class"] = "watch_party_guest"
				op(doc, info, "get")["security"] = []any{map[string]any{"bearerAuth": []any{}}}
			},
			want: "class watch_party_guest must not accept the bearerAuth security scheme",
		},
		"account operation that takes a guest pass": {
			seed: func(doc map[string]any) {
				op(doc, info, "get")["x-silo-class"] = "authenticated"
				op(doc, info, "get")["security"] = []any{map[string]any{"watchPartyGuestPass": []any{}}}
			},
			want: "class authenticated must not accept the watchPartyGuestPass security scheme",
		},
		"free-form response object": {
			seed: func(doc map[string]any) { schemas(doc)["SystemInfo"].(map[string]any)["additionalProperties"] = true },
			want: "components.schemas.SystemInfo: additionalProperties:true without x-silo-extension-bag",
		},
		"nullable enum without null": {
			seed: func(doc map[string]any) {
				props := schemas(doc)["SystemInfo"].(map[string]any)["properties"].(map[string]any)
				props["mode"] = map[string]any{"type": []any{"string", "null"}, "enum": []any{"a", "b"}}
			},
			want: "components.schemas.SystemInfo.mode: nullable enum does not list null",
		},
		"oneOf variants that share a tag value": {
			seed: func(doc map[string]any) {
				// state is disjoint but optional, so it can't tell the variants apart.
				variant := func(state string, kinds ...any) map[string]any {
					return map[string]any{"type": "object", "required": []any{"kind"}, "properties": map[string]any{
						"kind":  map[string]any{"type": "string", "enum": kinds},
						"state": map[string]any{"type": "string", "enum": []any{state}},
					}}
				}
				schemas(doc)["PathDefault"] = variant("idle", "default", "provider")
				schemas(doc)["PathProvider"] = variant("connected", "provider")
				props := schemas(doc)["SystemInfo"].(map[string]any)["properties"].(map[string]any)
				props["path"] = map[string]any{"oneOf": []any{
					map[string]any{"$ref": "#/components/schemas/PathDefault"},
					map[string]any{"$ref": "#/components/schemas/PathProvider"},
				}}
			},
			want: "components.schemas.SystemInfo.path: oneOf variants share values of every tag (kind), so a response can match more than one",
		},
		"missing security scheme": {
			seed: func(doc map[string]any) { delete(doc["components"].(map[string]any), "securitySchemes") },
			want: "components.securitySchemes.bearerAuth is missing",
		},
	}
	for name, tc := range cases {
		t.Run(name, func(t *testing.T) {
			findings := Lint(mutate(t, tc.seed))
			for _, f := range findings {
				if strings.Contains(f, tc.want) {
					return
				}
			}
			t.Fatalf("lint did not report %q; findings:\n  %s", tc.want, strings.Join(findings, "\n  "))
		})
	}
}
