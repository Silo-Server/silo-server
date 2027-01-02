package apiv2

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/policy"
)

type fakeAdminPolicy struct {
	nextCursor                  string
	listOptions                 policy.ListOptions
	document                    policy.Document
	version                     policy.Version
	writes, reads               int
	expected                    int64
	editorDisabled, applyFailed bool
}

// fakeLockoutVersionID is a version whose activation the service refuses.
const fakeLockoutVersionID = 9

func newFakeAdminPolicy() *fakeAdminPolicy {
	return &fakeAdminPolicy{document: policy.Document{ID: 1, Revision: 1, Domain: "scope", Enabled: true, Name: "Fixture policy", CreatedAt: fixedTime(), UpdatedAt: fixedTime()}, version: policy.Version{ID: 2, DocumentID: 1, VersionNumber: 1, RegoSource: "package silo_custom.scope\nimport rego.v1\noverride(base, _) := base", SourceSHA256: strings.Repeat("a", 64), CompiledOK: true, CreatedAt: fixedTime()}}
}
func (f *fakeAdminPolicy) AdminPolicyReady(editor, _, _ bool) error {
	if editor && f.editorDisabled {
		return &handlers.APIError{Status: 403, Message: "Policy editor is disabled"}
	}
	return nil
}
func (f *fakeAdminPolicy) ListAdminPolicyDocuments(_ context.Context, after int64, _ int) ([]policy.Document, error) {
	if after >= f.document.ID {
		return nil, nil
	}
	return []policy.Document{f.document}, nil
}
func (f *fakeAdminPolicy) GetAdminPolicyDocument(_ context.Context, id int64) (policy.DocumentSnapshot, error) {
	f.reads++
	out := policy.DocumentSnapshot{Document: f.document}
	if f.document.ActiveVersionID != nil {
		out.ActiveVersion = new(f.version)
	}
	return out, nil
}
func (f *fakeAdminPolicy) CreateAdminPolicyDocument(_ context.Context, domain, name string) (policy.Document, error) {
	f.writes++
	f.document.Domain = domain
	f.document.Name = name
	return f.document, nil
}
func (f *fakeAdminPolicy) ListAdminPolicyVersions(_ context.Context, _ int64, before int, _ int) ([]policy.Version, error) {
	if before > 0 && before <= f.version.VersionNumber {
		return nil, nil
	}
	return []policy.Version{f.version}, nil
}
func (f *fakeAdminPolicy) GetAdminPolicyVersion(_ context.Context, id, version int64) (policy.Version, error) {
	return f.version, nil
}
func (f *fakeAdminPolicy) CreateAdminPolicyVersion(_ context.Context, _ int64, source, comment string) (policy.Version, error) {
	f.writes++
	f.document.Revision++
	v := f.version
	v.ID = 3
	v.VersionNumber = 2
	v.RegoSource = source
	v.Comment = new(comment)
	if source == "invalid" {
		v.CompiledOK = false
		v.CompileError = new("Invalid policy source")
	}
	return v, nil
}
func (f *fakeAdminPolicy) mutate(expected int64) error {
	f.writes++
	f.expected = expected
	f.document.Revision++
	return nil
}
func (f *fakeAdminPolicy) apply() policy.DocumentApplyResult {
	out := policy.DocumentApplyResult{Persisted: true, DocumentMutation: policy.DocumentMutation{Document: f.document, Generation: 7}, Application: policy.ApplyStatus{Generation: 7}}
	if f.applyFailed {
		out.Application.LocalReloadErr = errors.New("private database address")
		out.Application.PublishErr = errors.New("private event address")
		out.Application.Generation = 6
	}
	return out
}
func (f *fakeAdminPolicy) ActivateAdminPolicyVersion(_ context.Context, _, version, expected int64) (policy.DocumentApplyResult, error) {
	if version == fakeLockoutVersionID {
		return policy.DocumentApplyResult{}, policy.ErrPolicyLocksOutAdmin
	}
	if err := f.mutate(expected); err != nil {
		return policy.DocumentApplyResult{}, err
	}
	f.document.ActiveVersionID = new(version)
	return f.apply(), nil
}
func (f *fakeAdminPolicy) SetAdminPolicyEnabled(_ context.Context, _ int64, enabled bool, expected int64) (policy.DocumentApplyResult, error) {
	if err := f.mutate(expected); err != nil {
		return policy.DocumentApplyResult{}, err
	}
	f.document.Enabled = enabled
	return f.apply(), nil
}
func (f *fakeAdminPolicy) DeleteAdminPolicyDocument(_ context.Context, _, expected int64) error {
	panic("unused")
}
func (f *fakeAdminPolicy) SimulateAdminPolicy(context.Context, policy.SimulateRequest) (policy.SimulateResult, error) {
	return policy.SimulateResult{Decision: []byte(`{"allow":true}`), EvalTimeNS: 100, Generation: 7}, nil
}
func (f *fakeAdminPolicy) ListAdminPolicyDecisions(_ context.Context, in policy.ListOptions) (policy.ListResult, error) {
	f.listOptions = in
	return policy.ListResult{Entries: []policy.Entry{}, NextCursor: f.nextCursor}, nil
}
func (f *fakeAdminPolicy) GetAdminPolicyDecision(context.Context, int64) (policy.Entry, error) {
	return policy.Entry{ID: 3, Timestamp: fixedTime(), DecisionName: policy.DecisionPermission, PolicyGeneration: 7, Allowed: new(true), InputSample: []byte(`{"resource":"fixture"}`), ResultSample: []byte(`{"allow":true}`)}, nil
}
func adminPolicyTestHandler(t *testing.T, f *fakeAdminPolicy) http.Handler {
	t.Helper()
	deps, _ := libraryDeps(t)
	deps.AdminPolicy = f
	return newTestHandler(t, deps)
}

func TestAdminPolicyAuthorizationAndEditorGate(t *testing.T) {
	f := newFakeAdminPolicy()
	h := adminPolicyTestHandler(t, f)
	for _, path := range []string{"/vendor", "/documents", "/documents/1", "/documents/1/versions", "/documents/1/versions/2", "/decisions", "/decisions/3"} {
		requireProblem(t, do(t, h, "GET", Prefix+"/admin/policy"+path, "", nil), TypeAuthenticationRequired)
		requireProblem(t, do(t, h, "GET", Prefix+"/admin/policy"+path, "", bearer(memberToken)), TypePermissionDenied)
	}
	f.editorDisabled = true
	requireProblem(t, do(t, h, "GET", Prefix+"/admin/policy/documents", "", bearer(adminToken)), TypePermissionDenied)
	out := do(t, h, "GET", Prefix+"/admin/policy/decisions", "", bearer(adminToken))
	if out.Code != 200 {
		t.Fatalf("decision viewer incorrectly editor-gated: %d %s", out.Code, out.Body)
	}
}

func TestAdminPolicyActivationRefusesALockout(t *testing.T) {
	h := adminPolicyTestHandler(t, newFakeAdminPolicy())
	out := do(t, h, "PUT", Prefix+"/admin/policy/documents/1/active-version", `{"version_id":"9"}`, with(bearer(adminToken), "If-Match", "*"))
	requireProblem(t, out, TypePolicyLockout)
}
