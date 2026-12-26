package apiv2

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"testing"
)

// TestAdminTVSourcesNumberInListOrder pins the list order mode over the
// API: a source is created in it from a first number, the first number is
// changed by itself, and a mode or a first number out of range is refused
// with the field named.
func TestAdminTVSourcesNumberInListOrder(t *testing.T) {
	h, _ := adminTVLiveHandler(t)
	send := func(method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
		return do(t, h, method, adminTV+path, body, headers)
	}
	rec := send(http.MethodPost, "/sources", `{"kind":"playlist","name":"Big list","playlist":{"url":"`+liveTestAddress+`"},"number_mode":"list_order","number_start":100}`, actingRequestAdmin)
	var source AdminTVSource
	decodeBody(t, bytes.NewBuffer(rec.Body.Bytes()), &source)
	if rec.Code != http.StatusCreated || source.NumberMode != "list_order" || source.NumberStart != 100 {
		t.Fatalf("create = %d %s", rec.Code, rec.Body.String())
	}
	path := "/sources/" + string(source.ID)
	rec = send(http.MethodPatch, path, `{"number_start":500}`, with(actingRequestAdmin, "If-Match", source.ETag))
	var updated AdminTVSource
	decodeBody(t, bytes.NewBuffer(rec.Body.Bytes()), &updated)
	if rec.Code != http.StatusOK || updated.NumberMode != "list_order" || updated.NumberStart != 500 {
		t.Fatalf("a new first number = %d %s", rec.Code, rec.Body.String())
	}
	const first = "body.number_start"
	for _, tc := range []struct{ body, location, code string }{
		{`{"number_start":0}`, first, codeOutOfRange},
		{`{"number_start":1000001}`, first, codeOutOfRange},
		{`{"number_mode":"by_name"}`, "body.number_mode", codeInvalidEnum},
	} {
		requireTVValidationError(t, send(http.MethodPatch, path, tc.body, with(actingRequestAdmin, "If-Match", updated.ETag)), tc.location, tc.code)
	}
	requireTVValidationError(t, send(http.MethodPost, "/sources", `{"kind":"playlist","name":"x","playlist":{"url":"`+liveTestAddress+`"},"number_start":0}`, actingRequestAdmin), first, codeOutOfRange)
}
