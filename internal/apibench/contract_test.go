package apibench

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/santhosh-tekuri/jsonschema/v6"

	contracts "github.com/Silo-Server/silo-server/contracts/api/v2"
)

const openAPIID = "https://siloserver.org/contracts/api/v2/openapi.json"

// TestExamplePlanMatchesContract keeps testdata in step with the v2
// contract: every native request the example plan makes targets a documented
// operation, every body (with its variables filled in) satisfies that
// operation's request schema, and every body file in testdata is used.
func TestExamplePlanMatchesContract(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("testdata", "plan.example.json"))
	if err != nil {
		t.Fatal(err)
	}
	var plan Plan
	if err := json.Unmarshal(raw, &plan); err != nil {
		t.Fatal(err)
	}

	doc, compiler := loadContract(t)

	used := map[string]bool{}
	check := func(where, surface string, s Step) {
		if surface == SurfaceJellycompat {
			return
		}
		if strings.Contains(s.URL, "/api/v1") {
			t.Errorf("%s: %s targets the retired /api/v1", where, s.URL)
		}
		route, op, best := "", strings.ToLower(s.Method), -1
		reqPath, _, _ := strings.Cut(s.URL, "?")
		for tmpl, ops := range doc.Paths {
			if _, ok := ops[op]; !ok {
				continue
			}
			// The most literal template wins: /playback/start over /playback/{id}.
			if score := routeMatches(tmpl, reqPath); score > best {
				route, best = tmpl, score
			}
		}
		if route == "" {
			t.Errorf("%s: %s %s matches no operation in the contract", where, s.Method, s.URL)
			return
		}
		var body []byte
		switch {
		case s.BodyFile != "":
			used[s.BodyFile] = true
			if body, err = os.ReadFile(filepath.Join("testdata", s.BodyFile)); err != nil {
				t.Fatal(err)
			}
		case len(s.Body) > 0:
			body = s.Body
		default:
			return
		}
		rb := doc.Paths[route][op].RequestBody
		if rb == nil || rb.Content["application/json"].Schema.Ref == "" {
			t.Errorf("%s: %s %s takes no JSON body in the contract", where, s.Method, route)
			return
		}
		ref := rb.Content["application/json"].Schema.Ref
		filled, err := expandVars(string(body), plausibleValue)
		if err != nil {
			t.Fatalf("%s: %v", where, err)
		}
		schema, err := compiler.Compile(openAPIID + ref)
		if err != nil {
			t.Fatal(err)
		}
		inst, err := jsonschema.UnmarshalJSON(strings.NewReader(filled))
		if err != nil {
			t.Errorf("%s: body is not JSON once filled in: %v\n%s", where, err, filled)
			return
		}
		if err := schema.Validate(inst); err != nil {
			t.Errorf("%s: body violates %s: %v", where, ref, err)
		}
	}
	for _, p := range plan.Paths {
		check(p.Name, p.Surface, Step{Method: p.Method, URL: p.URL, Body: p.Body, BodyFile: p.BodyFile})
		for _, s := range append(append([]Step(nil), p.Setup...), p.Teardown...) {
			check(p.Name+" setup/teardown", p.Surface, s)
		}
		if p.TeardownEach != nil {
			check(p.Name+" teardown_each", p.Surface, p.TeardownEach.Step)
		}
	}

	files, err := filepath.Glob(filepath.Join("testdata", "*.json"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range files {
		if name := filepath.Base(f); name != "plan.example.json" && !used[name] {
			t.Errorf("testdata/%s is not used by the example plan, so nothing validates it", name)
		}
	}
	if len(used) == 0 {
		t.Fatal("no bodies validated")
	}
}

// contractDoc is the part of the OpenAPI document the test reads: each
// operation's JSON request schema reference.
type contractDoc struct {
	Paths map[string]map[string]struct {
		RequestBody *struct {
			Content map[string]struct {
				Schema struct {
					Ref string `json:"$ref"`
				} `json:"schema"`
			} `json:"content"`
		} `json:"requestBody"`
	} `json:"paths"`
}

func loadContract(t *testing.T) (*contractDoc, *jsonschema.Compiler) {
	t.Helper()
	var doc contractDoc
	if err := json.Unmarshal(contracts.OpenAPI, &doc); err != nil {
		t.Fatal(err)
	}
	compiler := jsonschema.NewCompiler()
	compiler.DefaultDraft(jsonschema.Draft2020)
	compiler.AssertFormat()
	spec, err := jsonschema.UnmarshalJSON(bytes.NewReader(contracts.OpenAPI))
	if err != nil {
		t.Fatal(err)
	}
	if err := compiler.AddResource(openAPIID, spec); err != nil {
		t.Fatal(err)
	}
	return &doc, compiler
}

// routeMatches matches a request path against an OpenAPI path template and
// returns the number of literal segments that matched, or -1. A {param}
// segment matches anything, including a ${var} reference.
func routeMatches(tmpl, reqPath string) int {
	a, b := strings.Split(tmpl, "/"), strings.Split(reqPath, "/")
	if len(a) != len(b) {
		return -1
	}
	literal := 0
	for i := range a {
		switch {
		case strings.HasPrefix(a[i], "{"):
		case a[i] == b[i]:
			literal++
		default:
			return -1
		}
	}
	return literal
}

// plausibleValue fills a variable the way a run would: numbers for the
// numeric reserved names, an id-like string for everything else.
func plausibleValue(name string) (string, bool) {
	switch name {
	case varSeq:
		return "1", true
	case varWorker:
		return "0", true
	case varUUID:
		return "6f1c3c1e-0a8e-4c55-9d0e-3b2f6f0e9a41", true
	case "selected_tracks":
		return "{}", true // captured as the JSON object the plan selected
	}
	return "bench-value-" + name, true
}
