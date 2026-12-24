package apiv2

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-chi/chi/v5"

	contracts "github.com/Silo-Server/silo-server/contracts/api/v2"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/policy"
	"github.com/Silo-Server/silo-server/internal/routeinventory"
)

// newTestHandler builds the real listener with the probe operations.
func newTestHandler(t *testing.T, deps Dependencies) http.Handler {
	t.Helper()
	deps.testRegister = registerProbes
	deps.probeSchemas = true
	return NewHandler(deps)
}

// sharedTransportHandler serves only stateless transport probes and discovery reads.
// Tests that mutate guarded probes or change dependencies build a fresh handler.
var sharedTransportHandler = sync.OnceValue(func() http.Handler {
	return NewHandler(Dependencies{testRegister: registerProbes, probeSchemas: true})
})

type problemDoc struct {
	Type     string         `json:"type"`
	Title    string         `json:"title"`
	Status   int            `json:"status"`
	Detail   string         `json:"detail"`
	Instance string         `json:"instance"`
	Errors   []ProblemError `json:"errors"`
}

// requestIDHeader reads the X-Request-ID header in the contract's exact
// spelling; Header.Get would canonicalize the name to X-Request-Id.
func requestIDHeader(rec *httptest.ResponseRecorder) string {
	vs := rec.Header()[RequestIDHeader] //nolint:staticcheck // contract spelling, set through the map
	if len(vs) == 0 {
		return ""
	}
	return vs[0]
}

func do(t *testing.T, h http.Handler, method, path string, body string, headers map[string]string) *httptest.ResponseRecorder {
	t.Helper()
	var rdr io.Reader
	if body != "" {
		rdr = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rdr)
	if body != "" && headers["Content-Type"] == "" {
		r.Header.Set("Content-Type", "application/json")
	}
	for k, v := range headers {
		r.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}

// requireProblem decodes a problem response and checks the envelope rules
// every problem must satisfy.
func requireProblem(t *testing.T, rec *httptest.ResponseRecorder, want ProblemType) problemDoc {
	t.Helper()
	if rec.Code != want.Status {
		t.Fatalf("status = %d, want %d; body %s", rec.Code, want.Status, rec.Body.String())
	}
	if ct := rec.Header().Get("Content-Type"); ct != "application/problem+json" {
		t.Fatalf("content-type = %q", ct)
	}
	if cc := rec.Header().Get("Cache-Control"); cc != "no-store" {
		t.Fatalf("cache-control = %q, want no-store", cc)
	}
	var raw map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &raw); err != nil {
		t.Fatalf("body is not JSON: %v: %s", err, rec.Body.String())
	}
	if _, has := raw["$schema"]; has {
		t.Fatalf("problem carries $schema: %s", rec.Body.String())
	}
	var p problemDoc
	_ = json.Unmarshal(rec.Body.Bytes(), &p)
	if p.Type != want.URI() || p.Title != want.Title || p.Status != want.Status || p.Detail == "" {
		t.Fatalf("envelope = %+v, want type %s", p, want.URI())
	}
	id := requestIDHeader(rec)
	if id == "" || p.Instance != "urn:silo:request:"+id {
		t.Fatalf("instance %q does not match X-Request-ID %q", p.Instance, id)
	}
	for _, e := range p.Errors {
		if e.Location == "" || e.Code == "" || e.Detail == "" {
			t.Fatalf("incomplete error entry: %+v", e)
		}
		if !strings.HasPrefix(e.Location, "body") && !strings.HasPrefix(e.Location, "query.") &&
			!strings.HasPrefix(e.Location, "path.") && !strings.HasPrefix(e.Location, "header.") {
			t.Fatalf("location grammar: %q", e.Location)
		}
	}
	if strings.Contains(rec.Body.String(), `"value"`) {
		t.Fatalf("problem echoes a rejected value: %s", rec.Body.String())
	}
	return p
}

// --- Mount and registration -------------------------------------------------

// TestCommittedArtifactMatchesRouter is the route/spec reconciliation over
// the production wiring: every route the real assembled router serves is an
// operation in the COMMITTED contracts/api/v2/openapi.json or the closed
// plugin-content extension, and vice versa. A stale artifact fails here as well as in
// make verify-apiv2-openapi.
func TestCommittedArtifactMatchesRouter(t *testing.T) {
	observed, err := routeinventory.Observed(newChiRouter(Dependencies{}))
	if err != nil {
		t.Fatal(err)
	}

	unaccounted, unserved, err := reconcileSpec(observed, contracts.OpenAPI)
	if err != nil {
		t.Fatal(err)
	}
	for _, r := range unaccounted {
		t.Errorf("served but in neither openapi.json nor the plugin-content extension: %s", r)
	}
	for _, r := range unserved {
		t.Errorf("documented but not served: %s", r)
	}
	generated, err := generatedOpenAPIBytes()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(generated, contracts.OpenAPI) {
		t.Fatal("contracts/api/v2/openapi.json is stale; run make apiv2-openapi")
	}
	// Keep generated contract hygiene in the same artifact comparison.
	var doc map[string]json.RawMessage
	if err := json.Unmarshal(generated, &doc); err != nil {
		t.Fatal(err)
	}
	for _, forbidden := range []string{"servers", "webhooks", "externalDocs"} {
		if _, ok := doc[forbidden]; ok {
			t.Errorf("document carries %q", forbidden)
		}
	}
	// The home routes (/api/v2/home/... and a profile's
	// .../{profile_id}/home/...) are a real path segment, not a Unix home
	// directory; strip them before the leak check.
	scrubbed := bytes.ReplaceAll(generated, []byte(Prefix+"/home/"), nil)
	scrubbed = bytes.ReplaceAll(scrubbed, []byte("{profile_id}/home/"), nil)
	for _, needle := range []string{"/Users/", "/home/", "localhost"} {
		if bytes.Contains(scrubbed, []byte(needle)) {
			t.Errorf("document contains %s", needle)
		}
	}
}

func TestRegisterRefusesBadDeclarations(t *testing.T) {
	cases := map[string]Operation{
		"no class": {Operation: humaOp(http.MethodGet, Prefix+"/x", "getX", "x", "")},
		// A declaration that would be inert or fail per request is refused at
		// registration, where a panic is a build failure.
		"demo on public":      {Operation: humaOp(http.MethodGet, Prefix+"/x", "getX", "x", ""), Class: ClassPublic, DemoRestricted: true},
		"unknown permission":  {Operation: humaOp(http.MethodGet, Prefix+"/x", "getX", "x", ""), Class: ClassPermissionGated, Permission: "not_a_permission"},
		"curation without id": {Operation: humaOp(http.MethodGet, Prefix+"/x", "getX", "x", ""), Class: ClassPermissionGated, Permission: policy.PermissionMetadataCuration},
		"huma body limit": {Operation: func() huma_Operation {
			o := humaOp(http.MethodPost, Prefix+"/x", "postX", "x", "")
			o.MaxBodyBytes = 10
			return o
		}(), Class: ClassPublic, RetrySafety: RetrySafetyNaturalIdempotent},
		// Retry safety is a required declaration on every mutation and
		// meaningless on a read.
		"mutation without retry safety": {Operation: humaOp(http.MethodPost, Prefix+"/x", "postX", "x", ""), Class: ClassPublic},
		"perm class":                    {Operation: humaOp(http.MethodGet, Prefix+"/x", "getX", "x", ""), Class: ClassPermissionGated},
	}
	for name, op := range cases {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("expected a panic")
				}
			}()
			registerTestOperations(func(reg *Registry) {
				Register(reg, op, func(context.Context, *struct{}) (*probeOutput, error) { return nil, nil })
			})
		})
	}
	t.Run("item-scoped permission with an id parameter", func(t *testing.T) {
		registerTestOperations(func(reg *Registry) {
			Register(reg, Operation{
				Operation:   humaOp(http.MethodPatch, Prefix+"/items/{id}", "patchItem", "x", ""),
				Class:       ClassPermissionGated,
				Permission:  policy.PermissionMetadataCuration,
				RetrySafety: RetrySafetyNaturalIdempotent,
			}, func(context.Context, *struct {
				ID string `path:"id"`
			}) (*probeOutput, error) {
				return nil, nil
			})
		})
	})
}

// --- Framework configuration -----------------------------------------------

func TestUnacceptableAcceptIs406(t *testing.T) {
	h := sharedTransportHandler()
	rec := do(t, h, http.MethodGet, "/api/v2/system/info", "", map[string]string{"Accept": "text/xml"})
	requireProblem(t, rec, TypeNotAcceptable)
	for _, accept := range []string{"", "*/*", "application/*", "application/json", "text/html;q=0.9, */*;q=0.1", "application/json; charset=utf-8"} {
		rec := do(t, h, http.MethodGet, "/api/v2/system/info", "", map[string]string{"Accept": accept})
		if rec.Code != 200 || rec.Header().Get("Content-Type") != "application/json" {
			t.Errorf("Accept %q: %d %s", accept, rec.Code, rec.Header().Get("Content-Type"))
		}
	}
	// A bare "json" is not a media type and must not select the alias.
	rec = do(t, h, http.MethodGet, "/api/v2/system/info", "", map[string]string{"Accept": "json"})
	requireProblem(t, rec, TypeNotAcceptable)
	// The most specific matching range decides: an explicit q=0 on JSON is
	// not overridden by a later wildcard, and a q=0 wildcard does not veto an
	// explicit JSON range.
	for _, accept := range []string{"application/json;q=0, */*;q=1", "application/*;q=0, */*", "application/json;q=0"} {
		rec := do(t, h, http.MethodGet, "/api/v2/system/info", "", map[string]string{"Accept": accept})
		if rec.Code != http.StatusNotAcceptable {
			t.Errorf("Accept %q: %d, want 406", accept, rec.Code)
		}
	}
	for _, accept := range []string{"*/*;q=0, application/json", "*/*;q=0, application/*;q=0.5", "text/html, application/json;q=0.1"} {
		rec := do(t, h, http.MethodGet, "/api/v2/system/info", "", map[string]string{"Accept": accept})
		if rec.Code != http.StatusOK {
			t.Errorf("Accept %q: %d, want 200", accept, rec.Code)
		}
	}
}

func TestMediaTypeGuard(t *testing.T) {
	h := sharedTransportHandler()
	body := `{"name":"x","cleared":null}`
	rejected := []string{"", "application/vnd.silo+json", "application/json; charset=iso-8859-1", "application/json; boundary=x", "text/plain", "application/json; charset=utf-8; foo=bar"}
	for _, ct := range rejected {
		r := httptest.NewRequest(http.MethodPost, "/api/v2/probe/public", strings.NewReader(body))
		if ct != "" {
			r.Header.Set("Content-Type", ct)
		}
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, r)
		if rec.Code != http.StatusUnsupportedMediaType {
			t.Errorf("Content-Type %q: status %d, want 415: %s", ct, rec.Code, rec.Body.String())
			continue
		}
		requireProblem(t, rec, TypeUnsupportedMediaType)
	}
	for _, ct := range []string{"application/json", "application/json; charset=utf-8", "application/json;charset=UTF-8"} {
		rec := do(t, h, http.MethodPost, "/api/v2/probe/public", body, map[string]string{"Content-Type": ct})
		if rec.Code != 200 {
			t.Errorf("Content-Type %q: status %d: %s", ct, rec.Code, rec.Body.String())
		}
	}
}

func TestInstantWire(t *testing.T) {
	h := sharedTransportHandler()
	// UTC conversion and exactly three fractional digits.
	rec := do(t, h, http.MethodPost, "/api/v2/probe/public", `{"name":"x","when":"2024-03-01T12:34:56.7+02:00","cleared":null}`, nil)
	if rec.Code != 200 || !strings.Contains(rec.Body.String(), `"when":"2024-03-01T10:34:56.700Z"`) {
		t.Fatalf("when: %d %s", rec.Code, rec.Body.String())
	}
	// Omission when unset; explicit null where the schema allows it.
	if !strings.Contains(rec.Body.String(), `"cleared":null`) {
		t.Fatalf("explicit null lost: %s", rec.Body.String())
	}
	rec = do(t, h, http.MethodPost, "/api/v2/probe/public", `{"name":"x","cleared":null}`, nil)
	if strings.Contains(rec.Body.String(), `"when"`) {
		t.Fatalf("unset instant not omitted: %s", rec.Body.String())
	}
	// Zero-value rejection on input.
	rec = do(t, h, http.MethodPost, "/api/v2/probe/public", `{"name":"x","when":"0001-01-01T00:00:00Z","cleared":null}`, nil)
	p := requireProblem(t, rec, TypeValidationFailed)
	if len(p.Errors) == 0 || p.Errors[0].Location != "body.when" {
		t.Fatalf("zero instant: %+v", p.Errors)
	}
	rec = do(t, h, http.MethodPost, "/api/v2/probe/public", `{"name":"x","when":"yesterday","cleared":null}`, nil)
	requireProblem(t, rec, TypeValidationFailed)
	// Zero-value refusal on output is an internal error, never a bogus wire value.
	rec = do(t, h, http.MethodGet, "/api/v2/probe/zero", "", nil)
	if rec.Code != 500 || strings.Contains(rec.Body.String(), "0001-01-01") {
		t.Fatalf("zero output: %d %s", rec.Code, rec.Body.String())
	}
	if got := NewInstant(time.Date(2024, 1, 2, 3, 4, 5, 123456789, time.FixedZone("x", 3600))).String(); got != "2024-01-02T02:04:05.123Z" {
		t.Fatalf("String = %s", got)
	}
}

// TestBodyReadTimeout exercises the 408 boundary over a real connection with
// an injected deadline, so the test does not wait for BodyReadTimeout.
func TestBodyReadTimeout(t *testing.T) {
	t.Parallel()
	h := newTestHandler(t, Dependencies{bodyReadTimeout: 150 * time.Millisecond})
	srv := httptest.NewServer(h)
	defer srv.Close()
	conn, err := net.Dial("tcp", strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	_, _ = io.WriteString(conn, "POST /api/v2/probe/public HTTP/1.1\r\nHost: x\r\nContent-Type: application/json\r\nContent-Length: 100\r\n\r\n{\"name\":")
	_ = conn.SetReadDeadline(time.Now().Add(5 * time.Second))
	resp, err := http.ReadResponse(bufioReader(conn), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusRequestTimeout {
		t.Fatalf("status = %d body %s", resp.StatusCode, body)
	}
	var p problemDoc
	_ = json.Unmarshal(body, &p)
	if p.Type != TypeRequestTimeout.URI() || resp.Header.Get("Content-Type") != "application/problem+json" {
		t.Fatalf("408 envelope: %s", body)
	}
}

// --- Problem details --------------------------------------------------------

func TestFrameworkFailuresMapToCatalog(t *testing.T) {
	h := sharedTransportHandler()
	cases := []struct {
		name         string
		method, path string
		body         string
		headers      map[string]string
		want         ProblemType
		location     string
		code         string
	}{
		{"malformed json", http.MethodPost, "/api/v2/probe/public", `{"name":`, nil, TypeMalformedRequest, "body", "malformed_json"},
		{"unknown field", http.MethodPost, "/api/v2/probe/public", `{"name":"x","cleared":null,"zzz":1}`, nil, TypeValidationFailed, "body.zzz", "unknown_field"},
		{"missing required", http.MethodPost, "/api/v2/probe/public", `{"cleared":null}`, nil, TypeValidationFailed, "body.name", "required"},
		{"closed enum", http.MethodPost, "/api/v2/probe/public", `{"name":"x","cleared":null,"kind":"Movie"}`, nil, TypeValidationFailed, "body.kind", "invalid_enum"},
		{"range", http.MethodPost, "/api/v2/probe/public", `{"name":"x","cleared":null,"count":11}`, nil, TypeValidationFailed, "body.count", "out_of_range"},
		{"unknown query", http.MethodGet, "/api/v2/system/info?x=1", "", nil, TypeValidationFailed, "query.x", "unknown_parameter"},
		{"limit above max", http.MethodGet, "/api/v2/probe/list?limit=201", "", nil, TypeValidationFailed, "query.limit", "out_of_range"},
		{"bad sort", http.MethodGet, "/api/v2/probe/list?sort=name,-nope", "", nil, TypeValidationFailed, "query.sort", "invalid_sort_field"},
		{"bool literal", http.MethodPost, "/api/v2/probe/public?flag=TRUE", `{"name":"x","cleared":null}`, nil, TypeValidationFailed, "query.flag", "invalid_type"},
		{"406", http.MethodGet, "/api/v2/system/info", "", map[string]string{"Accept": "image/png"}, TypeNotAcceptable, "", ""},
		{"405", http.MethodDelete, "/api/v2/system/info", "", nil, TypeMethodNotAllowed, "", ""},
		{"404", http.MethodGet, "/api/v2/nothing", "", nil, TypeNotFound, "", ""},
		{"415", http.MethodPost, "/api/v2/probe/public", `{}`, map[string]string{"Content-Type": "text/json"}, TypeUnsupportedMediaType, "", ""},
		{"invalid path value", http.MethodGet, "/api/v2/probe/item/abc", "", nil, TypeValidationFailed, "path.id", "invalid_type"},
		{"invalid header value", http.MethodGet, "/api/v2/probe/item/7", "", map[string]string{"X-Probe-Count": "abc"}, TypeValidationFailed, "header.x-probe-count", "invalid_type"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := requireProblem(t, do(t, h, tc.method, tc.path, tc.body, tc.headers), tc.want)
			if tc.location == "" {
				if len(p.Errors) != 0 {
					t.Fatalf("unexpected errors: %+v", p.Errors)
				}
				return
			}
			found := false
			for _, e := range p.Errors {
				if e.Location == tc.location && e.Code == tc.code {
					found = true
				}
			}
			if !found {
				t.Fatalf("want %s/%s in %+v", tc.location, tc.code, p.Errors)
			}
			for _, rejected := range []string{"Movie", "11", "abc"} {
				if strings.Contains(p.Detail+p.Errors[0].Detail, rejected) {
					t.Fatalf("rejected value %q echoed: %+v", rejected, p)
				}
			}
		})
	}
}

func TestPanicIsInternalErrorWithoutLeak(t *testing.T) {
	h := sharedTransportHandler()
	rec := do(t, h, http.MethodGet, "/api/v2/probe/panic", "", nil)
	p := requireProblem(t, rec, TypeInternalError)
	if strings.Contains(rec.Body.String(), "secret") || strings.Contains(rec.Body.String(), "boom") || len(p.Errors) != 0 {
		t.Fatalf("panic detail leaked: %s", rec.Body.String())
	}
}

// --- Discovery --------------------------------------------------------------

// --- Cursor and helpers -----------------------------------------------------

func TestCursors(t *testing.T) {
	c := NewCursors([]byte("k"))
	scope := CursorScope{OperationID: "listX", Security: "u1", Filter: "a=1", Sort: "name", Tiebreaker: "id"}
	type pos struct{ Name, ID string }
	at := pos{"a title the viewer may not see", "7"}
	cur, err := c.Encode(scope, at)
	if err != nil || strings.ContainsAny(cur, "+/=") {
		t.Fatalf("encode: %v %q", err, cur)
	}
	for part := range strings.SplitSeq(cur, ".") {
		if raw, _ := base64.RawURLEncoding.DecodeString(part); strings.Contains(string(raw), at.Name) {
			t.Errorf("the cursor tells its position: %s", raw)
		}
	}
	if again, _ := c.Encode(scope, at); again != cur {
		t.Errorf("the same position gave %q, then %q", cur, again)
	}
	var got pos
	if p := c.Decode(scope, cur, &got); p != nil || got != at {
		t.Fatalf("decode: %v %+v", p, got)
	}
	other := scope
	other.Security = "u2"
	for name, bad := range map[string]struct {
		s CursorScope
		c string
	}{
		"other scope": {other, cur},
		"tampered":    {scope, "x" + cur[1:]},
		"garbage":     {scope, "not-a-cursor"},
		"empty":       {scope, ""},
		// As servers made them that signed a cursor and did not encrypt it.
		"older form": {scope, "eyJ2IjoxLCJwIjp7Ik5hbWUiOiJuIiwiSUQiOiI3In19.q1pHTWxWbXh3cWZ6d0ZyT0x5dGZ1dGFyVnJ0"},
		"other key":  {scope, func() string { k, _ := NewCursors([]byte("k2")).Encode(scope, pos{}); return k }()},
	} {
		if p := c.Decode(bad.s, bad.c, &got); p == nil || p.Type != TypeInvalidCursor.URI() || p.Status != 400 {
			t.Errorf("%s: %+v", name, p)
		}
	}
}

func TestRequestIDNeverAdoptsClientValue(t *testing.T) {
	h := sharedTransportHandler()
	check := func(t *testing.T, rec *httptest.ResponseRecorder) string {
		t.Helper()
		id := requestIDHeader(rec)
		if id == "" || strings.Contains(id, "evil") || strings.Contains(rec.Body.String(), "evil") {
			t.Fatalf("client value adopted: header %q body %s", id, rec.Body.String())
		}
		var p problemDoc
		_ = json.Unmarshal(rec.Body.Bytes(), &p)
		if p.Instance != "urn:silo:request:"+id {
			t.Fatalf("instance %q vs header %q", p.Instance, id)
		}
		return id
	}
	// Standalone: both header spellings a client might try.
	for _, name := range []string{"X-Request-ID", "X-Request-Id"} {
		rec := do(t, h, http.MethodGet, "/api/v2/nothing", "", map[string]string{name: "evil"})
		check(t, rec)
	}
	// Under the API listener's base chain, the server-generated ID from the
	// context is reused verbatim and the client value is still ignored.
	outer := chi.NewRouter()
	outer.Use(apimw.RequestID)
	var ctxID string
	outer.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			ctxID = chiRequestIDFrom(r)
			next.ServeHTTP(w, r)
		})
	})
	outer.Handle(DelegationPattern, h)
	r := httptest.NewRequest(http.MethodGet, "/api/v2/nothing", nil)
	r.Header.Set("X-Request-Id", "evil")
	rec := httptest.NewRecorder()
	outer.ServeHTTP(rec, r)
	if id := check(t, rec); id != ctxID {
		t.Fatalf("v2 header %q differs from the context id %q the v1 logs use", id, ctxID)
	}
}

// TestOperationBodyLimitOverride: an operation's own cap gets the same
// off-by-one translation as the default, and the 413 names that cap.
func TestOperationBodyLimitOverride(t *testing.T) {
	h := sharedTransportHandler()
	pad := func(n int64) string {
		prefix := `{"name":"x","cleared":null,"note":"`
		suffix := `"}`
		return prefix + strings.Repeat("a", int(n)-len(prefix)-len(suffix)) + suffix
	}
	if rec := do(t, h, http.MethodPost, "/api/v2/probe/smallbody", pad(ProbeSmallBodyLimit), nil); rec.Code != 200 {
		t.Fatalf("exactly at the override: %d %s", rec.Code, rec.Body.String())
	}
	rec := do(t, h, http.MethodPost, "/api/v2/probe/smallbody", pad(ProbeSmallBodyLimit+1), nil)
	p := requireProblem(t, rec, TypePayloadTooLarge)
	if !strings.Contains(p.Detail, strconv.FormatInt(ProbeSmallBodyLimit, 10)) {
		t.Fatalf("413 detail names the wrong limit: %q", p.Detail)
	}
	// The default limit still renders its own value.
	rec = do(t, h, http.MethodPost, "/api/v2/probe/public", pad(MaxJSONBodyBytes+1), nil)
	p = requireProblem(t, rec, TypePayloadTooLarge)
	if !strings.Contains(p.Detail, strconv.FormatInt(MaxJSONBodyBytes, 10)) {
		t.Fatalf("default 413 detail: %q", p.Detail)
	}
}
