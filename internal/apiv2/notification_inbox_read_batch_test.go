package apiv2

import (
	"encoding/json"
	"net/http"
	"testing"
)

func TestMarkSelectedNotificationsReadEndpoint(t *testing.T) {
	inbox := fixtureNotificationInbox()
	deps := pilotDeps(nil, nil)
	deps.NotificationInbox = inbox
	h := newTestHandler(t, deps)
	viewer := with(bearer(memberToken), "X-Profile-Id", "p-owner")

	capRec := do(t, h, http.MethodGet, Prefix+"/notifications/capabilities", "", viewer)
	if capRec.Code != http.StatusOK {
		t.Fatalf("capabilities status = %d, want 200", capRec.Code)
	}
	var caps map[string]any
	if err := json.Unmarshal(capRec.Body.Bytes(), &caps); err != nil {
		t.Fatal(err)
	}
	if caps["batch_read"] != true {
		t.Fatalf("batch_read = %v, want true", caps["batch_read"])
	}

	if rec := do(t, h, http.MethodPost, Prefix+"/notifications/read", `{"ids":[]}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("empty ids status = %d, want 422", rec.Code)
	}
	if rec := do(t, h, http.MethodPost, Prefix+"/notifications/read", `{"ids":["d1","d1"]}`, viewer); rec.Code != http.StatusUnprocessableEntity {
		t.Fatalf("dup ids status = %d, want 422", rec.Code)
	}
	if rec := do(t, h, http.MethodPost, Prefix+"/notifications/read", `{"ids":["d1","missing"]}`, viewer); rec.Code != http.StatusNotFound {
		t.Fatalf("missing id status = %d, want 404", rec.Code)
	}

	rec := do(t, h, http.MethodPost, Prefix+"/notifications/read", `{"ids":["d1","d2"]}`, viewer)
	if rec.Code != http.StatusOK {
		t.Fatalf("valid status = %d, want 200; body=%s", rec.Code, rec.Body.String())
	}
	var body NotificationReadBatchResult
	if err := json.Unmarshal(rec.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if body.Marked != 2 {
		t.Fatalf("marked = %d, want 2", body.Marked)
	}
}
