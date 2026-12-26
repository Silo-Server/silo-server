package apiv2

import (
	"encoding/base64"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// A private collection bookmark must survive changes to earlier results
// without putting its name or ID in a request URL.
func TestPersonalCollectionOptionCursor(t *testing.T) {
	cursors := NewCursors([]byte("test-personal-options"))
	scope := access.Scope{UserID: 7, ProfileID: "owner"}
	in := &PersonalChannelOptionsInput{Kind: "personal_collection", Search: "Drama"}
	key := personalOptionScope(scope, in)
	last := tv.PersonalOption{Kind: in.Kind, ID: "private-source", Label: "Family dramas"}
	cursor, err := personalOptionNext(cursors, key, tv.PersonalOptionsQuery{Kind: in.Kind}, []tv.PersonalOption{last})
	if err != nil {
		t.Fatal(err)
	}
	body, _, _ := strings.Cut(cursor, ".")
	raw, err := base64.RawURLEncoding.DecodeString(body)
	if err != nil || strings.Contains(string(raw), last.ID) || strings.Contains(string(raw), last.Label) {
		t.Fatalf("exposed collection bookmark or malformed token: %s, %v", raw, err)
	}
	in.Cursor = cursor
	q, p := personalOptionQuery(cursors, key, in)
	if p != nil || q.After.ID != last.ID || q.After.Name != last.Label || q.Offset != 0 {
		t.Errorf("resume = %+v, %v", q, p)
	}
	other := scope
	other.ProfileID = "another"
	moreRestricted := scope
	moreRestricted.MaxPlaybackQuality = "1080p"
	for _, changed := range []access.Scope{other, moreRestricted} {
		if _, p := personalOptionQuery(cursors, personalOptionScope(changed, in), in); p == nil {
			t.Error("continued after scope changed")
		}
	}
}

func TestPersonalChannelInputs(t *testing.T) {
	deps := fixtureDeps()
	deps.TV = fakeTV{settings: tv.Settings{Enabled: true}}
	h := newTestHandler(t, deps)
	const root = Prefix + "/tv/personal-channels"
	const request = `"request_id":"278cb5ad-d641-44a1-8b57-e2c4e9c7e785",`
	const rule = `"name":"Shows","schedule_rule":{"ordering":"shuffle_shows","sources":{"series_ids":["show"]}}`
	for _, tc := range []struct{ path, body string }{
		{"", `{` + request + `"profile_id":"another",` + rule + `}`},
		{"", `{` + request + `"name":"Shows","schedule_rule":{"ordering":"shuffle","selector":{"series_id":"show"}}}`},
		{"/preview", `{` + request + `"channel_id":"pc_1",` + rule + `}`},
		{"/preview", `{` + rule + `}`},
		{"/bulk-create", `{"items":[{` + request + rule + `}]}`},
	} {
		requireProblem(t, do(t, h, http.MethodPost, root+tc.path, tc.body, tvTestViewer), TypeValidationFailed)
	}
	// A member can reach the unwired service. A granted app must stop before it.
	requireProblem(t, do(t, h, http.MethodGet, root, "", tvTestViewer), TypeDependencyUnavailable)
	requireProblem(t, do(t, h, http.MethodGet, root, "", with(bearer(grantedAppToken), "X-Profile-Id", "p-owner")), TypePermissionDenied)
}
