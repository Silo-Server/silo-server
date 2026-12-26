package apiv2

import (
	"bytes"
	"context"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// TestAdminTVSourcesRemovalSettings pins the removal settings over the API:
// a new source keeps an unlisted channel seven days and is
// held for shrinking; both are set on create and patch; a window outside 0
// to 365 days is refused.
func TestAdminTVSourcesRemovalSettings(t *testing.T) {
	h, _ := adminTVLiveHandler(t)
	send := func(method, path, body string, headers map[string]string) (int, AdminTVSource, string) {
		rec := do(t, h, method, adminTV+path, body, headers)
		var source AdminTVSource
		if rec.Code < 300 {
			decodeBody(t, bytes.NewBuffer(rec.Body.Bytes()), &source)
		}
		return rec.Code, source, rec.Body.String()
	}
	code, source, body := send(http.MethodPost, "/sources", `{"kind":"playlist","name":"Plain","playlist":{"url":"`+liveTestAddress+`"}}`, actingRequestAdmin)
	if code != http.StatusCreated || source.RemoveUnlistedAfterDays != 7 || source.ChangesHeavily {
		t.Fatalf("create = %d %s; want 7 days and held for shrinking", code, body)
	}
	code, source, body = send(http.MethodPost, "/sources", `{"kind":"playlist","name":"Events","playlist":{"url":"`+liveTestAddress+`"},`+
		`"remove_unlisted_after_days":0,"changes_heavily":true}`, actingRequestAdmin)
	if code != http.StatusCreated || source.RemoveUnlistedAfterDays != 0 || !source.ChangesHeavily {
		t.Fatalf("create = %d %s; want 0 days and not held for shrinking", code, body)
	}
	path := "/sources/" + string(source.ID)
	code, source, body = send(http.MethodPatch, path, `{"remove_unlisted_after_days":30,"changes_heavily":false}`, with(actingRequestAdmin, "If-Match", source.ETag))
	if code != http.StatusOK || source.RemoveUnlistedAfterDays != 30 || source.ChangesHeavily {
		t.Fatalf("patch = %d %s", code, body)
	}
	for _, days := range []string{"-1", "366"} {
		rec := do(t, h, http.MethodPatch, adminTV+path, `{"remove_unlisted_after_days":`+days+`}`, with(actingRequestAdmin, "If-Match", source.ETag))
		requireProblem(t, rec, TypeValidationFailed)
	}
}

// TestAdminTVSourceRemovalDue pins the count asked before saving a lower
// window: it answers for a window in range, refuses one out of it or
// missing, and a source that does not exist is 404.
func TestAdminTVSourceRemovalDue(t *testing.T) {
	h, _ := adminTVLiveHandler(t)
	rec := do(t, h, http.MethodPost, adminTV+"/sources", `{"kind":"playlist","name":"Plain","playlist":{"url":"`+liveTestAddress+`"}}`, actingRequestAdmin)
	var source AdminTVSource
	decodeBody(t, bytes.NewBuffer(rec.Body.Bytes()), &source)
	path := adminTV + "/sources/" + string(source.ID) + "/removal-due"
	rec = do(t, h, http.MethodGet, path+"?remove_unlisted_after_days=0", "", actingRequestAdmin)
	var due AdminTVSourceRemovalDue
	if rec.Code != http.StatusOK {
		t.Fatalf("a window of 0 = %d %s", rec.Code, rec.Body)
	}
	decodeBody(t, bytes.NewBuffer(rec.Body.Bytes()), &due)
	if due.RemovalDueCount != 0 {
		t.Fatalf("a source with no channels: %d due", due.RemovalDueCount)
	}
	for _, query := range []string{"?remove_unlisted_after_days=366", "?remove_unlisted_after_days=-1", ""} {
		requireProblem(t, do(t, h, http.MethodGet, path+query, "", actingRequestAdmin), TypeValidationFailed)
	}
	requireProblem(t, do(t, h, http.MethodGet, adminTV+"/sources/source-404/removal-due?remove_unlisted_after_days=0", "", actingRequestAdmin),
		TypeNotFound)
}

// TestAdminTVSourceSaysItsRemovalIsStalled pins removal_stalled: a source
// with a channel it no longer lists, whose refreshes keep failing, says it
// removes nothing, until a refresh counts again.
func TestAdminTVSourceSaysItsRemovalIsStalled(t *testing.T) {
	h, admin := adminTVLiveHandler(t)
	rec := do(t, h, http.MethodPost, adminTV+"/sources", `{"kind":"playlist","name":"Plain","enabled":true,"playlist":{"url":"`+liveTestAddress+`"}}`,
		actingRequestAdmin)
	var source AdminTVSource
	decodeBody(t, bytes.NewBuffer(rec.Body.Bytes()), &source)
	ctx, id := context.Background(), string(source.ID)
	current, err := admin.GetSource(ctx, id)
	if err != nil {
		t.Fatal(err)
	}
	apply := func(keys ...string) {
		t.Helper()
		var l livetv.Lineup
		for _, k := range keys {
			l.Channels = append(l.Channels, livetv.LineupChannel{Key: "num:" + k, KeyMethod: livetv.KeyNumber, Name: "Channel " + k, Number: k,
				Locator: livetv.NewSecret(liveTestAddress + "/" + k + ".ts")})
		}
		if _, err := admin.ApplyLineup(ctx, id, current.ConfigGeneration, l); err != nil {
			t.Fatal(err)
		}
	}
	stalled := func() bool {
		t.Helper()
		var got AdminTVSource
		decodeBody(t, do(t, h, http.MethodGet, adminTV+"/sources/"+id, "", actingRequestAdmin).Body, &got)
		return got.RemovalStalled
	}
	apply("1", "2")
	apply("1")
	for range livetv.RemovalStalledAfter {
		if stalled() {
			t.Fatal("stalled early")
		}
		if err := admin.RecordFailure(ctx, id, "unreachable"); err != nil {
			t.Fatal(err)
		}
		apply("1")
	}
	if !stalled() {
		t.Fatalf("removal_stalled false after %d failed refreshes", livetv.RemovalStalledAfter)
	}
	if apply("1"); stalled() {
		t.Fatal("removal_stalled true after a refresh that counted")
	}
}
