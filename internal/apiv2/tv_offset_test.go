package apiv2

import (
	"net/http"
	"net/url"
	"slices"
	"testing"
)

// TestTVListsOpenAtAnOffset pins offset on the channel list, the guide and
// On Now: a first page at that place in the list the query names, cursors
// both ways from it, a search's ranked order, and an offset at or past the
// list's end an empty page that says where it was asked to open, how long
// the list is, and the cursor of the list's last page.
func TestTVListsOpenAtAnOffset(t *testing.T) {
	channels := numberedTVChannels(10)
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: channels, timezone: "UTC"})
	for _, route := range []string{"/tv/channels", "/tv/guide", "/tv/on-now"} {
		t.Run(route, func(t *testing.T) {
			read := tvListReader(h, route)
			page := read(t, url.Values{"offset": {"4"}, "limit": {"3"}})
			if !slices.Equal(page.IDs, []ID{"ch-004", "ch-005", "ch-006"}) || page.Position.Offset != 4 || page.Position.Total != 10 {
				t.Fatalf("offset 4: %v at %+v", page.IDs, page.Position)
			}
			if next := read(t, url.Values{"cursor": {page.Next}, "limit": {"3"}}); next.IDs[0] != "ch-007" {
				t.Errorf("the next page: %v", next.IDs)
			}
			if before := read(t, url.Values{"cursor": {page.Position.PreviousCursor}, "limit": {"3"}}); !slices.Equal(before.IDs, []ID{"ch-001", "ch-002", "ch-003"}) {
				t.Errorf("the page before: %v", before.IDs)
			}
			for _, offset := range []string{"10", "9000"} {
				past := read(t, url.Values{"offset": {offset}, "limit": {"3"}})
				if len(past.IDs) != 0 || past.Next != "" || past.Position.Total != 10 || past.Position.PreviousCursor == "" {
					t.Fatalf("offset %s: %v at %+v, next %q", offset, past.IDs, past.Position, past.Next)
				}
				if want := offset; want != "" && past.Position.Offset != map[string]int{"10": 10, "9000": 9000}[offset] {
					t.Errorf("offset %s answered offset %d", offset, past.Position.Offset)
				}
				last := read(t, url.Values{"cursor": {past.Position.PreviousCursor}, "limit": {"3"}})
				if !slices.Equal(last.IDs, []ID{"ch-007", "ch-008", "ch-009"}) || last.Next != "" {
					t.Errorf("the page before offset %s: %v, next %q; want the list's last", offset, last.IDs, last.Next)
				}
			}
		})
	}
}

// TestTVListOffsetsUnderTheGuideBudget pins a guide page opened at an offset
// whose rows the cell limit cuts: it says where it opened, and its next
// cursor goes on from the last row it holds, as any cut page's does.
func TestTVListOffsetsUnderTheGuideBudget(t *testing.T) {
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: numberedTVChannels(60), timezone: "UTC", cells: evenTVCells(200, "Clip")})
	read := tvListReader(h, "/tv/guide")
	page := read(t, url.Values{"offset": {"30"}, "limit": {"10"}})
	if len(page.IDs) == 0 || len(page.IDs) >= 10 || page.IDs[0] != "ch-030" || page.Position.Offset != 30 {
		t.Fatalf("offset 30 of dense rows: %v at %+v", page.IDs, page.Position)
	}
	next := read(t, url.Values{"cursor": {page.Next}, "limit": {"10"}})
	if want := ID(numberedTVChannels(60)[30+len(page.IDs)].ID); next.IDs[0] != want {
		t.Errorf("the next page starts at %s, want %s", next.IDs[0], want)
	}
}

// TestTVListOffsetRefusals pins the refusals of offset: with the route's own
// cursor (even at 0), around or from_number it names query.offset; below 0 or above its
// bound it is out of range; and the guide and On Now refuse it beside
// channel_id as the other list parameters.
func TestTVListOffsetRefusals(t *testing.T) {
	h := tvTestHandler(t, &fakeTVViewer{revision: "r1", channels: numberedTVChannels(6), timezone: "UTC"})
	path := func(route string, query url.Values) string {
		if route == "/tv/guide" {
			return tvGuideQuery(query)
		}
		return Prefix + route + "?" + query.Encode()
	}
	for _, route := range []string{"/tv/channels", "/tv/guide", "/tv/on-now"} {
		// The route's own cursor, so that only the offset beside it is refused.
		cursor := tvListReader(h, route)(t, url.Values{"limit": {"2"}}).Next
		if cursor == "" {
			t.Fatalf("%s: no next cursor", route)
		}
		for name, query := range map[string]url.Values{
			"with a cursor":      {"offset": {"2"}, "cursor": {cursor}},
			"at 0 with a cursor": {"offset": {"0"}, "cursor": {cursor}},
			"around a channel":   {"offset": {"2"}, "around": {"ch-001"}},
			"at a number":        {"offset": {"2"}, "from_number": {"3"}},
		} {
			t.Run(route+" "+name, func(t *testing.T) {
				rec := do(t, h, http.MethodGet, path(route, query), "", tvTestViewer)
				requireTVValidationError(t, rec, "query.offset", codeInvalid)
			})
		}
		for _, offset := range []string{"-1", "10000001"} {
			doc := requireProblem(t, do(t, h, http.MethodGet, path(route, url.Values{"offset": {offset}}), "", tvTestViewer), TypeValidationFailed)
			if len(doc.Errors) != 1 || doc.Errors[0].Location != "query.offset" {
				t.Errorf("%s offset %s: %+v", route, offset, doc.Errors)
			}
		}
	}
	for _, route := range []string{"/tv/guide", "/tv/on-now"} {
		requireTVValidationError(t, do(t, h, http.MethodGet, path(route, url.Values{"channel_id": {"ch-001"}, "offset": {"1"}}), "", tvTestViewer),
			locationQueryChannelID, codeInvalid)
	}
}
