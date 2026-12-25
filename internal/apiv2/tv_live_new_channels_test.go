package apiv2

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// TestAdminTVSourcesNewChannels pins the new channels setting over the API:
// a source is off and follows no group unless created otherwise, the
// setting and the followed groups are changed, and a setting it does not
// know, or too many groups, is refused.
func TestAdminTVSourcesNewChannels(t *testing.T) {
	h, admin := adminTVLiveHandler(t)
	send := func(method, path, body string, headers map[string]string) (*httptest.ResponseRecorder, AdminTVSource) {
		rec := do(t, h, method, adminTV+path, body, headers)
		var source AdminTVSource
		if rec.Code < 300 {
			decodeBody(t, bytes.NewBuffer(rec.Body.Bytes()), &source)
		}
		return rec, source
	}
	rec, source := send(http.MethodPost, "/sources", `{"kind":"playlist","name":"Plain","playlist":{"url":"`+liveTestAddress+`"}}`, actingRequestAdmin)
	if rec.Code != http.StatusCreated || source.NewChannels != "off" || source.FollowedGroups == nil || len(source.FollowedGroups) != 0 {
		t.Fatalf("create = %d %s; want new_channels off and followed_groups []", rec.Code, rec.Body.String())
	}
	rec, source = send(http.MethodPost, "/sources", `{"kind":"playlist","name":"Events","playlist":{"url":"`+liveTestAddress+`"},`+
		`"new_channels":"groups","followed_groups":["Sports","News","Sports"]}`, actingRequestAdmin)
	if rec.Code != http.StatusCreated || source.NewChannels != "groups" || !slices.Equal(source.FollowedGroups, []string{"News", "Sports"}) {
		t.Fatalf("create following groups = %d %s", rec.Code, rec.Body.String())
	}
	path := "/sources/" + string(source.ID)
	rec, source = send(http.MethodPatch, path, `{"new_channels":"on","followed_groups":[]}`, with(actingRequestAdmin, "If-Match", source.ETag))
	if rec.Code != http.StatusOK || source.NewChannels != "on" || source.FollowedGroups == nil || len(source.FollowedGroups) != 0 {
		t.Fatalf("patch = %d %s; want followed_groups []", rec.Code, rec.Body.String())
	}
	many := `{"followed_groups":[` + `"g"` + string(bytes.Repeat([]byte(`,"g"`), 500)) + `]}`
	long := `{"followed_groups":["` + string(bytes.Repeat([]byte("g"), 2049)) + `"]}`
	// What the server's store refuses, the fake the tests run over refuses.
	for _, body := range []string{`{"new_channels":"sometimes"}`, many, long, `{"followed_groups":["News\u0000"]}`} {
		rec, _ = send(http.MethodPatch, path, body, with(actingRequestAdmin, "If-Match", source.ETag))
		requireProblem(t, rec, TypeValidationFailed)
	}
	// What a follow turned on, counted when it was written: the page says
	// so after the save, whatever its own count was.
	stored, err := admin.GetSource(t.Context(), string(source.ID))
	if err != nil {
		t.Fatal(err)
	}
	off, none := livetv.NewChannelsOff, []string{}
	if stored, err = admin.UpdateSource(t.Context(), stored.ID, stored.Revision, livetv.SourceEdit{NewChannels: &off, FollowedGroups: &none}); err != nil {
		t.Fatal(err)
	}
	if _, err := admin.ApplyLineup(t.Context(), stored.ID, stored.ConfigGeneration, livetv.Lineup{Channels: []livetv.LineupChannel{
		{Key: "id:a", KeyMethod: livetv.KeyChannelID, Name: "A", Group: "Sports"},
		{Key: "id:b", KeyMethod: livetv.KeyChannelID, Name: "B", Group: "Sports"},
		{Key: "id:c", KeyMethod: livetv.KeyChannelID, Name: "C", Group: "News"},
	}}); err != nil {
		t.Fatal(err)
	}
	_, current := send(http.MethodGet, path, "", actingRequestAdmin)
	rec, source = send(http.MethodPatch, path, `{"new_channels":"groups","followed_groups":["Sports"]}`, with(actingRequestAdmin, "If-Match", current.ETag))
	if rec.Code != http.StatusOK || source.TurnedOn != 2 {
		t.Fatalf("following a group = %d %s; want turned_on 2", rec.Code, rec.Body.String())
	}
	if rec, source = send(http.MethodGet, path, "", actingRequestAdmin); source.TurnedOn != 0 {
		t.Fatalf("a read = %s; want no turned_on", rec.Body.String())
	}
}
