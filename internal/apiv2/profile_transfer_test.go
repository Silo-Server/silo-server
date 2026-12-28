package apiv2

import (
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/backup"
)

type fakeProfileTransfer struct {
	exports []string
	imports []backup.ProfileImportScope
	// busy refuses every transfer slot.
	busy bool
}

func (f *fakeProfileTransfer) Admit(ctx context.Context, _ int) (context.Context, func(), error) {
	if f.busy {
		return ctx, nil, backup.ErrProfileTransferBusy
	}
	return ctx, func() {}, nil
}

func (f *fakeProfileTransfer) Capability() backup.ProfileExportCapability { panic("unused") }

func (f *fakeProfileTransfer) Export(_ context.Context, scope backup.ProfileImportScope) ([]byte, error) {
	f.exports = append(f.exports, scope.ProfileID)
	return []byte(`{"format":"silo-profile-export","version":1}`), nil
}

func (f *fakeProfileTransfer) Import(_ context.Context, scope backup.ProfileImportScope, _ []byte) (*backup.ProfileImportResult, error) {
	f.imports = append(f.imports, scope)
	return &backup.ProfileImportResult{}, nil
}

// TestProfileTransferActsOnTheVerifiedProfile: export and import read and
// write only the profile the session declared and verified, whatever the
// document names. A PIN-protected profile reached without its PIN (an API
// key is exempt from the gate's PIN check) cannot import.
func TestProfileTransferActsOnTheVerifiedProfile(t *testing.T) {
	f := &fakeProfileTransfer{}
	deps := requestDeps(fixtureRequests())
	deps.ProfileTransfer = f
	h := NewHandler(deps)
	doc := `{"format":"silo-profile-export","version":1,"profile_name":"p-kid","data":{},"items":[]}`

	if rec := do(t, h, http.MethodGet, Prefix+"/profile/export", "", with(bearer(memberToken), "X-Profile-Id", "p-owner")); rec.Code != http.StatusOK {
		t.Fatalf("export = %d %s", rec.Code, rec.Body.String())
	}
	if rec := do(t, h, http.MethodPost, Prefix+"/profile/import", doc, with(bearer(memberToken), "X-Profile-Id", "p-owner")); rec.Code != http.StatusOK {
		t.Fatalf("import = %d %s", rec.Code, rec.Body.String())
	}
	if len(f.exports) != 1 || f.exports[0] != "p-owner" || len(f.imports) != 1 || f.imports[0].ProfileID != "p-owner" || f.imports[0].UserID == 0 {
		t.Fatalf("exports %v imports %+v, want the session's p-owner", f.exports, f.imports)
	}

	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/profile/import", doc, with(bearer(apiKeyToken), "X-Profile-Id", "p-locked")), TypeProfileVerificationRequired)
	if len(f.imports) != 1 {
		t.Fatalf("a refused import reached the service: %+v", f.imports)
	}

	// A busy server refuses the import before reading it.
	f.busy = true
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/profile/import", doc, with(bearer(memberToken), "X-Profile-Id", "p-owner")), TypeConflict)
	if len(f.imports) != 1 {
		t.Fatalf("an import refused for a busy server reached the service: %+v", f.imports)
	}
}

// TestSlowProfileImportOutlastsTheDefaultDeadlines: a document that takes
// longer to arrive than the default body-read deadline, or than the
// listener's write timeout, is still imported and answered.
func TestSlowProfileImportOutlastsTheDefaultDeadlines(t *testing.T) {
	t.Parallel()
	const short, upload = 150 * time.Millisecond, 300 * time.Millisecond
	for _, tc := range []struct {
		name                      string
		bodyRead, listenerTimeout time.Duration
	}{
		{name: "body-read deadline", bodyRead: short},
		{name: "listener write timeout", listenerTimeout: short},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &fakeProfileTransfer{}
			deps := requestDeps(fixtureRequests())
			deps.ProfileTransfer = f
			deps.bodyReadTimeout = tc.bodyRead
			srv := httptest.NewUnstartedServer(NewHandler(deps))
			srv.Config.WriteTimeout = tc.listenerTimeout
			srv.Start()
			defer srv.Close()
			conn, err := net.Dial("tcp", srv.Listener.Addr().String())
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = conn.Close() }()
			_ = conn.SetDeadline(time.Now().Add(10 * time.Second))

			head, tail := `{"format":"silo-profile-export",`, `"version":1}`
			_, _ = io.WriteString(conn, "POST "+Prefix+"/profile/import HTTP/1.1\r\nHost: x\r\nAuthorization: Bearer "+memberToken+
				"\r\nX-Profile-Id: p-owner\r\nContent-Type: application/json\r\nContent-Length: "+strconv.Itoa(len(head)+len(tail))+"\r\n\r\n"+head)
			time.Sleep(upload) //nolint:forbidigo // the time an upload takes is what the deadlines cut off
			_, _ = io.WriteString(conn, tail)
			resp, err := http.ReadResponse(bufioReader(conn), nil)
			if err != nil {
				t.Fatalf("a slow import got no answer: %v", err)
			}
			defer func() { _ = resp.Body.Close() }()
			if body, _ := io.ReadAll(resp.Body); resp.StatusCode != http.StatusOK {
				t.Fatalf("a slow import = %d %s, want 200", resp.StatusCode, body)
			}
		})
	}
}

// A restricted profile can hide its last library. An empty allowlist must
// stay empty for exported catalog details, even when records can transfer.
func TestProfileTransferKeepsHiddenLibraryOutOfDetailAccess(t *testing.T) {
	scope := profileTransferScope(1, access.Scope{LibrariesRestricted: true, HiddenLibraryIDs: []int{7}})
	if scope.AllowedLibraryIDs == nil || len(scope.AllowedLibraryIDs) != 0 {
		t.Fatalf("detail libraries = %#v, want none", scope.AllowedLibraryIDs)
	}
}
