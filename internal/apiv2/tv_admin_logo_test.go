package apiv2

import (
	"bytes"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

// TestAdminTVChannelColor pins a channel's color through the admin routes:
// one of the fixed names is stored and read back, an explicit null clears
// it, an omitted member keeps it, and any other value is a validation
// failure naming the member that stores nothing.
func TestAdminTVChannelColor(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	star := with(actingRequestAdmin, "If-Match", "*")

	created := do(t, h, http.MethodPost, adminTV+"/channels", `{"name":"Noir","color":"indigo"}`, actingRequestAdmin)
	var channel AdminTVChannel
	decodeBody(t, created.Body, &channel)
	if created.Code != http.StatusCreated || channel.Color != "indigo" {
		t.Fatalf("create: status %d, color %q: %s", created.Code, channel.Color, created.Body.String())
	}
	path := adminTV + "/channels/" + string(channel.ID)
	patch := func(body string) AdminTVChannelWritten {
		t.Helper()
		rec := do(t, h, http.MethodPatch, path, body, star)
		if rec.Code != http.StatusOK {
			t.Fatalf("patch %s: status %d: %s", body, rec.Code, rec.Body.String())
		}
		var out AdminTVChannelWritten
		decodeBody(t, rec.Body, &out)
		return out
	}
	if got := patch(`{"name":"Late Noir"}`); got.Color != "indigo" {
		t.Errorf("a patch without color left it %q, want indigo", got.Color)
	}
	if got := patch(`{"color":"teal"}`); got.Color != "teal" {
		t.Errorf("a patch to teal left it %q", got.Color)
	}
	if got := patch(`{"color":null}`); got.Color != "" {
		t.Errorf("an explicit null left the color %q, want none", got.Color)
	}
	writes := len(lineup.writes)
	for _, body := range []string{`{"color":"#ff0000"}`, `{"color":"Indigo"}`, `{"color":"black"}`} {
		requireTVValidationError(t, do(t, h, http.MethodPatch, path, body, star), "body.color", codeInvalid)
	}
	rec := do(t, h, http.MethodPost, adminTV+"/channels", `{"name":"Other","color":"#ff0000"}`, actingRequestAdmin)
	if doc := requireProblem(t, rec, TypeValidationFailed); len(doc.Errors) != 1 || doc.Errors[0].Location != "body.color" {
		t.Errorf("a created channel with a hex color: errors %+v, want one at body.color", doc.Errors)
	}
	if len(lineup.writes) != writes {
		t.Errorf("a refused color reached the lineup: %q", lineup.writes[writes:])
	}
}

// tvLogoForm is a multipart body with one part named field.
func tvLogoForm(t *testing.T, field, contentType string, data []byte) (body, formType string) {
	t.Helper()
	var buf bytes.Buffer
	form := multipart.NewWriter(&buf)
	header := textproto.MIMEHeader{}
	header.Set("Content-Disposition", `form-data; name="`+field+`"; filename="logo"`)
	header.Set("Content-Type", contentType)
	part, err := form.CreatePart(header)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := part.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	return buf.String(), form.FormDataContentType()
}

// tvTestPNG is the smallest PNG: enough for the route, which leaves decoding
// to the service.
var tvTestPNG = []byte("\x89PNG\r\n\x1a\n\x00\x00\x00\rIHDR\x00\x00\x00\x01\x00\x00\x00\x01\x08\x06\x00\x00\x00\x1f\x15\xc4\x89")

// TestAdminTVChannelLogo pins the logo routes: an upload is a guarded write
// of the channel, answers the channel with its logo and a new validator, and
// reaches the service with the image's bytes; a delete answers 204; and a
// request without If-Match, with a stale validator, without an image part or
// with one over the limit writes nothing.
func TestAdminTVChannelLogo(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	path := adminTV + "/channels/ch-1/logo"
	body, formType := tvLogoForm(t, "image", "image/png", tvTestPNG)
	put := func(body, formType string, headers map[string]string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPut, path, body, with(headers, "Content-Type", formType))
	}
	current := adminTVTag(t, do(t, h, http.MethodGet, adminTV+"/channels/ch-1", "", actingRequestAdmin))

	requireProblem(t, put(body, formType, actingRequestAdmin), TypePreconditionRequired)
	requireProblem(t, put(body, formType, with(actingRequestAdmin, "If-Match", `"0123456789abcdef01234567.zz"`)), TypePreconditionFailed)
	wrongPart, wrongType := tvLogoForm(t, "file", "image/png", tvTestPNG)
	if rec := put(wrongPart, wrongType, with(actingRequestAdmin, "If-Match", current)); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("a form without an image part: status %d %s, want 422", rec.Code, rec.Body.String())
	}
	tooBig, bigType := tvLogoForm(t, "image", "image/png", append(slices.Clone(tvTestPNG), make([]byte, 10<<20)...))
	if rec := put(tooBig, bigType, with(actingRequestAdmin, "If-Match", current)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("an image over 10 MiB: status %d, want 413", rec.Code)
	}
	// What the image library cannot read is the image part being wrong.
	lineup.logoErr = &handlers.APIError{Status: http.StatusBadRequest, Code: "bad_request", Message: "The file is not a supported image."}
	requireTVValidationError(t, put(body, formType, with(actingRequestAdmin, "If-Match", current)), "body.image", codeInvalid)
	lineup.logoErr = nil
	if len(lineup.writes) != 0 {
		t.Fatalf("a refused upload reached the lineup: %q", lineup.writes)
	}

	rec := put(body, formType, with(actingRequestAdmin, "If-Match", current))
	var channel AdminTVChannel
	decodeBody(t, rec.Body, &channel)
	if rec.Code != http.StatusOK || !strings.Contains(channel.LogoURL, "/tv-channel-images/ch-1/logo/") || adminTVTag(t, rec) == current || channel.ETag != rec.Header().Get("ETag") {
		t.Fatalf("upload: status %d, logo %q, validator %q (was %q): %s", rec.Code, channel.LogoURL, rec.Header().Get("ETag"), current, rec.Body.String())
	}
	// The validator the upload was made under no longer matches.
	requireProblem(t, do(t, h, http.MethodDelete, path, "", with(actingRequestAdmin, "If-Match", current)), TypePreconditionFailed)
	if rec := do(t, h, http.MethodDelete, path, "", with(actingRequestAdmin, "If-Match", channel.ETag)); rec.Code != http.StatusNoContent {
		t.Fatalf("delete: status %d %s, want 204", rec.Code, rec.Body.String())
	}
	var after AdminTVChannel
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channels/ch-1", "", actingRequestAdmin).Body, &after)
	if after.LogoURL != "" {
		t.Errorf("the channel still has logo %q after the delete", after.LogoURL)
	}
	want := []string{"put logo ch-1 " + "33 bytes", "delete logo ch-1"}
	if !slices.Equal(lineup.writes, want) {
		t.Errorf("writes = %q, want %q", lineup.writes, want)
	}
	requireProblem(t, do(t, h, http.MethodDelete, adminTV+"/channels/ch-9/logo", "", with(actingRequestAdmin, "If-Match", "*")), TypeNotFound)
}

// TestAdminTVChannelLogoPartTypeDoesNotDecide pins that the type an image
// part declares is not what admits a logo: a client that sends the bytes as
// application/octet-stream, under another name for PNG, or with no type at
// all reaches the service, which judges the bytes. The size limit holds
// whatever the part declares.
func TestAdminTVChannelLogoPartTypeDoesNotDecide(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	path := adminTV + "/channels/ch-1/logo"
	star := with(actingRequestAdmin, "If-Match", "*")
	for _, declared := range []string{"application/octet-stream", "image/x-png", "text/plain", "image/gif"} {
		body, formType := tvLogoForm(t, "image", declared, tvTestPNG)
		if rec := do(t, h, http.MethodPut, path, body, with(star, "Content-Type", formType)); rec.Code != http.StatusOK {
			t.Errorf("a PNG declared as %s: status %d %s; want it passed on to the service", declared, rec.Code, rec.Body.String())
		}
	}
	if len(lineup.writes) != 4 {
		t.Errorf("writes = %q; want the four uploads", lineup.writes)
	}
	tooBig, bigType := tvLogoForm(t, "image", "application/octet-stream", append(slices.Clone(tvTestPNG), make([]byte, 10<<20)...))
	if rec := do(t, h, http.MethodPut, path, tooBig, with(star, "Content-Type", bigType)); rec.Code != http.StatusRequestEntityTooLarge {
		t.Errorf("an untyped part over 10 MiB: status %d, want 413", rec.Code)
	}
}
