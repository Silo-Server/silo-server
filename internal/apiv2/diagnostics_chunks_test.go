package apiv2

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/diagnostics"
)

func diagnosticsChunksFixture(t *testing.T) (http.Handler, *handlers.DiagnosticsHandler, *ingressFixture) {
	t.Helper()
	f := availableIngress()
	service := handlers.NewDiagnosticsHandler(f)
	deps := parityDeps(false)
	deps.DiagnosticsIngress = service
	deps.DiagnosticsChunks = service
	return NewHandler(deps), service, f
}
func createDiagnosticUpload(t *testing.T, h http.Handler, size int) DiagnosticsChunkInitBody {
	t.Helper()
	r := do(t, h, http.MethodPost, Prefix+"/diagnostics/reports/uploads", fmt.Sprintf(`{"manifest":{"schema_version":1},"bundle_bytes":%d}`, size), bearer(memberToken))
	if r.Code != 201 {
		t.Fatalf("init %d %s", r.Code, r.Body.String())
	}
	var result DiagnosticsChunkInitBody
	if err := json.Unmarshal(r.Body.Bytes(), &result); err != nil {
		t.Fatal(err)
	}
	if result.UploadID == "" || !strings.HasSuffix(result.ExpiresAt, ".000Z") {
		t.Fatal(result)
	}
	return result
}
func diagnosticChunkRequest(h http.Handler, id string, body io.Reader, token, media string) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPut, Prefix+"/diagnostics/reports/uploads/"+id+"/chunks/0", body)
	r.Header.Set("Authorization", "Bearer "+token)
	r.Header.Set("Content-Type", media)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, r)
	return rec
}
func TestDiagnosticsChunksOwnershipMediaAndAbort(t *testing.T) {
	h, service, _ := diagnosticsChunksFixture(t)
	init := createDiagnosticUpload(t, h, 3)
	t.Cleanup(func() { service.AbortDiagnosticChunks(1, init.UploadID) })
	for _, tc := range []struct {
		id, token, media string
		want             ProblemType
	}{
		{init.UploadID, apiKeyToken, mediaTypeBinary, TypePermissionDenied},
		{"absent", memberToken, mediaTypeBinary, TypeNotFound},
		{init.UploadID, adminToken, mediaTypeBinary, TypeNotFound},
		{init.UploadID, memberToken, "application/json", TypeUnsupportedMediaType},
	} {
		unread := &ingressUnreadBody{}
		requireProblem(t, diagnosticChunkRequest(h, tc.id, unread, tc.token, tc.media), tc.want)
		if unread.read {
			t.Fatal("rejected chunk body read")
		}
	}
	// An unknown/foreign abort must neither disclose nor affect another account.
	service.AbortDiagnosticChunks(2, init.UploadID)
	ok := diagnosticChunkRequest(h, init.UploadID, strings.NewReader("abc"), memberToken, mediaTypeBinary)
	if ok.Code != 200 {
		t.Fatal(ok.Code, ok.Body.String())
	}
	path := Prefix + "/diagnostics/reports/uploads/" + init.UploadID
	for range 2 {
		if r := do(t, h, "DELETE", path, "", bearer(memberToken)); r.Code != 204 {
			t.Fatal(r.Code, r.Body.String())
		}
	}
	requireProblem(t, diagnosticChunkRequest(h, init.UploadID, &ingressUnreadBody{}, memberToken, mediaTypeBinary), TypeNotFound)
	requireProblem(t, diagnosticChunkRequest(h, "absent", bytes.NewReader(make([]byte, diagnostics.UploadChunkBytes+1)), memberToken, mediaTypeBinary), TypePayloadTooLarge)
}
