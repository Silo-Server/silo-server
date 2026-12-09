package apiv2

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/danielgtaylor/huma/v2"
)

// TestProfileHeaderRequiredMatchesGateChain: the documented X-Profile-Id
// requirement is the one the gate chain enforces. Only profile_scoped runs
// RequireProfile; acting_admin and permission_gated accept an absent header,
// as v1's RequireActingAdmin does, so they document it as optional.
func TestProfileHeaderRequiredMatchesGateChain(t *testing.T) {
	cases := map[Class]*bool{
		ClassPublic:          nil,
		ClassAuthenticated:   nil,
		ClassProfileScoped:   ptr(true),
		ClassActingAdmin:     ptr(false),
		ClassPermissionGated: ptr(false),
	}
	for class, want := range cases {
		t.Run(string(class), func(t *testing.T) {
			op := &Operation{Operation: huma.Operation{Method: http.MethodGet, Path: Prefix + "/x", OperationID: "getX"}, Class: class}
			documentDeclaration(op, nil)
			var param, token *huma.Param
			for _, p := range op.Parameters {
				if p.In == "header" && p.Name == profileHeader {
					param = p
				}
				if p.In == "header" && p.Name == profileTokenHeader {
					token = p
				}
			}
			if want == nil {
				if param != nil || token != nil {
					t.Fatalf("%s documents profile headers", class)
				}
				return
			}
			if token == nil || token.Required || token.Description == "" {
				t.Fatalf("%s must document optional %s with a description", class, profileTokenHeader)
			}
			if param == nil {
				t.Fatalf("%s does not document %s", class, profileHeader)
			}
			if param.Required != *want {
				t.Fatalf("%s: Required = %v, want %v", class, param.Required, *want)
			}
			if param.Description == "" {
				t.Fatalf("%s: header has no description", class)
			}
		})
	}
}

// TestBucketLimitedPublicOperationsDocument429: a public operation whose gate
// chain runs the per-endpoint limiter documents the 429 it answers. Every
// gated class implies 429 already.
func TestBucketLimitedPublicOperationsDocument429(t *testing.T) {
	api := huma.NewAPI(humaConfig(), noopAdapter{})
	registerAll(&Registry{api: api})
	deps := Dependencies{BucketRateLimit: func(string) func(http.Handler) http.Handler {
		return func(next http.Handler) http.Handler { return next }
	}}
	limited := 0
	for path, item := range api.OpenAPI().Paths {
		for _, op := range []*huma.Operation{item.Get, item.Head, item.Post, item.Put, item.Patch, item.Delete} {
			if op == nil || op.Metadata[metaClass] != ClassPublic {
				continue
			}
			bucket, _ := op.Metadata[metaRateLimitBucket].(string)
			if chain, _ := gateChain(deps, ClassPublic, "", false, false, false, false, bucket); len(chain) == 0 {
				continue
			}
			limited++
			if _, ok := op.Responses[strconv.Itoa(http.StatusTooManyRequests)]; !ok {
				t.Errorf("%s %s runs the %q limiter but does not document 429", op.Method, path, bucket)
			}
		}
	}
	if limited == 0 {
		t.Fatal("no public operation runs a bucket limiter")
	}
}

// The generator has no runtime dependencies. Cache immutable JSON while each
// consumer receives its own bytes and decoded schema objects.
var generatedOpenAPI = sync.OnceValues(func() (string, error) {
	raw, err := GenerateOpenAPI()
	return string(raw), err
})

func generatedOpenAPIBytes() ([]byte, error) {
	raw, err := generatedOpenAPI()
	return []byte(raw), err
}

// generatedDocument decodes the generator's output for the tests that walk it.
func generatedDocument(t *testing.T) map[string]any {
	t.Helper()
	raw, err := generatedOpenAPIBytes()
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	return doc
}

// TestGeneratedDocumentRequestMediaTypes: no operation documents a request
// media type mediaTypeGuard would answer with 415. Huma documents a RawBody
// as application/octet-stream; updateProfile carries one only for its
// omitted-versus-null rule and accepts application/json alone.
func TestGeneratedDocumentRequestMediaTypes(t *testing.T) {
	doc := generatedDocument(t)
	bodies := 0
	for path, item := range doc["paths"].(map[string]any) {
		for method, raw := range item.(map[string]any) {
			op := raw.(map[string]any)
			body, ok := op["requestBody"].(map[string]any)
			if !ok {
				continue
			}
			bodies++
			content := body["content"].(map[string]any)
			if len(content) == 0 {
				t.Errorf("%s %s documents a body with no media type", method, path)
			}
			for mediaType := range content {
				if structuredMediaTypeOK(mediaType) {
					continue
				}
				// Explicit multipart and streaming binary operations each take one media type.
				if (mediaType == mediaTypeMultipart || mediaType == mediaTypeBinary) && len(content) == 1 {
					continue
				}
				t.Errorf("%s %s documents request media type %q that the listener rejects with 415", method, path, mediaType)
			}
		}
	}
	if bodies == 0 {
		t.Fatal("no operation with a request body; the media-type rule is untested")
	}
}

// conditionalDocOutput is the minimal output shape a Conditional read needs.
type conditionalDocOutput struct {
	Status int
	ETag   string `header:"ETag"`
	Body   probeEcho
}

type guardedDocOutput struct {
	ETag string `header:"ETag"`
	Body probeEcho
}

// validatorHeaders is an embedded shape a domain package might be tempted to
// share between outputs. Huma writes no header from an embedded struct, so
// Register refuses it: the ETag must be a direct field.
type validatorHeaders struct {
	ETag string `header:"ETag"`
}

type embeddedConditionalDocOutput struct {
	Status int
	validatorHeaders
	Body probeEcho
}

func registerConcurrencyDocProbes(reg *Registry) {
	current := RenderETag("doc", "a", 1)
	Register(reg, Operation{
		Operation: func() huma.Operation {
			o := humaOp(http.MethodGet, Prefix+"/docprobe/{id}", "getDocProbe", "probe", "conditional")
			// A registration may declare its own 304 (a polled job adds
			// Retry-After); documentConcurrencyResponses merges ETag into
			// it rather than replacing it.
			o.Responses = map[string]*huma.Response{"304": {
				Description: "Still current; poll again after Retry-After.",
				// Content on a 304 can never be sent; the merge must clear it.
				Content: map[string]*huma.MediaType{"application/json": {}},
				// A lower-case etag key: the merge must fold it into the
				// canonical entry rather than add a second one.
				// Two case-equivalent keys, one with the wrong schema: both
				// must collapse into one canonical string-schema entry that
				// keeps the declared description.
				Headers: map[string]*huma.Header{"Retry-After": {Schema: &huma.Schema{Type: "integer"}}, "etag": {Description: "declared by the registration", Schema: &huma.Schema{Type: "integer"}}, "ETAG": {Schema: &huma.Schema{Type: "integer"}}},
			}}
			return o
		}(),
		Class:       ClassPublic,
		Conditional: true,
	}, func(_ context.Context, in *struct {
		ID          string `path:"id"`
		IfMatch     string `header:"If-Match"`
		IfNoneMatch string `header:"If-None-Match"`
	}) (*conditionalDocOutput, error) {
		out := &conditionalDocOutput{ETag: current.String(), Body: probeEcho{Name: in.ID, Tags: []string{}, Labels: map[string]int{}}}
		if matched, p := EvaluateReadPreconditions(in.IfMatch, in.IfNoneMatch, current); p != nil {
			return nil, p
		} else if matched {
			return NotModified(out, current), nil
		}
		return out, nil
	})
	Register(reg, Operation{
		Operation: func() huma.Operation {
			o := humaOp(http.MethodPut, Prefix+"/docprobe/{id}", "putDocProbe", "probe", "guarded")
			// A hand-declared 2XX range is a success too and must document
			// the ETag the runtime sends.
			o.Responses = map[string]*huma.Response{"2XX": {Description: "any success"}}
			return o
		}(),
		Class:       ClassPublic,
		Guarded:     true,
		RetrySafety: RetrySafetyNaturalIdempotent,
	}, func(_ context.Context, in *struct {
		ID          string `path:"id"`
		IfMatch     string `header:"If-Match"`
		IfNoneMatch string `header:"If-None-Match"`
		Body        probeBody
	}) (*guardedDocOutput, error) {
		if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, current); p != nil {
			return nil, p
		}
		return &guardedDocOutput{ETag: current.String(), Body: probeEcho{Name: in.Body.Name, Tags: []string{}, Labels: map[string]int{}}}, nil
	})
	Register(reg, Operation{
		Operation: func() huma.Operation {
			o := humaOp(http.MethodPatch, Prefix+"/docprobe/{id}", "patchDocProbe", "probe", "guarded bodyless")
			// A hand-declared 204 that names a representation: the runtime
			// never sends a 204 body, so the document must not promise one.
			o.Responses = map[string]*huma.Response{"204": {
				Description: "updated",
				Content:     map[string]*huma.MediaType{"application/json": {Schema: &huma.Schema{Type: huma.TypeObject}}},
			}}
			return o
		}(),
		Class:       ClassPublic,
		Guarded:     true,
		RetrySafety: RetrySafetyNaturalIdempotent,
	}, func(_ context.Context, in *struct {
		ID          string `path:"id"`
		IfMatch     string `header:"If-Match"`
		IfNoneMatch string `header:"If-None-Match"`
		Body        probeBody
	}) (*struct {
		ETag string `header:"ETag"`
	}, error) {
		if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, current); p != nil {
			return nil, p
		}
		return &struct {
			ETag string `header:"ETag"`
		}{ETag: current.String()}, nil
	})
	Register(reg, Operation{
		Operation:   humaOp(http.MethodDelete, Prefix+"/docprobe/{id}", "deleteDocProbe", "probe", "guarded delete"),
		Class:       ClassPublic,
		Guarded:     true,
		RetrySafety: RetrySafetyNaturalIdempotent,
	}, func(_ context.Context, in *struct {
		ID          string `path:"id"`
		IfMatch     string `header:"If-Match"`
		IfNoneMatch string `header:"If-None-Match"`
	}) (*struct{}, error) {
		if p := EvaluateGuardedPreconditions(in.IfMatch, in.IfNoneMatch, current); p != nil {
			return nil, p
		}
		return &struct{}{}, nil
	})
	Register(reg, Operation{
		Operation:   humaOp(http.MethodPut, Prefix+"/docprobe/created/{id}", "putCreatedDocProbe", "probe", "create-only"),
		Class:       ClassPublic,
		CreateOnly:  true,
		RetrySafety: RetrySafetyUniqueConstraint,
	}, func(_ context.Context, in *struct {
		ID          string `path:"id"`
		IfMatch     string `header:"If-Match"`
		IfNoneMatch string `header:"If-None-Match"`
		Body        probeBody
	}) (*guardedDocOutput, error) {
		if p := EvaluateCreateOnlyPreconditions(in.IfMatch, in.IfNoneMatch, &current); p != nil {
			return nil, p
		}
		return &guardedDocOutput{ETag: current.String(), Body: probeEcho{Name: in.Body.Name, Tags: []string{}, Labels: map[string]int{}}}, nil
	})
}

// TestConcurrencyDeclarationsAreDocumented checks the document a guarded and a
// conditional registration produce: the extension, the required If-Match
// parameter, the ETag header on every 2xx, the 304 response, and the
// implied problem statuses.
func TestConcurrencyDeclarationsAreDocumented(t *testing.T) {
	api := huma.NewAPI(humaConfig(), noopAdapter{})
	reg := &Registry{api: api}
	registerConcurrencyDocProbes(reg)
	raw, err := api.OpenAPI().MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		Paths map[string]map[string]struct {
			Extensions map[string]any
			Parameters []struct {
				Name     string `json:"name"`
				In       string `json:"in"`
				Required bool   `json:"required"`
			} `json:"parameters"`
			Responses map[string]struct {
				Headers map[string]any `json:"headers"`
				Content map[string]any `json:"content"`
			} `json:"responses"`
		} `json:"paths"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var generic map[string]any
	_ = json.Unmarshal(raw, &generic)
	ext := func(method, name string) any {
		return generic["paths"].(map[string]any)[Prefix+"/docprobe/{id}"].(map[string]any)[method].(map[string]any)[name]
	}
	put := doc.Paths[Prefix+"/docprobe/{id}"]["put"]
	if ext("put", extGuarded) != true || ext("put", extConditional) != nil {
		t.Fatalf("put extensions: guarded=%v conditional=%v", ext("put", extGuarded), ext("put", extConditional))
	}
	if ext("put", extRetrySafety) != string(RetrySafetyNaturalIdempotent) || ext("get", extRetrySafety) != nil {
		t.Fatalf("retry safety extensions: put=%v get=%v", ext("put", extRetrySafety), ext("get", extRetrySafety))
	}
	ifMatch := false
	for _, p := range put.Parameters {
		if p.Name == "If-Match" && p.In == "header" {
			ifMatch = p.Required
		}
	}
	if !ifMatch {
		t.Fatalf("If-Match is not a required header parameter: %+v", put.Parameters)
	}
	for _, status := range []string{"412", "428"} {
		if _, ok := put.Responses[status]; !ok {
			t.Fatalf("put lacks %s: %v", status, put.Responses)
		}
	}
	if put.Responses["200"].Headers["ETag"] == nil {
		t.Fatalf("put 200 lacks the ETag header: %+v", put.Responses["200"])
	}
	patch := doc.Paths[Prefix+"/docprobe/{id}"]["patch"]
	if r, ok := patch.Responses["204"]; !ok {
		t.Fatalf("patch lacks its declared 204: %v", patch.Responses)
	} else if len(r.Content) != 0 {
		t.Fatalf("patch 204 documents content the runtime never sends: %v", r.Content)
	} else if r.Headers["ETag"] == nil {
		t.Fatalf("patch 204 lacks the ETag header: %+v", r)
	}
	ifNoneMatchOnPut := false
	for _, p := range put.Parameters {
		if p.Name == "If-None-Match" && p.In == "header" {
			ifNoneMatchOnPut = true
			if p.Required {
				t.Fatal("If-None-Match on a guarded put must be optional")
			}
		}
	}
	if !ifNoneMatchOnPut {
		t.Fatalf("a guarded put that binds If-None-Match must document it: %+v", put.Parameters)
	}
	if put.Responses["2XX"].Headers["ETag"] == nil {
		t.Fatalf("a hand-declared 2XX range on a guarded put must document ETag: %+v", put.Responses["2XX"])
	}
	if put.Responses["412"].Headers["ETag"] == nil {
		t.Fatalf("put 412 lacks the ETag header a stale tag is answered with: %+v", put.Responses["412"])
	}
	if put.Responses["428"].Headers["ETag"] != nil {
		t.Fatalf("put 428 documents an ETag it never sends: %+v", put.Responses["428"])
	}
	get := doc.Paths[Prefix+"/docprobe/{id}"]["get"]
	if ext("get", extConditional) != true || ext("get", extGuarded) != nil {
		t.Fatalf("get extensions: guarded=%v conditional=%v", ext("get", extGuarded), ext("get", extConditional))
	}
	if get.Responses["200"].Headers["ETag"] == nil || get.Responses["304"].Headers["ETag"] == nil || len(get.Responses["304"].Content) != 0 {
		t.Fatalf("get responses (a predeclared 304 must lose its content): %+v", get.Responses)
	}
	if get.Responses["304"].Headers["Retry-After"] == nil {
		t.Fatalf("a pre-declared 304 lost its own header: %+v", get.Responses["304"])
	}
	etagKeys := 0
	for name := range get.Responses["304"].Headers {
		if strings.EqualFold(name, "ETag") {
			etagKeys++
		}
	}
	if etagKeys != 1 || get.Responses["304"].Headers["ETag"] == nil {
		t.Fatalf("declared case-variant etag headers must merge into one canonical ETag entry: %+v", get.Responses["304"].Headers)
	}
	if h := get.Responses["304"].Headers["ETag"].(map[string]any); h["schema"].(map[string]any)["type"] != "string" || h["description"] != "declared by the registration" {
		t.Fatalf("merged ETag must carry the contract's string schema and the declared description: %+v", h)
	}
	if r, ok := get.Responses["412"]; !ok || r.Headers["ETag"] == nil {
		t.Fatalf("a conditional read documents 412 with ETag for a stale If-Match: %+v", get.Responses["412"])
	}
	ifMatchOnGet := false
	for _, p := range get.Parameters {
		if p.Name == "If-Match" && p.In == "header" {
			ifMatchOnGet = true
			if p.Required {
				t.Fatal("If-Match on a conditional read must be optional")
			}
		}
	}
	if !ifMatchOnGet {
		t.Fatalf("a conditional read must document the optional If-Match: %+v", get.Parameters)
	}
	del := doc.Paths[Prefix+"/docprobe/{id}"]["delete"]
	if del.Responses["204"].Headers["ETag"] != nil {
		t.Fatalf("a 204 has no representation to validate, yet documents ETag: %+v", del.Responses["204"])
	}
	if _, ok := del.Responses["428"]; !ok {
		t.Fatalf("guarded delete lacks 428: %v", del.Responses)
	}
	created := doc.Paths[Prefix+"/docprobe/created/{id}"]["put"]
	if generic["paths"].(map[string]any)[Prefix+"/docprobe/created/{id}"].(map[string]any)["put"].(map[string]any)[extCreateOnly] != true {
		t.Fatal("create-only put lacks x-silo-create-only")
	}
	ifNoneMatch := false
	for _, p := range created.Parameters {
		if p.Name == "If-None-Match" && p.In == "header" {
			ifNoneMatch = true
			if p.Required {
				t.Fatal("If-None-Match on a create-only put must be optional")
			}
		}
	}
	if !ifNoneMatch {
		t.Fatalf("If-None-Match is not documented on the create-only put: %+v", created.Parameters)
	}
	if r, ok := created.Responses["412"]; !ok || r.Headers["ETag"] == nil {
		t.Fatalf("create-only 412 must be documented with the existing ETag: %+v", created.Responses["412"])
	}
	if _, ok := created.Responses["412"]; !ok {
		t.Fatalf("create-only put lacks 412: %v", created.Responses)
	}
	if _, ok := created.Responses["428"]; ok {
		t.Fatal("a create-only put must not document 428; If-None-Match is optional")
	}
	if created.Responses["200"].Headers["ETag"] == nil {
		t.Fatalf("create-only put 200 lacks the ETag header: %+v", created.Responses["200"])
	}
	if findings := lintExtensions(raw); len(findings) != 0 {
		t.Fatal(findings)
	}
}

// lintExtensions is a stand-in for internal/contractspec, which cannot be
// imported here: it checks the concurrency extensions round-trip as booleans.
func lintExtensions(raw []byte) []string {
	var d struct {
		Paths map[string]map[string]map[string]any `json:"paths"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		return []string{err.Error()}
	}
	var out []string
	for path, methods := range d.Paths {
		for method, op := range methods {
			for _, name := range []string{extGuarded, extConditional, extCreateOnly} {
				if v, ok := op[name]; ok && v != true {
					out = append(out, path+" "+method+" "+name+" is not true")
				}
			}
		}
	}
	return out
}

// TestRegisterRefusesBadConcurrencyDeclarations: the shape rules are build
// failures, not request failures.
func TestRegisterRefusesBadConcurrencyDeclarations(t *testing.T) {
	type okIn struct {
		IfMatch     string `header:"If-Match"`
		IfNoneMatch string `header:"If-None-Match"`
	}
	type noHeaders struct{}
	type okOut struct {
		Status int
		ETag   string `header:"ETag"`
	}
	type noETag struct{ Status int }
	type noStatus struct {
		ETag string `header:"ETag"`
	}
	type intETag struct {
		Status int
		ETag   int `header:"ETag"`
	}
	type unexportedIn struct {
		ifMatch string `header:"If-Match"` //nolint:unused // the refusal is the point
	}
	type unexportedOut struct {
		Status int
		etag   string `header:"ETag"` //nolint:unused // the refusal is the point
	}
	type unexportedStatus struct {
		status int    //nolint:unused // the refusal is the point
		ETag   string `header:"ETag"`
	}
	guarded := func(method string) Operation {
		return Operation{Operation: humaOp(method, Prefix+"/x/{id}", "opX", "x", ""), Class: ClassPublic, Guarded: true, RetrySafety: RetrySafetyNaturalIdempotent}
	}
	conditional := func(method string) Operation {
		return Operation{Operation: humaOp(method, Prefix+"/x/{id}", "opX", "x", ""), Class: ClassPublic, Conditional: true}
	}
	createOnly := func(method string) Operation {
		return Operation{Operation: humaOp(method, Prefix+"/x/{id}", "opX", "x", ""), Class: ClassPublic, CreateOnly: true, RetrySafety: RetrySafetyUniqueConstraint}
	}
	cases := map[string]struct {
		op   Operation
		reg  func(*Registry, Operation)
		want string
	}{
		"guarded GET": {guarded(http.MethodGet), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*okOut, error) { return nil, nil })
		}, "guarded is for PUT"},
		"guarded POST": {guarded(http.MethodPost), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*okOut, error) { return nil, nil })
		}, "guarded is for PUT"},
		"conditional PUT": {conditional(http.MethodPut), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*okOut, error) { return nil, nil })
		}, "conditional is for GET"},
		"create-only POST": {createOnly(http.MethodPost), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*okOut, error) { return nil, nil })
		}, "create-only is for PUT"},
		"create-only and guarded": {func() Operation { op := createOnly(http.MethodPut); op.Guarded = true; return op }(), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*okOut, error) { return nil, nil })
		}, "exclusive"},
		"guarded with non-string If-None-Match": {guarded(http.MethodPut), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *struct {
				IfMatch     string `header:"If-Match"`
				IfNoneMatch int    `header:"If-None-Match"`
			}) (*okOut, error) {
				return nil, nil
			})
		}, "If-None-Match"},
		"guarded without If-None-Match": {guarded(http.MethodPatch), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *struct {
				IfMatch string `header:"If-Match"`
			}) (*okOut, error) {
				return nil, nil
			})
		}, "If-None-Match"},
		"conditional with a second typed ETag": {conditional(http.MethodGet), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*struct {
				Status int
				ETag   string `header:"ETag"`
				Other  int    `header:"ETag"`
			}, error) {
				return nil, nil
			})
		}, "ETag"},
		"guarded DELETE with DefaultStatus 200": {func() Operation { op := guarded(http.MethodDelete); op.DefaultStatus = http.StatusOK; return op }(), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*noHeaders, error) { return nil, nil })
		}, "DefaultStatus"},
		"guarded DELETE with a declared 202": {func() Operation {
			op := guarded(http.MethodDelete)
			op.Responses = map[string]*huma.Response{"202": {Description: "accepted"}}
			return op
		}(), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*noHeaders, error) { return nil, nil })
		}, "Responses declares 202"},
		"guarded DELETE with a declared 2XX range": {func() Operation {
			op := guarded(http.MethodDelete)
			op.Responses = map[string]*huma.Response{"2XX": {Description: "any success"}}
			return op
		}(), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*noHeaders, error) { return nil, nil })
		}, "2XX range"},
		"guarded DELETE with 204 content": {func() Operation {
			op := guarded(http.MethodDelete)
			op.Responses = map[string]*huma.Response{"204": {Description: "gone", Content: map[string]*huma.MediaType{"application/json": {}}}}
			return op
		}(), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*noHeaders, error) { return nil, nil })
		}, "declares content"},
		"guarded DELETE with 204 etag header": {func() Operation {
			op := guarded(http.MethodDelete)
			op.Responses = map[string]*huma.Response{"204": {Description: "gone", Headers: map[string]*huma.Header{"etag": {Schema: &huma.Schema{Type: "string"}}}}}
			return op
		}(), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*noHeaders, error) { return nil, nil })
		}, "declares an ETag header"},
		"conditional with lower-case etag tag": {conditional(http.MethodGet), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*struct {
				Status int
				ETag   string `header:"etag"`
			}, error) {
				return nil, nil
			})
		}, "ETag"},
		"guarded with lower-case if-match tag": {guarded(http.MethodPut), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *struct {
				IfMatch     string `header:"if-match"`
				IfNoneMatch string `header:"If-None-Match"`
			}) (*okOut, error) {
				return nil, nil
			})
		}, "If-Match"},
		"guarded DELETE with typed ETag": {guarded(http.MethodDelete), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*struct {
				ETag int `header:"ETag"`
			}, error) {
				return nil, nil
			})
		}, "must not declare"},
		"guarded with a default on If-Match": {guarded(http.MethodPut), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *struct {
				IfMatch     string `header:"If-Match" default:"*"`
				IfNoneMatch string `header:"If-None-Match"`
			}) (*okOut, error) {
				return nil, nil
			})
		}, "If-Match"},
		"guarded with framework-required If-Match": {guarded(http.MethodPut), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *struct {
				IfMatch     string `header:"If-Match" required:"true"`
				IfNoneMatch string `header:"If-None-Match"`
			}) (*okOut, error) {
				return nil, nil
			})
		}, "If-Match"},
		"conditional with a pattern on If-None-Match": {conditional(http.MethodGet), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *struct {
				IfMatch     string `header:"If-Match"`
				IfNoneMatch string `header:"If-None-Match" pattern:"^\"[^\"]*\"$"`
			}) (*okOut, error) {
				return nil, nil
			})
		}, "If-None-Match"},
		"guarded with unexported If-Match": {guarded(http.MethodPut), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *unexportedIn) (*okOut, error) { return nil, nil })
		}, "If-Match"},
		"conditional with unexported Status": {conditional(http.MethodGet), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*unexportedStatus, error) { return nil, nil })
		}, "Status"},
		"conditional with unexported ETag": {conditional(http.MethodGet), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*unexportedOut, error) { return nil, nil })
		}, "ETag"},
		"guarded DELETE with ETag": {guarded(http.MethodDelete), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*okOut, error) { return nil, nil })
		}, "must not declare"},
		"guarded DELETE with Body": {guarded(http.MethodDelete), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*struct{ Body probeEcho }, error) { return nil, nil })
		}, "bodyless"},
		"guarded DELETE with Status": {guarded(http.MethodDelete), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*struct{ Status int }, error) { return nil, nil })
		}, "must not declare Status"},
		"conditional with embedded ETag": {conditional(http.MethodGet), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*embeddedConditionalDocOutput, error) { return nil, nil })
		}, "ETag"},
		"create-only without If-Match": {createOnly(http.MethodPut), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *struct {
				IfNoneMatch string `header:"If-None-Match"`
			}) (*okOut, error) {
				return nil, nil
			})
		}, "If-Match"},
		"conditional without If-Match": {conditional(http.MethodGet), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *struct {
				IfNoneMatch string `header:"If-None-Match"`
			}) (*okOut, error) {
				return nil, nil
			})
		}, "If-Match"},
		"create-only without If-None-Match": {createOnly(http.MethodPut), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *noHeaders) (*okOut, error) { return nil, nil })
		}, "If-None-Match"},
		"create-only without ETag": {createOnly(http.MethodPut), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*noETag, error) { return nil, nil })
		}, "ETag"},
		"guarded without If-Match": {guarded(http.MethodPut), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *noHeaders) (*okOut, error) { return nil, nil })
		}, "If-Match"},
		"guarded without ETag": {guarded(http.MethodPatch), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*noETag, error) { return nil, nil })
		}, "ETag"},
		"guarded with a non-string ETag": {guarded(http.MethodPatch), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*intETag, error) { return nil, nil })
		}, "ETag"},
		"conditional without If-None-Match": {conditional(http.MethodGet), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *noHeaders) (*okOut, error) { return nil, nil })
		}, "If-None-Match"},
		"conditional without ETag": {conditional(http.MethodGet), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*noETag, error) { return nil, nil })
		}, "ETag"},
		"conditional without Status": {conditional(http.MethodHead), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*noStatus, error) { return nil, nil })
		}, "Status"},
		"weak validator on guarded PUT": {func() Operation { op := guarded(http.MethodPut); op.WeakValidator = true; return op }(), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*okOut, error) { return nil, nil })
		}, "weak validator"},
		"weak validator on create-only PUT": {func() Operation { op := createOnly(http.MethodPut); op.WeakValidator = true; return op }(), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*okOut, error) { return nil, nil })
		}, "weak validator"},
		"weak validator on POST": {func() Operation {
			return Operation{Operation: humaOp(http.MethodPost, Prefix+"/x/{id}", "opX", "x", ""), Class: ClassPublic, RetrySafety: RetrySafetyNaturalIdempotent, WeakValidator: true}
		}(), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *okIn) (*okOut, error) { return nil, nil })
		}, "weak validator"},
		"weak validator without ETag": {func() Operation {
			return Operation{Operation: humaOp(http.MethodGet, Prefix+"/x/{id}", "opX", "x", ""), Class: ClassPublic, WeakValidator: true}
		}(), func(r *Registry, op Operation) {
			Register(r, op, func(context.Context, *noHeaders) (*noETag, error) { return nil, nil })
		}, "weak validator"},
	}
	for name, c := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				r := recover()
				if r == nil {
					t.Fatal("expected a panic")
				}
				if !strings.Contains(fmt.Sprint(r), c.want) {
					t.Fatalf("panic %v does not mention %q", r, c.want)
				}
			}()
			registerTestOperations(func(reg *Registry) { c.reg(reg, c.op) })
		})
	}
	for _, method := range []string{http.MethodPut, http.MethodPatch} {
		registerTestOperations(func(reg *Registry) {
			Register(reg, guarded(method), func(context.Context, *okIn) (*okOut, error) { return nil, nil })
		})
	}
	// A guarded DELETE answers 204 with no validator, so its output declares
	// none.
	registerTestOperations(func(reg *Registry) {
		Register(reg, guarded(http.MethodDelete), func(context.Context, *okIn) (*noHeaders, error) { return nil, nil })
	})
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		registerTestOperations(func(reg *Registry) {
			Register(reg, conditional(method), func(context.Context, *okIn) (*okOut, error) { return nil, nil })
		})
	}
}

// TestIdempotencyKeyHeaderNeedsTheDeclaration pins the forward guard: an
// input may bind Idempotency-Key only on an operation whose retry safety is
// idempotency_key, so the document never advertises a field the server
// ignores; and that declaration is itself refused until a durable replay
// store exists, so no operation can claim the strategy without the
// mechanism.
func TestIdempotencyKeyHeaderNeedsTheDeclaration(t *testing.T) {
	type keyed struct {
		IdempotencyKey string `header:"Idempotency-Key"`
		Body           probeBody
	}
	register := func(safety RetrySafety) {
		registerTestOperations(func(reg *Registry) {
			Register(reg, Operation{
				Operation:   humaOp(http.MethodPost, Prefix+"/x", "postX", "x", ""),
				Class:       ClassPublic,
				RetrySafety: safety,
			}, func(context.Context, *keyed) (*probeOutput, error) { return nil, nil })
		})
	}
	t.Run("refused without idempotency_key", func(t *testing.T) {
		defer func() {
			r := recover()
			if r == nil || !strings.Contains(r.(string), idempotencyKeyField) {
				t.Fatalf("recover = %v", r)
			}
		}()
		register(RetrySafetyUniqueConstraint)
	})
	t.Run("idempotency_key refused until a replay store exists", func(t *testing.T) {
		defer func() {
			r := recover()
			if r == nil || !strings.Contains(r.(string), "replay store") {
				t.Fatalf("recover = %v", r)
			}
		}()
		register(RetrySafetyIdempotencyKey)
	})
}
