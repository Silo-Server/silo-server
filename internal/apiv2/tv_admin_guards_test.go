package apiv2

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

func TestAdminTVCollectionOrderGuard(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	const path = adminTV + "/collection-order"
	const body = `{"collection_ids":["col-1"]}`
	read := do(t, h, http.MethodGet, path, "", actingRequestAdmin)
	tag := read.Header().Get("ETag")
	if read.Code != http.StatusOK || tag == "" {
		t.Fatalf("read order: status %d, ETag %q", read.Code, tag)
	}
	if got := do(t, h, http.MethodPut, path, body, actingRequestAdmin); got.Code != http.StatusPreconditionRequired {
		t.Fatalf("unconditional write: %d", got.Code)
	}
	lineup.collections = append(lineup.collections, tv.AdminCollection{Collection: tv.Collection{ID: "col-2"}})
	if got := do(t, h, http.MethodPut, path, body, with(actingRequestAdmin, "If-Match", tag)); got.Code != http.StatusPreconditionFailed || len(lineup.writes) != 0 {
		t.Fatalf("write after a creation: status %d, writes %q", got.Code, lineup.writes)
	}
}

// TestAdminTVCollectionPatchRefusesNull pins that null is not a way to leave
// a collection's member unchanged, nor to clear one: no member of a
// collection can be cleared.
func TestAdminTVCollectionPatchRefusesNull(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	rec := do(t, h, http.MethodPatch, adminTV+"/collections/col-1", `{"name":null}`, with(actingRequestAdmin, "If-Match", "*"))
	problem := requireProblem(t, rec, TypeValidationFailed)
	if len(problem.Errors) != 1 || problem.Errors[0].Location != "body.name" || len(lineup.writes) != 0 {
		t.Fatalf("a null name: errors %+v, writes %q; want refused at body.name", problem.Errors, lineup.writes)
	}
}

// TestAdminTVIDsAreBounded pins the length bound on every id an admin TV
// request carries outside its path's own channel or collection: the ids in a
// collection's channel list and a bulk edit. Each is refused by its bound,
// before the service is asked what the id names.
func TestAdminTVIDsAreBounded(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	star := with(actingRequestAdmin, "If-Match", "*")
	long := strings.Repeat("x", adminTVIDMaxLen+1)
	for name, c := range map[string]struct {
		method, path, body, location string
	}{
		"listed channel id":   {http.MethodPut, adminTV + "/collections/col-1/channels", `{"channel_ids":["` + long + `"]}`, "body.channel_ids[0]"},
		"bulk item's channel": {http.MethodPatch, adminTV + "/channels/bulk", `{"items":[{"id":"` + long + `","etag":"\"x\"","enabled":false}]}`, "body.items[0].id"},
	} {
		problem := requireProblem(t, do(t, h, c.method, c.path, c.body, star), TypeValidationFailed)
		if len(problem.Errors) != 1 || problem.Errors[0].Location != c.location || !strings.Contains(problem.Errors[0].Detail, "length") {
			t.Errorf("%s one past its bound: errors %+v; want one length error at %s", name, problem.Errors, c.location)
		}
	}
}

// TestAdminTVMutationsAreRefusedOnADemoServer walks every operation that
// authors the lineup on a server in demo mode. A visitor's account, which is
// not an administrator, is told the action is not available in demo mode by
// every operation that writes, and the lineup is not touched; an
// administrator still writes. The rule preview and group lookup only read
// local data and need no demo restriction.
func TestAdminTVMutationsAreRefusedOnADemoServer(t *testing.T) {
	lineup := newFakeAdminTV()
	deps := fixtureDeps()
	deps.AdminTV, deps.DemoSettings = lineup, fakeSettings{demo: true}
	h := newTestHandler(t, deps)
	visitor := with(with(bearer(memberToken), "X-Profile-Id", "p-owner"), "If-Match", "*")
	var refused []string
	for _, op := range adminTVOperations() {
		if op.Method == http.MethodGet {
			continue
		}
		rec := do(t, h, op.Method, adminTVPath(op), "{}", visitor)
		problem := requireProblem(t, rec, TypePermissionDenied)
		if strings.Contains(problem.Detail, "demo mode") {
			refused = append(refused, op.OperationID)
		} else if op.OperationID != "previewAdminTVScheduleRule" && op.OperationID != "lookupAdminTVSourceGroups" {
			t.Errorf("%s on a demo server answers %q, not the demo refusal", op.OperationID, problem.Detail)
		}
	}
	slices.Sort(refused)
	// The live routes that reach out (a test, a discovery, a refresh) are
	// refused too: a demo server's visitors must not make it connect
	// anywhere.
	want := []string{"allowAdminTVCollectionChannels", "bulkCreateAdminTVChannels", "bulkUpdateAdminTVChannels", "createAdminTVChannel", "createAdminTVCollection",
		"createAdminTVGuideSource", "createAdminTVSource", "deleteAdminTVChannel",
		"deleteAdminTVChannelLogo", "deleteAdminTVChannelOnScreenLogo", "deleteAdminTVChannels", "deleteAdminTVCollection", "deleteAdminTVGuideSource", "deleteAdminTVSource", "discoverAdminTVTuners",
		"draftAdminTVLiveAccess", "duplicateAdminTVChannel", "lookupAdminTVGuideSourceAddress", "lookupAdminTVSourceAddress", "numberAdminTVChannels", "putAdminTVChannelDelay", "putAdminTVChannelGuide", "putAdminTVChannelLogo", "putAdminTVChannelOnScreenLogo", "putAdminTVScheduleRule",
		"refreshAdminTVGuideSource", "refreshAdminTVSource",
		"replaceAdminTVChannelCollections", "replaceAdminTVCollectionChannels", "replaceAdminTVCollectionContents", "replaceAdminTVCollectionOrder", "replaceAdminTVCollectionProfiles", "replaceAdminTVGroupAccess", "replaceAdminTVHomeRows",
		"replaceAdminTVLiveAccessGroup", "replaceAdminTVLiveAccessProfile", "replaceAdminTVLiveAccessUser",
		"replaceAdminTVProfileAccess", "replaceAdminTVUserAccess",
		"stopAdminTVStream", "switchAdminTVChannels", "switchAdminTVSourceChannels", "testAdminTVSource", "testAdminTVSourceDraft", "unfollowAdminTVCollection",
		"updateAdminTVChannel", "updateAdminTVCollection", "updateAdminTVGuideSource", "updateAdminTVSettings", "updateAdminTVSource"}
	if !slices.Equal(refused, want) {
		t.Errorf("demo mode refused %v\nwant               %v", refused, want)
	}
	if len(lineup.writes) != 0 {
		t.Fatalf("a refused request reached the lineup: %q", lineup.writes)
	}
	rec := do(t, h, http.MethodPatch, adminTV+"/channels/ch-2", `{"name":"Films"}`, with(actingRequestAdmin, "If-Match", "*"))
	if rec.Code != http.StatusOK {
		t.Fatalf("demo mode refused an administrator: %d %s", rec.Code, rec.Body.String())
	}
}

// TestAdminTVChannelEditsReportTheRebuild pins the warnings member of a
// channel edit and of each bulk item: what the rebuild of a channel the edit
// turned on found, and an empty list, never null, for any other edit.
func TestAdminTVChannelEditsReportTheRebuild(t *testing.T) {
	lineup := newFakeAdminTV()
	lineup.warnings = []tv.ScheduleWarning{tv.WarningScheduleNotBuilt}
	h := adminTVTestHandler(t, lineup)
	star := with(actingRequestAdmin, "If-Match", "*")
	patch := func(id, body string) AdminTVChannelWritten {
		t.Helper()
		rec := do(t, h, http.MethodPatch, adminTV+"/channels/"+id, body, star)
		var got AdminTVChannelWritten
		decodeBody(t, rec.Body, &got)
		if rec.Code != http.StatusOK || got.Warnings == nil || got.ID != ID(id) || rec.Header().Get("ETag") != got.ETag {
			t.Fatalf("edit of %s = %d %s", id, rec.Code, rec.Body.String())
		}
		return got
	}
	if got := patch("ch-1", `{"name":"Renamed"}`); len(got.Warnings) != 0 {
		t.Errorf("an edit that turns nothing on warns %v", got.Warnings)
	}
	if got := patch("ch-3", `{"enabled":true}`); !slices.Equal(got.Warnings, []string{"schedule_not_built"}) {
		t.Errorf("turning a channel on answered warnings %v", got.Warnings)
	}

	lineup = newFakeAdminTV()
	lineup.warnings = []tv.ScheduleWarning{tv.WarningSelectorMatchesNothing}
	h = adminTVTestHandler(t, lineup)
	tag := func(id string) string {
		return adminTVTag(t, do(t, h, http.MethodGet, adminTV+"/channels/"+id, "", actingRequestAdmin))
	}
	quoted := func(tag string) string { return strconv.Quote(tag) }
	body := `{"items":[{"id":"ch-3","etag":` + quoted(tag("ch-3")) + `,"enabled":true},{"id":"ch-2","etag":` + quoted(tag("ch-2")) + `,"name":"Films"}]}`
	rec := do(t, h, http.MethodPatch, adminTV+"/channels/bulk", body, actingRequestAdmin)
	var got Collection[AdminTVChannelWritten]
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusOK || len(got.Items) != 2 || !slices.Equal(got.Items[0].Warnings, []string{"selector_matches_nothing"}) ||
		got.Items[1].Warnings == nil || len(got.Items[1].Warnings) != 0 {
		t.Fatalf("bulk edit = %d %s", rec.Code, rec.Body.String())
	}
}

// TestAdminTVSchedulePreviewRoute pins the preview route: it passes the rule
// on as the rule write does, leaving an omitted seed to the service, reports
// the count and the slots, refuses what the rule write refuses, takes no
// validator, and answers 503 with Retry-After when the server has no room.
func TestAdminTVSchedulePreviewRoute(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	preview := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, adminTV+"/schedule-rule-preview", body, actingRequestAdmin)
	}
	rec := preview(`{"selector":{"library_ids":["3"],"genres":["Comedy"]},"ordering":"shuffle"}`)
	var got AdminTVSchedulePreview
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusOK || got.CandidateCount != 2 || got.Truncated || got.Capped || len(got.Slots) != 2 ||
		got.Slots[0].Title != "Heat" || got.Slots[0].MediaItemID != "item-Heat" || !got.Slots[0].EndAt.Equal(got.Slots[1].StartAt.Time) ||
		got.Slots[1].Subtitle != "Pilot" || got.Slots[1].SeasonNumber == nil || *got.Slots[1].EpisodeNumber != 1 {
		t.Fatalf("preview = %d %s", rec.Code, rec.Body.String())
	}
	if want := `preview {"library_ids":[3],"genres":["Comedy"]} seeded false`; !slices.Equal(lineup.writes, []string{want}) {
		t.Fatalf("the service was given %q, want %q", lineup.writes, want)
	}
	for name, body := range map[string]string{
		"empty selector":          `{"selector":{},"ordering":"aired"}`,
		"unknown selector member": `{"selector":{"studio":"x"},"ordering":"aired"}`,
		"null selector member":    `{"selector":{"genres":null,"series_id":"series-9"},"ordering":"aired"}`,
		"null ordering":           `{"selector":{"genres":["x"]},"ordering":null}`,
		"library id zero":         `{"selector":{"library_ids":["0"]},"ordering":"aired"}`,
	} {
		if rec := preview(body); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s; want 422", name, rec.Code, rec.Body.String())
		}
	}
	if len(lineup.writes) != 1 {
		t.Errorf("a refused preview reached the service: %q", lineup.writes[1:])
	}

	lineup.busy = true
	busy := preview(`{"selector":{"genres":["Comedy"]},"ordering":"shuffle"}`)
	requireProblem(t, busy, TypeDependencyUnavailable)
	if busy.Header().Get("Retry-After") == "" {
		t.Error("a preview refused for want of room names no Retry-After")
	}
}

// TestAdminTVSchedulePreviewOfADraft pins the preview of a rule of sources
// and a filter: it reaches the service as content, the answer carries the
// counts, the stretch, and blocks when asked for them, what a rule write
// refuses is refused at the member, and counting alone answers while
// previews are refused for load.
func TestAdminTVSchedulePreviewOfADraft(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	preview := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, adminTV+"/schedule-rule-preview", body, actingRequestAdmin)
	}
	var got AdminTVSchedulePreview
	// A rule of sources and a filter reaches the service as content; the
	// answer carries the counts, the stretch, and blocks when asked for them.
	draft := `{"sources":{"library_collection_ids":["col-1"],"series_ids":["series-9"]},` +
		`"filter":{"media_scope":"video","library_ids":["3"],"groups":[{"match":"all","rules":[{"field":"genre","op":"is_not","value":"Horror"}]}]},` +
		`"ordering":"shuffle_shows","guide_min_duration_seconds":600}`
	rec := preview(draft)
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusOK || got.CountOnly || got.TitleCount != 2 || got.MovieCount != 1 || got.SeriesCount != 1 || got.EpisodeCount != 1 ||
		got.RuntimeSeconds != 117*60 || got.RepeatsAfterSeconds != 117*60 || !got.To.Equal(got.From.Add(24*time.Hour)) || len(got.Slots) != 3 {
		t.Fatalf("preview of a draft = %d %s", rec.Code, rec.Body.String())
	}
	if movie, episode, block := got.Slots[0], got.Slots[1], got.Slots[2]; movie.Kind != "program" || movie.MediaType != "movie" || movie.ProgramCount != 1 ||
		movie.Year == nil || *movie.Year != 1995 || movie.ContentRating != "R" || episode.MediaType != "episode" ||
		block.Kind != "block" || block.ProgramCount != 3 || block.Title != "" || block.MediaItemID != "" || block.Year != nil {
		t.Fatalf("preview slots = %s", rec.Body.String())
	}
	if want := `preview {"version":2,"sources":{"library_collection_ids":["col-1"],"series_ids":["series-9"]},` +
		`"filter":{"library_ids":[3],"media_scope":"video","match":"all","groups":[{"match":"all","rules":[{"field":"genre","op":"is_not","value":"Horror"}]}]}} seeded false`; !slices.Equal(lineup.writes, []string{want}) {
		t.Fatalf("the service was given %q, want %q", lineup.writes, want)
	}
}

// TestAdminTVSchedulePreviewRefusalsAndCount pins what a preview of a draft
// refuses, each at its member, and what counting alone answers.
func TestAdminTVSchedulePreviewRefusalsAndCount(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	preview := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, adminTV+"/schedule-rule-preview", body, actingRequestAdmin)
	}
	for name, tc := range map[string]struct{ body, location string }{
		"a per-viewer field": {`{"filter":{"groups":[{"match":"all","rules":[{"field":"genre","op":"is","value":"x"},{"field":"watched","op":"is","value":true}]}]},"ordering":"shuffle"}`,
			"body.filter.groups[0].rules[1].field"},
		"selector with sources": {`{"selector":{"genres":["x"]},"sources":{"series_ids":["s"]},"ordering":"shuffle"}`, "body.selector"},
		"nothing selected":      {`{"filter":{"media_scope":"movie"},"ordering":"shuffle"}`, "body.sources"},
		"null sources member":   {`{"sources":{"series_ids":null},"ordering":"shuffle"}`, "body.sources.series_ids"},
		"library id zero":       {`{"filter":{"library_ids":["0"]},"ordering":"shuffle"}`, "body.filter.library_ids[0]"},
	} {
		rec := preview(tc.body)
		var problem Problem
		decodeBody(t, rec.Body, &problem)
		if rec.Code != http.StatusUnprocessableEntity || len(problem.Errors) == 0 || problem.Errors[0].Location != tc.location {
			t.Errorf("%s: %d %s; want 422 at %s", name, rec.Code, rec.Body.String(), tc.location)
		}
	}

	// Counting answers the title counts and no slot.
	rec := preview(`{"sources":{"series_ids":["series-9"]},"ordering":"shuffle","count_only":true}`)
	var got AdminTVSchedulePreview
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusOK || !got.CountOnly || got.TitleCount != 3 || got.MovieCount != 2 || got.SeriesCount != 1 || got.Slots == nil || len(got.Slots) != 0 {
		t.Fatalf("count-only preview = %d %s", rec.Code, rec.Body.String())
	}
}

// TestAdminTVReadsByIDAreNotConditional pins that a channel's and a
// collection's read answer the representation whatever validator the client
// holds: the validator covers what an administrator authors, while the
// answer also carries the timeline's state, the collections that list a
// channel and the profiles a collection is granted to, which change without
// it.
func TestAdminTVReadsByIDAreNotConditional(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	for _, path := range []string{adminTV + "/channels/ch-1", adminTV + "/collections/col-1"} {
		current := adminTVTag(t, do(t, h, http.MethodGet, path, "", actingRequestAdmin))
		rec := do(t, h, http.MethodGet, path, "", with(actingRequestAdmin, "If-None-Match", current))
		if rec.Code != http.StatusOK || rec.Body.Len() == 0 || rec.Header().Get("ETag") != current {
			t.Errorf("%s with its current validator in If-None-Match: %d; want the representation", path, rec.Code)
		}
	}
}

// TestAdminTVRepresentationsCarryWhatTheServerDerives pins the members the
// routes add to what an administrator authors: a channel's timeline state
// and the collections that list it, and how many profiles a collection is
// granted to.
func TestAdminTVRepresentationsCarryWhatTheServerDerives(t *testing.T) {
	lineup := newFakeAdminTV()
	built, horizon := fakeTVTime.Add(-30*time.Minute), fakeTVTime.Add(14*24*time.Hour)
	lineup.channels[0].Rule.BuiltAt, lineup.channels[0].Rule.BuiltCandidates = &built, new(412)
	lineup.channels[0].HorizonAt, lineup.channels[0].CollectionIDs = &horizon, []string{"col-1"}
	lineup.collections[0].GrantedProfileCount = 1
	h := adminTVTestHandler(t, lineup)

	var channel AdminTVChannel
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channels/ch-1", "", actingRequestAdmin).Body, &channel)
	if s := channel.Schedule; s.BuiltAt == nil || !s.BuiltAt.Equal(built) || s.CandidateCount == nil || *s.CandidateCount != 412 ||
		s.HorizonAt == nil || !s.HorizonAt.Equal(horizon) || !slices.Equal(channel.CollectionIDs, []ID{"col-1"}) {
		t.Errorf("channel reads schedule %+v, collections %v", s, channel.CollectionIDs)
	}
	var unbuilt AdminTVChannel
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/channels/ch-2", "", actingRequestAdmin).Body, &unbuilt)
	if s := unbuilt.Schedule; s.BuiltAt != nil || s.CandidateCount != nil || s.HorizonAt != nil || unbuilt.CollectionIDs == nil || len(unbuilt.CollectionIDs) != 0 {
		t.Errorf("a channel with no rule reads schedule %+v, collections %v", s, unbuilt.CollectionIDs)
	}
	var collection AdminTVCollection
	decodeBody(t, do(t, h, http.MethodGet, adminTV+"/collections/col-1", "", actingRequestAdmin).Body, &collection)
	if collection.GrantedProfileCount != 1 {
		t.Errorf("collection reads granted to %d profiles, want 1", collection.GrantedProfileCount)
	}
}
