package apiv2

import (
	"net/http"
	"testing"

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
