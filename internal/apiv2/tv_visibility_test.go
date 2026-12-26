package apiv2

import (
	"context"
	"net/http"
	"net/url"
	"testing"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// A cursor from a different view can skip channels even when the lineup
// revision, search and position are all identical.
func TestTVVisibilityCursors(t *testing.T) {
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: numberedTVChannels(3), timezone: "UTC"})
	for _, tc := range []struct{ route, filter, other string }{
		{"/tv/channels", "include_personal=true", ""},
		{"/tv/guide", "include_personal=true&personal_only=true", "include_personal=true"},
		{"/tv/on-now", "personal_only=true", ""},
		{"/tv/channels", "manage=true&q=channel", "q=channel"},
		{"/tv/channels", "manage=true&hidden_only=true", "manage=true"},
	} {
		t.Run(tc.route+"?"+tc.filter, func(t *testing.T) {
			query, _ := url.ParseQuery(tc.filter)
			query.Set("limit", "1")
			read := tvListReader(h, tc.route)
			first := read(t, query)
			query.Set("cursor", first.Next)
			if second := read(t, query); second.Position.Offset != 1 || second.Position.PreviousCursor == "" {
				t.Fatalf("second page at %+v", second.Position)
			}
			other, _ := url.ParseQuery(tc.other)
			other.Set("cursor", first.Next)
			path := Prefix + tc.route + "?" + other.Encode()
			if tc.route == "/tv/guide" {
				path = tvGuideQuery(other)
			}
			requireProblem(t, do(t, h, http.MethodGet, path, "", tvTestViewer), TypeInvalidCursor)
		})
	}
}

func TestTVVisibilityFilterConflicts(t *testing.T) {
	h := tvTestHandler(t, fixtureTVViewer())
	for path, field := range map[string]string{
		"channels?hidden_only=true":                      "hidden_only",
		"channels?manage=true&include_personal=true":     "manage",
		"guide?personal_only=true&mode=live":             "personal_only",
		"on-now?channel_id=ch-000&include_personal=true": "channel_id",
	} {
		requireTVValidationError(t, do(t, h, http.MethodGet, Prefix+"/tv/"+path, "", tvTestViewer), "query."+field, codeInvalid)
	}
}

type tvVisibilityViewer struct {
	*fakeTVViewer
	mark string
	show bool
}

func (v *tvVisibilityViewer) TVSetChannelHidden(_ context.Context, scope access.Scope, id string, hidden bool, expected *bool, mark string) (string, error) {
	if scope.ProfileID != "p-owner" || id != "ch-000" {
		return "", tv.ErrNotFound
	}
	if expected != nil && *expected != (v.mark != "") || mark != "" && mark != v.mark {
		return "", tv.ErrStaleRevision
	}
	if !hidden {
		v.mark = ""
	} else if v.mark == "" {
		v.mark = uuid.NewString()
	}
	return v.mark, nil
}

func (v *tvVisibilityViewer) TVSetServerChannelsShown(_ context.Context, scope access.Scope, show bool, expected *bool) error {
	if scope.ProfileID != "p-owner" {
		return tv.ErrNotFound
	}
	if expected != nil && *expected != v.show {
		return tv.ErrStaleRevision
	}
	v.show = show
	return nil
}

// The same state tag has opposite meanings to the two writes. A stale
// change to one must not undo a newer choice on another device.
func TestTVVisibilityWrites(t *testing.T) {
	viewer := &tvVisibilityViewer{fakeTVViewer: fixtureTVViewer(), show: true}
	deps := fixtureDeps()
	deps.TV, deps.TVViewer = fakeTV{settings: tv.Settings{Enabled: true}}, viewer
	h := newTestHandler(t, deps)
	const channel = Prefix + "/tv/hidden-channels/ch-000"
	const server = Prefix + "/tv/server-channels"
	const off, on = `{"show":false}`, `{"show":true}`
	shown := with(tvTestViewer, "If-Match", `"shown"`)
	hidden := with(tvTestViewer, "If-Match", `"hidden"`)
	write := func(method, path, body string, headers map[string]string) string {
		t.Helper()
		rec := do(t, h, method, path, body, headers)
		if rec.Code != http.StatusNoContent || rec.Body.Len() != 0 {
			t.Fatalf("%s %s: %d %s", method, path, rec.Code, rec.Body.String())
		}
		return rec.Header().Get("ETag")
	}
	original := write(http.MethodPut, channel, "", shown)
	if original != `"`+viewer.mark+`"` {
		t.Fatalf("hide ETag = %q, want the quoted mark for Undo", original)
	}
	write(http.MethodPut, server, off, shown)
	requireProblem(t, do(t, h, http.MethodDelete, channel, "", shown), TypePreconditionFailed)
	requireProblem(t, do(t, h, http.MethodPut, server, on, shown), TypePreconditionFailed)
	if viewer.mark == "" || viewer.show {
		t.Fatal("a stale write restored hidden channels")
	}
	write(http.MethodDelete, channel, "", hidden)
	write(http.MethodPut, server, on, hidden)
	requireProblem(t, do(t, h, http.MethodPut, channel, "", with(shown, "If-None-Match", `W/"shown"`)), TypePreconditionFailed)
	requireProblem(t, do(t, h, http.MethodPut, channel, "", with(tvTestViewer, "If-Match", "shown")), TypeMalformedRequest)
	requireProblem(t, do(t, h, http.MethodPut, server, off, with(tvTestViewer, "If-Match", `W/"shown"`)), TypePreconditionFailed)
	requireProblem(t, do(t, h, http.MethodPut, server, "{}", tvTestViewer), TypeValidationFailed)
	requireProblem(t, do(t, h, http.MethodPut, channel, "", with(bearer(grantedAppToken), "X-Profile-Id", "p-owner")), TypePermissionDenied)
	if viewer.mark != "" || !viewer.show {
		t.Fatal("a rejected write hid channels")
	}
	// The first device's old Undo must not remove a replacement mark.
	replacement := write(http.MethodPut, channel, "", shown)
	if replacement == original || write(http.MethodPut, channel, "", tvTestViewer) != replacement {
		t.Fatal("the mark must change on re-hide and stay stable on repeated hide")
	}
	requireProblem(t, do(t, h, http.MethodDelete, channel, "", with(tvTestViewer, "If-Match", original)), TypePreconditionFailed)
	requireProblem(t, do(t, h, http.MethodDelete, channel, "", with(tvTestViewer, "If-Match", "W/"+replacement)), TypePreconditionFailed)
	requireProblem(t, do(t, h, http.MethodDelete, channel, "", with(tvTestViewer, "If-Match", original+`, "hidden"`)), TypeMalformedRequest)
	if viewer.mark == "" {
		t.Fatal("a stale Undo removed the replacement mark")
	}
	write(http.MethodDelete, channel, "", with(tvTestViewer, "If-Match", replacement))
	if viewer.mark != "" {
		t.Fatal("Undo did not remove its own mark")
	}
}
