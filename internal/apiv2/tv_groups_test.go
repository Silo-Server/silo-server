package apiv2

import (
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestTVGroupsAndTheGroupFilter pins the group route and the channel list's
// group filter: each group with its count, paged with a cursor tied to the
// lineup; a channel carries its group; the filter keeps one group's
// channels and its cursor belongs to that group; and a name that is no group
// answers an empty list, not an error.
func TestTVGroupsAndTheGroupFilter(t *testing.T) {
	channels := numberedTVChannels(5)
	for i, group := range []string{"News", "Sports", "News", "", "Kids"} {
		channels[i].SourceID, channels[i].Group = "list", group
	}
	viewer := &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC"}
	h := tvTestHandler(t, viewer)
	readGroups := func(query string) (TVGroupList, *httptest.ResponseRecorder) {
		rec := do(t, h, http.MethodGet, Prefix+"/tv/groups"+query, "", tvTestViewer)
		var page TVGroupList
		if rec.Code == http.StatusOK {
			decodeBody(t, rec.Body, &page)
		}
		return page, rec
	}
	first, rec := readGroups("?limit=2")
	if rec.Code != http.StatusOK || first.LineupRevision != "r1" || first.Page == nil || !first.Page.HasMore {
		t.Fatalf("first page of groups: %d %s", rec.Code, rec.Body.String())
	}
	if want := []TVGroup{{Name: "News", ChannelCount: 2}, {Name: "Sports", ChannelCount: 1}}; !slices.Equal(first.Items, want) {
		t.Errorf("first page %v, want %v", first.Items, want)
	}
	second, rec := readGroups("?limit=2&cursor=" + first.Page.NextCursor)
	if rec.Code != http.StatusOK || len(second.Items) != 1 || second.Items[0].Name != "Kids" || second.Page.HasMore {
		t.Fatalf("second page of groups: %d %s", rec.Code, rec.Body.String())
	}
	viewer.revision = "r2"
	_, rec = readGroups("?limit=2&cursor=" + first.Page.NextCursor)
	requireProblem(t, rec, TypeInvalidCursor)
	viewer.revision = "r1"

	readChannels := func(query string) (TVChannelList, *httptest.ResponseRecorder) {
		rec := do(t, h, http.MethodGet, Prefix+"/tv/channels"+query, "", tvTestViewer)
		var page TVChannelList
		if rec.Code == http.StatusOK {
			decodeBody(t, rec.Body, &page)
		}
		return page, rec
	}
	all, _ := readChannels("")
	if all.Items[0].Group != "News" || all.Items[3].Group != "" {
		t.Errorf("channels carry groups %q and %q, want News and none", all.Items[0].Group, all.Items[3].Group)
	}
	news, rec := readChannels("?group=News&limit=1")
	if rec.Code != http.StatusOK || len(news.Items) != 1 || news.Items[0].ID != "ch-000" || !news.Page.HasMore {
		t.Fatalf("group=News: %d %s", rec.Code, rec.Body.String())
	}
	rest, rec := readChannels("?group=News&limit=1&cursor=" + news.Page.NextCursor)
	if rec.Code != http.StatusOK || len(rest.Items) != 1 || rest.Items[0].ID != "ch-002" {
		t.Fatalf("group=News, second page: %d %s", rec.Code, rec.Body.String())
	}
	_, rec = readChannels("?group=Sports&limit=1&cursor=" + news.Page.NextCursor)
	requireProblem(t, rec, TypeInvalidCursor)
	_, rec = readChannels("?limit=1&cursor=" + news.Page.NextCursor)
	requireProblem(t, rec, TypeInvalidCursor)
	// The kind of program on now is part of what a cursor continues.
	_, rec = readChannels("?group=News&program_kind=movie&limit=1&cursor=" + news.Page.NextCursor)
	requireProblem(t, rec, TypeInvalidCursor)
	_, rec = readChannels("?program_kind=opera")
	requireProblem(t, rec, TypeValidationFailed)
	none, rec := readChannels("?group=Weather")
	if rec.Code != http.StatusOK || len(none.Items) != 0 {
		t.Fatalf("a name that is no group: %d %s", rec.Code, rec.Body.String())
	}
	_, rec = readChannels("?group=" + strings.Repeat("x", 1025))
	requireProblem(t, rec, TypeValidationFailed)
}

// tvGroupFixtureCases are the group list and a channel list kept to one
// group. They come last among the fixture cases, so they renumber no other
// case's request id.
func tvGroupFixtureCases(viewer map[string]string) []fixtureCase {
	channels := numberedTVChannels(4)
	for i, group := range []string{"News", "Sports", "News", ""} {
		channels[i].SourceID, channels[i].Group = "list", group
	}
	channels[1].Name, channels[2].Favorite = "Match Day", true
	read := func(name, operationID, path, body, scenario string) fixtureCase {
		return fixtureCase{name: name, operationID: operationID, method: http.MethodGet, path: Prefix + path, headers: viewer,
			status: http.StatusOK, schema: "#/components/schemas/" + body, assertHeaders: []string{"Content-Type"}, scenario: scenario,
			deps: func(_ *testing.T, deps *Dependencies) {
				settings := tv.DefaultSettings()
				settings.Enabled = true
				deps.TV = fakeTV{settings: settings}
				deps.TVViewer = &fakeTVViewer{revision: "5a1e9c3b7d2f4a6e8b0c1d2e3f405162", channels: channels, timezone: "UTC"}
				deps.Now = func() time.Time { return time.Date(2026, 1, 2, 18, 4, 5, 0, time.UTC) }
			}}
	}
	return []fixtureCase{
		read("tv_groups_list", opListTVGroups, "/tv/groups", "TVGroupList",
			"The groups of the acting profile's live channels, each with how many of its listed channels are in it. A channel in no group is in none."),
		read("tv_channels_group", opListTVChannels, "/tv/channels?group=News", "TVChannelList",
			"The channel list kept to one group, in lineup order; each channel names its group."),
	}
}

// groupedTVViewer is a viewer whose channels alternate between two groups,
// one named with the characters a query string escapes.
func groupedTVViewer(n int) *fakeTVViewer {
	channels := numberedTVChannels(n)
	for i := range channels {
		channels[i].SourceID, channels[i].Group = "list", "News"
		if i%2 == 1 {
			channels[i].Group = "Sport & Film +1 100% / #1 \u00e9\U0001F3C6"
		}
	}
	return &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC"}
}

// TestTVGuideAndOnNowKeepOneGroup pins the group filter on the guide and On
// Now: rows of the group's channels alone, and a name read back from
// listTVGroups, escaped into the query, matching as it is.
func TestTVGuideAndOnNowKeepOneGroup(t *testing.T) {
	h := tvTestHandler(t, groupedTVViewer(6))
	var groups TVGroupList
	decodeBody(t, do(t, h, http.MethodGet, Prefix+"/tv/groups", "", tvTestViewer).Body, &groups)
	if len(groups.Items) != 2 {
		t.Fatalf("groups %v", groups.Items)
	}
	for _, group := range groups.Items {
		want := []ID{"ch-000", "ch-002", "ch-004"}
		if group.Name != "News" {
			want = []ID{"ch-001", "ch-003", "ch-005"}
		}
		rec := do(t, h, http.MethodGet, tvGuideQuery(url.Values{"group": {group.Name}}), "", tvTestViewer)
		var guide TVGuide
		decodeBody(t, rec.Body, &guide)
		var rows []ID
		for _, row := range guide.Items {
			rows = append(rows, row.Channel.ID)
		}
		if rec.Code != http.StatusOK || !slices.Equal(rows, want) {
			t.Errorf("guide of %q: %d, rows %v, want %v", group.Name, rec.Code, rows, want)
		}
		onNow := readTVOnNow(t, h, url.Values{"group": {group.Name}}.Encode())
		var items []ID
		for _, item := range onNow.Items {
			items = append(items, item.Channel.ID)
		}
		if !slices.Equal(items, want) {
			t.Errorf("On Now of %q: %v, want %v", group.Name, items, want)
		}
		channels := do(t, h, http.MethodGet, Prefix+"/tv/channels?"+url.Values{"group": {group.Name}}.Encode(), "", tvTestViewer)
		var list TVChannelList
		decodeBody(t, channels.Body, &list)
		if len(list.Items) != 3 || list.Items[0].ID != want[0] {
			t.Errorf("channel list of %q: %v", group.Name, list.Items)
		}
	}
}

// TestTVGroupCursorsBelongToTheirQuery pins that a cursor belongs to the
// query it was cut for, however the group's text is made: a group whose
// text carries another parameter's encoding cannot pass for that parameter,
// a group sent with other spacing is the same group, and On Now's cursor
// belongs to its group as the guide's does.
func TestTVGroupCursorsBelongToTheirQuery(t *testing.T) {
	h := tvTestHandler(t, groupedTVViewer(6))
	first := func(path string) string {
		t.Helper()
		rec := do(t, h, http.MethodGet, path, "", tvTestViewer)
		var page struct {
			Page *PageInfo `json:"page"`
		}
		decodeBody(t, rec.Body, &page)
		if rec.Code != http.StatusOK || page.Page == nil || page.Page.NextCursor == "" {
			t.Fatalf("%s: %d, no cursor: %s", path, rec.Code, rec.Body.String())
		}
		return page.Page.NextCursor
	}
	guide := first(tvGuideQuery(url.Values{"group": {"News"}, "include": {"summary"}, "limit": {"1"}}))
	forged := tvGuideQuery(url.Values{"group": {"News\x00include=summary&image_size="}, "limit": {"1"}, "cursor": {guide}})
	requireProblem(t, do(t, h, http.MethodGet, forged, "", tvTestViewer), TypeInvalidCursor)

	onNow := first(Prefix + "/tv/on-now?" + url.Values{"group": {"News"}, "upcoming": {"3"}, "limit": {"1"}}.Encode())
	for name, query := range map[string]url.Values{
		"a group that spells the upcoming parameter": {"group": {"News\x00upcoming=3"}},
		"another group": {"group": {"Sport & Film +1 100% / #1 \u00e9\U0001F3C6"}, "upcoming": {"3"}},
		"no group":      {"upcoming": {"3"}},
	} {
		t.Run(name, func(t *testing.T) {
			query.Set("limit", "1")
			query.Set("cursor", onNow)
			requireProblem(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?"+query.Encode(), "", tvTestViewer), TypeInvalidCursor)
		})
	}

	spaced := first(tvGuideQuery(url.Values{"group": {" News\t"}, "limit": {"1"}}))
	if rec := do(t, h, http.MethodGet, tvGuideQuery(url.Values{"group": {"News"}, "limit": {"1"}, "cursor": {spaced}}), "", tvTestViewer); rec.Code != http.StatusOK {
		t.Errorf("a cursor of \" News\\t\" sent with News: %d %s", rec.Code, rec.Body.String())
	}
}
