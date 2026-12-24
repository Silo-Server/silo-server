package apiv2

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/policy"
)

// documentedDecision reads an operation's published decision for a session
// another app's key opened, or nil.
func documentedDecision(t *testing.T, op documentOperation) *SessionDecision {
	t.Helper()
	raw, ok := op.Raw[extOriginDecisions]
	if !ok {
		return nil
	}
	b, err := json.Marshal(raw)
	if err != nil {
		t.Fatal(err)
	}
	var d OriginDecisions
	if err := json.Unmarshal(b, &d); err != nil {
		t.Fatalf("%s: %s: %v", op.ID, extOriginDecisions, err)
	}
	return d.GrantedApp
}

// judgedClass reports whether a session another app's key opened reaches
// an operation of the class through a gate that reads its decision.
func judgedClass(c Class) bool {
	return c == ClassAuthenticated || c == ClassProfileScoped || c == ClassPermissionGated
}

// TestEveryOperationDecidesForGrantedApps fails by name on an operation a
// session another app's key opened can reach, read or write, that states no
// decision for it, on a decision without its reason, and on an own-only
// decision that does not name the handler check enforcing it. Catches a new
// operation that ships without anyone deciding what such a session may do
// with it.
func TestEveryOperationDecidesForGrantedApps(t *testing.T) {
	for _, op := range documentOperations(t) {
		d := documentedDecision(t, op)
		if !judgedClass(op.Class) {
			if d != nil {
				t.Errorf("%s (%s) states a decision no gate reads", op.ID, op.Class)
			}
			continue
		}
		switch {
		case d == nil:
			t.Errorf("%s %s (%s) states no decision for a session another app's key opened: set Operation.Origins", op.Method, op.Path, op.ID)
		case strings.TrimSpace(d.Reason) == "":
			t.Errorf("%s: %s decision without a reason", op.ID, d.Verdict)
		case d.Verdict == VerdictOwnOnly && strings.TrimSpace(d.Check) == "":
			t.Errorf("%s: own-only decision names no handler check", op.ID)
		}
	}
}

// pathParam matches a path template parameter.
var pathParam = regexp.MustCompile(`\{[^}]+\}`)

// TestRefusedOperationsAnswerGrantedAppsFirst: for every operation the
// document says a session another app's key opened is refused, a request
// from such a session answers 403 permission_denied with the refusal's
// detail, and the same request from the account's password session does not
// (it may answer anything else: 400, 404, 503). The requests are built from
// the document alone, so a refusal that is declared but not enforced, or one
// that leaks onto the person's own sessions, fails here by name.
func TestRefusedOperationsAnswerGrantedAppsFirst(t *testing.T) {
	deps := parityDeps(false)
	pass := func(next http.Handler) http.Handler { return next }
	deps.PermissionGates[policy.PermissionMetadataCuration] = pass
	deps.PermissionLibraryGates = map[string]func(http.Handler) http.Handler{policy.PermissionMetadataCuration: pass}
	h := newTestHandler(t, deps)
	refused := 0
	for _, op := range documentOperations(t) {
		d := documentedDecision(t, op)
		if !judgedClass(op.Class) || d == nil || d.Verdict != VerdictRefused {
			continue
		}
		refused++
		t.Run(op.ID, func(t *testing.T) {
			path := pathParam.ReplaceAllString(op.Path, "1")
			body := ""
			if _, ok := op.Raw["requestBody"]; ok {
				body = "{}"
			}
			headers := func(token string) map[string]string {
				return with(bearer(token), "X-Profile-Id", "p-owner")
			}
			p := requireProblem(t, do(t, h, op.Method, path, body, headers(grantedAppToken)), TypePermissionDenied)
			if p.Detail != handlers.SessionNotAllowedDetail {
				t.Fatalf("another app's session: detail %q", p.Detail)
			}
			rec := do(t, h, op.Method, path, body, headers(memberToken))
			var own problemDoc
			if rec.Code == http.StatusForbidden && json.Unmarshal(rec.Body.Bytes(), &own) == nil && own.Detail == handlers.SessionNotAllowedDetail {
				t.Fatalf("password session refused as another app: %s", rec.Body.String())
			}
		})
	}
	if refused == 0 {
		t.Fatal("no refused operation in the document")
	}
}

// TestCurrentUserLeavesTheEmailOutForAnotherApp: who the account is stays an
// app's to read, its email does not, so a session another app's key opened
// gets the email member as the shape's "none" (the empty string), and the
// person's own session gets it as before. Catches the email reaching such a
// session again, or leaving the person's own answer.
func TestCurrentUserLeavesTheEmailOutForAnotherApp(t *testing.T) {
	h := newTestHandler(t, pilotDeps(nil, nil))
	for token, want := range map[string]string{grantedAppToken: "", memberToken: "laura@example.test"} {
		rec := do(t, h, http.MethodGet, Prefix+"/account/me", "", bearer(token))
		var body Account
		if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil {
			t.Fatalf("%s: %d %s", token, rec.Code, rec.Body.String())
		}
		if body.Email != want || body.Username != "laura" {
			t.Fatalf("%s: email %q, username %q", token, body.Email, body.Username)
		}
	}
}

// TestDeviceLoginLookupRefusesAnotherApp: the lookup is public, so the origin
// gate does not run on it, and an attached session would let a session
// another app's key opened look up the account's Quick Connect codes and mark
// requests opened. The handler refuses such a session; a caller with no
// session and the person's own session get the lookup as before. Catches the
// handler refusal going missing on an operation no gate covers.
func TestDeviceLoginLookupRefusesAnotherApp(t *testing.T) {
	h := newTestHandler(t, pilotDeps(nil, nil))
	const path = Prefix + "/auth/device?code=4821-7730"
	p := requireProblem(t, do(t, h, http.MethodGet, path, "", bearer(grantedAppToken)), TypePermissionDenied)
	if p.Detail != handlers.SessionNotAllowedDetail {
		t.Fatalf("detail %q", p.Detail)
	}
	for name, headers := range map[string]map[string]string{"no session": nil, "password session": bearer(memberToken)} {
		if rec := do(t, h, http.MethodGet, path, "", headers); rec.Code != http.StatusOK {
			t.Fatalf("%s: %d %s", name, rec.Code, rec.Body.String())
		}
	}
}

// recordingPluginContent records the requests the plugin-content mounts hand
// to the content handler.
type recordingPluginContent struct{ served []string }

func (r *recordingPluginContent) ServeHTTP(w http.ResponseWriter, req *http.Request) {
	r.served = append(r.served, req.Method+" "+req.URL.Path)
	w.WriteHeader(http.StatusNoContent)
}
func (*recordingPluginContent) ContentAvailable() bool { return true }

// TestPluginContentMountsAllReachTheContentHandler: the plugin-content mounts
// sit outside the operation registry, so no origin gate runs on them; what
// holds a session another app's key opened there is the content handler's
// access resolver, which answers it as no session. Every mount pattern and
// method in the closed list reaches that one handler (which resolves access
// before the proxy for pages and assets, TestContentHandlerResolvesEveryRequest
// in internal/plugins). Catches a mount added that serves without it.
func TestPluginContentMountsAllReachTheContentHandler(t *testing.T) {
	content := &recordingPluginContent{}
	deps := parityDeps(false)
	deps.PluginContent = content
	h := newTestHandler(t, deps)
	for _, mount := range describePluginContent().Mounts {
		path := strings.ReplaceAll(strings.ReplaceAll(mount.Path, "{installation_id}", "1"), "*", "asset.txt")
		for _, method := range mount.Methods {
			before := len(content.served)
			req := httptest.NewRequest(method, path, nil)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)
			if len(content.served) != before+1 {
				t.Errorf("%s %s did not reach the content handler: %d", method, mount.Path, rec.Code)
			}
		}
	}
}
