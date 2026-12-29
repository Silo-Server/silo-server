package apiv2

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// A collection is counted on the list, and a linked one (following a
// source's group) is counted alone: its channels are read with
// collection_id. The list counts the channels in no shown collection.
func TestTVCollectionListCountsALinkedCollectionWithoutItsChannels(t *testing.T) {
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(5), timezone: "UTC", collections: []tv.VisibleCollection{
		{Collection: tv.Collection{ID: "col-own", Name: "Picks"}, ChannelIDs: []string{"ch-000", "ch-001"}},
		{Collection: tv.Collection{ID: "col-linked", Name: "News", Groups: []tv.CollectionGroup{{SourceID: "src-1", Group: "News"}}}, ChannelIDs: []string{"ch-001", "ch-002"}},
	}}
	rec := do(t, tvTestHandler(t, viewer), http.MethodGet, Prefix+"/tv/collections", "", tvTestViewer)
	var body struct {
		Items []struct {
			ID           string   `json:"id"`
			ChannelIDs   []string `json:"channel_ids"`
			ChannelCount int      `json:"channel_count"`
		} `json:"items"`
		UncollectedCount *int `json:"uncollected_count"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &body); rec.Code != http.StatusOK || err != nil {
		t.Fatalf("status %d, %v: %s", rec.Code, err, rec.Body.String())
	}
	own, linked := body.Items[0], body.Items[1]
	if !slices.Equal(own.ChannelIDs, []string{"ch-000", "ch-001"}) || own.ChannelCount != 2 {
		t.Errorf("a collection of its own: %+v, want its two channels and a count of 2", own)
	}
	if linked.ChannelIDs == nil || len(linked.ChannelIDs) != 0 || linked.ChannelCount != 2 {
		t.Errorf("a linked collection: %+v, want no channel ids (an empty list) and a count of 2", linked)
	}
	if body.UncollectedCount == nil || *body.UncollectedCount != 2 {
		t.Errorf("uncollected_count = %v, want 2 (ch-003, ch-004)", body.UncollectedCount)
	}
	// The collections and their count come from one read of the lineup.
	if viewer.lineupReads != 1 {
		t.Errorf("the list read the lineup %d times, want once", viewer.lineupReads)
	}
}

// A linked collection's answer holds no room for the channel ids it leaves out.
func TestALinkedCollectionKeepsNoRoomForItsChannels(t *testing.T) {
	ids := make([]string, 50_000)
	for i := range ids {
		ids[i] = fmt.Sprintf("ch-%05d", i)
	}
	got := tvCollectionOf(tv.VisibleCollection{Collection: tv.Collection{ID: "c1", Name: "Linked", Groups: []tv.CollectionGroup{{SourceID: "src-1", Group: "Sports"}}}, ChannelIDs: ids})
	if len(got.ChannelIDs) != 0 || cap(got.ChannelIDs) != 0 || got.ChannelCount != 50_000 {
		t.Errorf("len %d, cap %d, count %d; want no ids, no room, and a count of 50000", len(got.ChannelIDs), cap(got.ChannelIDs), got.ChannelCount)
	}
}

// On Now's uncollected filter reaches the projection and its cursors, and is
// refused with a collection or a channel.
func TestTVOnNowUncollected(t *testing.T) {
	viewer := &fakeTVViewer{revision: "r1", channels: numberedTVChannels(3), timezone: "UTC"}
	h := tvTestHandler(t, viewer)
	if rec := do(t, h, http.MethodGet, Prefix+"/tv/on-now?uncollected=true", "", tvTestViewer); rec.Code != http.StatusOK {
		t.Fatalf("status %d: %s", rec.Code, rec.Body.String())
	}
	if last := viewer.onNowQueries[len(viewer.onNowQueries)-1]; !last.Uncollected {
		t.Errorf("the projection was asked %+v, want uncollected", last.ChannelQuery)
	}
	requireTVValidationError(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?uncollected=true&collection_id=col-1", "", tvTestViewer), "query.uncollected", codeInvalid)
	requireTVValidationError(t, do(t, h, http.MethodGet, Prefix+"/tv/on-now?uncollected=true&channel_id=ch-000", "", tvTestViewer), locationQueryChannelID, codeInvalid)
}
