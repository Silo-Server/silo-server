package transcodenode

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/nodeauth/nodeauthtest"
)

func postReprobe(t *testing.T, server *Server) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(http.MethodPost, "/admin/reprobe-capabilities", nil)
	nodeauthtest.Sign(t, request, testNodeKey)
	recorder := httptest.NewRecorder()
	server.Handler().ServeHTTP(recorder, request)
	return recorder
}

// An incomplete probe is not evidence the hardware changed, so a degraded
// re-probe must answer 503 and leave the previously published hash alone —
// publishing a partial report would announce a hardware change that did not
// happen and make the API store it.
func TestReprobeCapabilitiesKeepsHashOnProbeFailure(t *testing.T) {
	server, _ := newCapabilityTestServer(t)
	server.storeCapabilityHash("sha256:previous")

	if got := postReprobe(t, server).Code; got != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503 for a probe that cannot complete", got)
	}
	if got := server.storedCapabilityHash(); got != "sha256:previous" {
		t.Fatalf("stored hash = %q, want the previous hash kept", got)
	}
}

// Every hardware probe ends in a real smoke encode that opens an encoder
// session. On a card at its concurrent session cap that encode fails with an
// error indistinguishable from a missing device, and the verdict would be
// published as verified:false — a hardware regression the server then persists
// and warns on, for a GPU that is fine and is at that moment encoding. So a busy
// node refuses, and keeps the report it has.
func TestReprobeCapabilitiesRefusesWhileTranscoding(t *testing.T) {
	server := newTestServer(t)
	server.storeCapabilityHash("sha256:previous")
	server.activeJobs.Store(2)
	t.Cleanup(func() { server.activeJobs.Store(0) })

	recorder := postReprobe(t, server)
	if recorder.Code != http.StatusConflict {
		t.Fatalf("status = %d, want 409 while the node is transcoding", recorder.Code)
	}
	if body := recorder.Body.String(); !strings.Contains(body, "idle") {
		t.Fatalf("body = %q, want it to tell the operator when to retry", body)
	}
	if got := server.storedCapabilityHash(); got != "sha256:previous" {
		t.Fatalf("stored hash = %q, want the previous report untouched", got)
	}
}
