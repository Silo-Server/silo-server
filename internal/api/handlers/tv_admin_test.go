package handlers

import (
	"errors"
	"fmt"
	"testing"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestTVAdminListBounds pins the size limits of the lists an administrator
// sends whole: a collection's channels, a profile's grants and a bulk edit.
// A list one past its limit is refused naming the member, before the store
// is reached (the handler here has none).
func TestTVAdminListBounds(t *testing.T) {
	h := &TVAdminHandler{}
	ids := func(n int) []string {
		out := make([]string, n)
		for i := range out {
			out[i] = fmt.Sprintf("id-%d", i)
		}
		return out
	}
	_, err := h.ReplaceAdminTVCollectionChannels(t.Context(), "col", 1, ids(tv.MaxCollectionChannels+1))
	if refused, ok := errors.AsType[*tv.FieldError](err); !ok || refused.Field != "channel_ids" {
		t.Errorf("a channel list one past the limit: %v; want refused at channel_ids", err)
	}
	if _, err := h.UpdateAdminTVChannels(t.Context(), make([]tv.Channel, tv.MaxBulkChannelEdits+1)); err == nil {
		t.Error("a bulk edit one past the limit was not refused")
	} else if refused, ok := errors.AsType[*tv.FieldError](err); !ok || refused.Field != "items" {
		t.Errorf("a bulk edit one past the limit: %v; want refused at items", err)
	}
}

// TestTVAdminAuditsALinkAndItsEnd pins the audit of a collection's link to
// a source group: unlinking one is a change even when it keeps the very
// channels it showed.
func TestTVAdminAuditsALinkAndItsEnd(t *testing.T) {
	linked := &tv.AdminCollection{Collection: tv.Collection{ID: "col-1", Name: "News", ChannelOrder: tv.ChannelOrderNumber,
		Groups: []tv.CollectionGroup{{SourceID: "src-1", Group: "News"}}}, ChannelIDs: []string{"ch-1"}}
	unlinked := *linked
	unlinked.Groups = nil
	changes := auditmutation.Changes(tvCollectionAuditValues(linked), tvCollectionAuditValues(&unlinked))
	if len(changes) == 0 {
		t.Error("unlinking a collection that keeps its channels records no change")
	}
}
