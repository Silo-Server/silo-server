package apiv2

import (
	"io"
	"net/http"
	"testing"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/danielgtaylor/huma/v2"
)

func rawFixture(method string, class Class) RawOperation {
	id := "getRawFixture"
	if method == http.MethodHead {
		id = "headRawFixture"
	}
	return RawOperation{Operation: Operation{Operation: huma.Operation{
		Method: method, Path: Prefix + "/raw-fixture/{id}", OperationID: id, Tags: []string{"test"},
		Parameters: []*huma.Param{{Name: "id", In: "path", Required: true, Schema: &huma.Schema{Type: "string"}}},
		Responses: map[string]*huma.Response{
			"200": {Description: "File bytes", Content: map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}},
			"206": {Description: "Requested byte range", Content: map[string]*huma.MediaType{"application/octet-stream": {Schema: &huma.Schema{Type: "string", Format: "binary"}}}},
			"416": {Description: "Range not satisfiable"},
		},
	}, Class: class}, Protocol: "byte-range", Reason: "File bytes retain HTTP range and HEAD semantics."}
}

func TestRawAuthorizationFailsClosed(t *testing.T) {
	for _, class := range []Class{ClassAuthenticated, ClassProfileScoped, ClassActingAdmin, ClassPermissionGated} {
		t.Run(string(class), func(t *testing.T) {
			raw := rawFixture(http.MethodGet, class)
			if class == ClassPermissionGated {
				raw.Permission = "acting_admin"
			}
			handler := NewHandler(Dependencies{testRegister: func(reg *Registry) {
				RegisterRaw(reg, raw, http.HandlerFunc(func(http.ResponseWriter, *http.Request) { t.Error("unauthorized raw handler ran") }))
			}})
			response := do(t, handler, http.MethodGet, Prefix+"/raw-fixture/asset", "", nil)
			requireProblem(t, response, TypeDependencyUnavailable)
		})
	}
}

func TestRawProfileAuthorizationPrecedesBytes(t *testing.T) {
	deps := parityDeps(false)
	calls := 0
	deps.testRegister = func(reg *Registry) {
		RegisterRaw(reg, rawFixture(http.MethodGet, ClassProfileScoped), http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			calls++
			if apimw.GetUserID(r.Context()) != 1 || apimw.GetProfileID(r.Context()) != "p-owner" {
				t.Error("authorized profile lost")
			}
			_, _ = io.WriteString(w, "authorized")
		}))
	}
	handler := NewHandler(deps)
	for _, test := range []struct {
		profile string
		want    ProblemType
	}{
		{"", TypeValidationFailed}, {"p-other", TypeNotFound}, {"p-locked", TypeProfileVerificationRequired},
	} {
		response := do(t, handler, http.MethodGet, Prefix+"/raw-fixture/asset", "", with(bearer(memberToken), "X-Profile-Id", test.profile))
		requireProblem(t, response, test.want)
	}
	if calls != 0 {
		t.Fatal("unauthorized profile reached bytes")
	}
	admitted := do(t, handler, http.MethodGet, Prefix+"/raw-fixture/asset", "", with(bearer(memberToken), "X-Profile-Id", "p-owner"))
	if admitted.Code != http.StatusOK || calls != 1 {
		t.Fatalf("admitted %d calls=%d", admitted.Code, calls)
	}
}
