package apiv2

import (
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
)

// TestAdminTVCreateInOneRequest pins that a creation carries the channel's
// rule and collections to the service as one draft, answers the channel
// with its rule, its collections, and the warning about a number another
// channel has with that channel's name, and names the member of a rule it
// refuses.
func TestAdminTVCreateInOneRequest(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	post := func(path, body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, adminTV+path, body, actingRequestAdmin)
	}
	rec := post("/channels", `{"name":"Comedy","number":"5","collection_ids":["col-1"],`+
		`"schedule_rule":{"filter":{"library_ids":["3"],"groups":[{"match":"all","rules":[{"field":"genre","op":"is","value":"Comedy"}]}]},"ordering":"shuffle_shows"}}`)
	var got AdminTVChannelWritten
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusCreated || got.Name != "Comedy" || got.ScheduleRule == nil || got.ScheduleRule.Ordering != "shuffle_shows" ||
		!slices.Equal(got.ScheduleRule.Filter.LibraryIDs, []ID{"3"}) || !slices.Equal(got.CollectionIDs, []ID{"col-1"}) ||
		len(got.Warnings) != 0 || !got.NumberInUse || len(got.NumberUsedBy) != 1 || got.NumberUsedBy[0].Name != "One" ||
		rec.Header().Get("Location") != adminTV+"/channels/ch-new" || rec.Header().Get("ETag") != got.ETag {
		t.Fatalf("create with a rule = %d %s", rec.Code, rec.Body.String())
	}
	// Without a number none is given unless asked for.
	rec = post("/channels", `{"name":"Plain"}`)
	got = AdminTVChannelWritten{}
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusCreated || got.Number != "" || got.ScheduleRule != nil || got.Warnings == nil || got.NumberUsedBy == nil {
		t.Fatalf("a plain create = %d %s", rec.Code, rec.Body.String())
	}
	rec = post("/channels", `{"name":"Numbered","auto_number":true}`)
	got = AdminTVChannelWritten{}
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusCreated || got.Number != "6" {
		t.Fatalf("a create with auto_number = %d %s", rec.Code, rec.Body.String())
	}
	for name, tc := range map[string]struct{ body, location string }{
		"a per-viewer field": {`{"name":"x","schedule_rule":{"filter":{"groups":[{"match":"all","rules":[{"field":"watched","op":"is","value":true}]}]},"ordering":"shuffle"}}`,
			"body.schedule_rule.filter.groups[0].rules[0].field"},
		"an empty rule":             {`{"name":"x","schedule_rule":{"sources":{},"ordering":"shuffle"}}`, "body.schedule_rule.sources"},
		"a null member of the rule": {`{"name":"x","schedule_rule":{"filter":{"library_ids":["1"]},"versions":null,"ordering":"shuffle"}}`, "body.schedule_rule.versions"},
		"a null in the rule":        {`{"name":"x","schedule_rule":{"sources":{"series_ids":null},"ordering":"shuffle"}}`, "body.schedule_rule.sources.series_ids"},
		"an unknown collection":     {`{"name":"x","collection_ids":["col-none"]}`, "body.collection_ids"},
	} {
		rec := post("/channels", tc.body)
		var problem Problem
		decodeBody(t, rec.Body, &problem)
		if rec.Code != http.StatusUnprocessableEntity || len(problem.Errors) == 0 || problem.Errors[0].Location != tc.location {
			t.Errorf("%s: %d %s; want 422 at %s", name, rec.Code, rec.Body.String(), tc.location)
		}
	}
	if want := []string{"create channel Comedy", "create channel Plain", "create channel Numbered"}; !slices.Equal(lineup.writes, want) {
		t.Fatalf("the service stored %q, want %q", lineup.writes, want)
	}

	rec = post("/channels/ch-2/duplicate", `{}`)
	got = AdminTVChannelWritten{}
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusCreated || got.ID != "ch-copy" || got.Enabled || got.Number != "6" || rec.Header().Get("Location") != adminTV+"/channels/ch-copy" {
		t.Fatalf("duplicate = %d %s", rec.Code, rec.Body.String())
	}
	requireProblem(t, post("/channels/ch-none/duplicate", `{}`), TypeNotFound)
}

// TestAdminTVBulkCreateRoute pins the bulk creation: a dry run answers each
// draft's number and title count and stores nothing, drafts without a number
// count on from each other, a write answers the channels, and a draft that
// is refused names its item.
func TestAdminTVBulkCreateRoute(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	post := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, adminTV+"/channels/bulk-create", body, actingRequestAdmin)
	}
	items := `"items":[{"name":"A","schedule_rule":{"sources":{"series_ids":["series-9"]},"ordering":"shuffle"}},` +
		`{"name":"B"},{"name":"C","number":"5"},{"name":"D","auto_number":false}]`
	rec := post(`{"dry_run":true,` + items + `}`)
	var got AdminTVChannelBulkCreateResult
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusOK || !got.DryRun || len(got.Items) != 4 {
		t.Fatalf("dry run = %d %s", rec.Code, rec.Body.String())
	}
	a, b, c, d := got.Items[0], got.Items[1], got.Items[2], got.Items[3]
	if a.Number != "6" || a.TitleCount == nil || *a.TitleCount != 3 || *a.MovieCount != 2 || *a.SeriesCount != 1 || a.Channel != nil ||
		b.Number != "7" || b.TitleCount != nil || len(b.Warnings) != 0 || b.NumberUsedBy == nil ||
		c.Number != "5" || !c.NumberInUse || b.NumberInUse || len(c.Warnings) != 0 || len(c.NumberUsedBy) != 1 || c.NumberUsedBy[0].ID != "ch-1" ||
		d.Number != "" {
		t.Fatalf("dry run items = %s", rec.Body.String())
	}
	rec = post(`{"dry_run":true,"start_number":40,` + items + `}`)
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusOK || got.Items[0].Number != "40" || got.Items[1].Number != "41" || got.Items[2].Number != "5" {
		t.Fatalf("a dry run from 40 = %d %s", rec.Code, rec.Body.String())
	}
	for _, start := range []string{"0", "null", "1000001"} {
		if rec = post(`{"dry_run":true,"start_number":` + start + `,` + items + `}`); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("start_number %s = %d %s", start, rec.Code, rec.Body.String())
		}
	}
	if len(lineup.writes) != 0 {
		t.Fatalf("a dry run stored %q", lineup.writes)
	}
}

// TestAdminTVBulkCreateWrites pins the bulk creation's write: it answers the
// channels created, and a draft that is refused names its item.
func TestAdminTVBulkCreateWrites(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)
	post := func(body string) *httptest.ResponseRecorder {
		return do(t, h, http.MethodPost, adminTV+"/channels/bulk-create", body, actingRequestAdmin)
	}
	items := `"items":[{"name":"A","schedule_rule":{"sources":{"series_ids":["series-9"]},"ordering":"shuffle"}},` +
		`{"name":"B"},{"name":"C","number":"5"},{"name":"D","auto_number":false}]`
	rec := post(`{` + items + `}`)
	var got AdminTVChannelBulkCreateResult
	decodeBody(t, rec.Body, &got)
	if rec.Code != http.StatusOK || got.DryRun || len(got.Items) != 4 || got.Items[0].Channel == nil || got.Items[0].Channel.Number != "6" ||
		got.Items[0].Channel.ScheduleRule == nil || got.Items[0].TitleCount != nil || got.Items[3].Channel.Name != "D" {
		t.Fatalf("bulk create = %d %s", rec.Code, rec.Body.String())
	}
	if len(lineup.writes) != 4 {
		t.Fatalf("a bulk create stored %q, want four channels", lineup.writes)
	}

	rec = post(`{"items":[{"name":"ok"},{"name":"bad","schedule_rule":{"filter":{"media_scope":"movie"},"ordering":"shuffle"}}]}`)
	var problem Problem
	decodeBody(t, rec.Body, &problem)
	if rec.Code != http.StatusUnprocessableEntity || len(problem.Errors) == 0 || problem.Errors[0].Location != "body.items[1].schedule_rule.sources" {
		t.Fatalf("a refused draft = %d %s; want 422 at body.items[1].schedule_rule.sources", rec.Code, rec.Body.String())
	}
	if rec := post(`{"items":[]}`); rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("no drafts: %d, want 422", rec.Code)
	}
	// A refusal inside a draft's rule names the draft, and a null dry_run
	// is refused, not read as a write.
	stored := len(lineup.writes)
	for name, tc := range map[string]struct{ body, location string }{
		"library id in a draft's rule": {`{"items":[{"name":"ok"},{"name":"bad","schedule_rule":{"filter":{"library_ids":["0"]},"ordering":"shuffle"}}]}`, "body.items[1].schedule_rule.filter.library_ids[0]"},
		"null dry_run":                 {`{"dry_run":null,"items":[{"name":"A"}]}`, "body.dry_run"},
		"null number in a draft":       {`{"items":[{"name":"ok"},{"name":"bad","number":null}]}`, "body.items[1].number"},
	} {
		rec := post(tc.body)
		var problem Problem
		decodeBody(t, rec.Body, &problem)
		if rec.Code != http.StatusUnprocessableEntity || len(problem.Errors) == 0 || problem.Errors[0].Location != tc.location {
			t.Errorf("%s: %d %s; want 422 at %s", name, rec.Code, rec.Body.String(), tc.location)
		}
	}
	if len(lineup.writes) != stored {
		t.Errorf("a refused bulk request stored %q", lineup.writes[stored:])
	}
}

// TestAdminTVChannelPlacesRoutes pins the reads and writes that place a
// channel: the next free number and who holds one, a channel's collections
// set from the channel, and a collection's profiles from the collection.
func TestAdminTVChannelPlacesRoutes(t *testing.T) {
	lineup := newFakeAdminTV()
	h := adminTVTestHandler(t, lineup)

	var numbers AdminTVChannelNumbers
	rec := do(t, h, http.MethodGet, adminTV+"/channel-numbers?number=5", "", actingRequestAdmin)
	decodeBody(t, rec.Body, &numbers)
	if rec.Code != http.StatusOK || numbers.NextNumber != "6" || numbers.Number != "5" || len(numbers.UsedBy) != 1 || numbers.UsedBy[0].Name != "One" {
		t.Fatalf("channel numbers = %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, h, http.MethodGet, adminTV+"/channel-numbers", "", actingRequestAdmin)
	numbers = AdminTVChannelNumbers{}
	decodeBody(t, rec.Body, &numbers)
	if rec.Code != http.StatusOK || numbers.UsedBy == nil || len(numbers.UsedBy) != 0 || numbers.Number != "" {
		t.Fatalf("channel numbers with none asked = %d %s", rec.Code, rec.Body.String())
	}

	rec = do(t, h, http.MethodPut, adminTV+"/channels/ch-2/collections", `{"collection_ids":["col-1"]}`, actingRequestAdmin)
	var channel AdminTVChannel
	decodeBody(t, rec.Body, &channel)
	if rec.Code != http.StatusOK || !slices.Equal(channel.CollectionIDs, []ID{"col-1"}) || rec.Header().Get("ETag") != channel.ETag {
		t.Fatalf("channel collections = %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, h, http.MethodPut, adminTV+"/channels/ch-2/collections", `{"collection_ids":["col-none"]}`, actingRequestAdmin)
	if rec.Code != http.StatusUnprocessableEntity {
		t.Errorf("an unknown collection: %d %s; want 422", rec.Code, rec.Body.String())
	}
	requireProblem(t, do(t, h, http.MethodPut, adminTV+"/channels/ch-none/collections", `{"collection_ids":[]}`, actingRequestAdmin), TypeNotFound)

	rec = do(t, h, http.MethodPut, adminTV+"/collections/col-1/profiles", `{"profiles":[{"user_id":"7","profile_id":"p-child"}]}`, actingRequestAdmin)
	var profiles AdminTVCollectionProfiles
	decodeBody(t, rec.Body, &profiles)
	if rec.Code != http.StatusOK || profiles.CollectionID != "col-1" || len(profiles.Profiles) != 1 ||
		profiles.Profiles[0].UserID != "7" || profiles.Profiles[0].UserName != "sam" || !profiles.Profiles[0].IsChild {
		t.Fatalf("collection profiles = %d %s", rec.Code, rec.Body.String())
	}
	rec = do(t, h, http.MethodGet, adminTV+"/collections/col-1/profiles", "", actingRequestAdmin)
	profiles = AdminTVCollectionProfiles{}
	decodeBody(t, rec.Body, &profiles)
	if rec.Code != http.StatusOK || len(profiles.Profiles) != 1 || profiles.Profiles[0].ProfileName != "p-child" {
		t.Fatalf("collection profiles read = %d %s", rec.Code, rec.Body.String())
	}
	for name, body := range map[string]string{
		"an account id that is not a number": `{"profiles":[{"user_id":"sam","profile_id":"p-child"}]}`,
		"a profile that does not exist":      `{"profiles":[{"user_id":"7","profile_id":"p-none"}]}`,
	} {
		if rec := do(t, h, http.MethodPut, adminTV+"/collections/col-1/profiles", body, actingRequestAdmin); rec.Code != http.StatusUnprocessableEntity {
			t.Errorf("%s: %d %s; want 422", name, rec.Code, rec.Body.String())
		}
	}
	requireProblem(t, do(t, h, http.MethodGet, adminTV+"/collections/col-none/profiles", "", actingRequestAdmin), TypeNotFound)
	if want := []string{"replace collections ch-2 col-1", "grant col-1 to 1 profiles by 2"}; !slices.Equal(lineup.writes, want) {
		t.Fatalf("the service stored %q, want %q", lineup.writes, want)
	}
}
