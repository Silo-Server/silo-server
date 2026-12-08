package handlers

import (
	"cmp"
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// memberStore is an in-memory collection read the way the stores read one:
// in (position, member id) order, after a position, limit+1 to tell HasMore.
// Members whose id starts with "shown" are the ones the viewer may open.
type memberStore struct {
	members     []userstore.CollectionItem
	read, looks int // members read and catalog lookups since the last reset
}

func (s *memberStore) page(o userstore.CollectionItemsPageOptions) (userstore.CollectionItemsPage, error) {
	start := 0
	if o.After != nil {
		start = slices.IndexFunc(s.members, func(m userstore.CollectionItem) bool {
			return cmp.Or(cmp.Compare(m.Position, o.After.Position), cmp.Compare(m.MediaItemID, o.After.MediaItemID)) > 0
		})
		if start < 0 {
			start = len(s.members)
		}
	}
	end := min(start+o.Limit, len(s.members))
	s.read += end - start
	return userstore.CollectionItemsPage{Items: slices.Clone(s.members[start:end]), Revision: 1, HasMore: end < len(s.members)}, nil
}

func (s *memberStore) visible(ids []string) ([]*models.MediaItem, error) {
	s.looks += len(ids)
	var out []*models.MediaItem
	for _, id := range ids {
		if strings.HasPrefix(id, "shown") {
			out = append(out, &models.MediaItem{ContentID: id})
		}
	}
	return out, nil
}

// walk pages s with page size limit to the end, failing a request that reads
// more than maxRead members, and answers the shown ids in page order.
func (s *memberStore) walk(t *testing.T, limit, maxRead int) []string {
	t.Helper()
	var got []string
	opts := userstore.CollectionItemsPageOptions{Limit: limit}
	for request := 1; request <= len(s.members)+1; request++ {
		s.read = 0
		page, items, last, err := pageShownMembers(t.Context(), opts, s.page, s.visible)
		if err != nil {
			t.Fatal(err)
		}
		if s.read > maxRead {
			t.Fatalf("request %d read %d members, want at most %d", request, s.read, maxRead)
		}
		if len(items) != len(page.Items) {
			t.Fatalf("request %d answers %d catalog items for %d members", request, len(items), len(page.Items))
		}
		for i, m := range page.Items {
			if items[i].ContentID != m.MediaItemID {
				t.Fatalf("request %d answers catalog items %v for members %v", request, items, page.Items)
			}
			got = append(got, m.MediaItemID)
		}
		if !page.HasMore {
			return got
		}
		if last == nil || (len(page.Items) > 0 && last.MediaItemID != page.Items[len(page.Items)-1].MediaItemID) {
			t.Fatalf("request %d answering %v continues from %+v, want its last shown member", request, page.Items, last)
		}
		opts.After, opts.Revision = last, page.Revision
	}
	t.Fatal("pages never end")
	return nil
}

// TestPageShownMembersBoundsSkippedMembers: a request reads past a bounded
// number of members the viewer can't open, then answers an empty page that
// continues after the last member it read, even when they all share one
// position (the web client adds titles at position 0); pages still reach
// every shown member, and only the shown members' catalog items come back.
func TestPageShownMembersBoundsSkippedMembers(t *testing.T) {
	hidden := 2*maxSkippedMembers + 7
	for name, position := range map[string]func(i int) int{
		"distinct positions":  func(i int) int { return 1 + i },
		"one shared position": func(int) int { return 1 },
	} {
		t.Run(name, func(t *testing.T) {
			s := &memberStore{members: []userstore.CollectionItem{{MediaItemID: "shown-a", Position: 0}}}
			for i := range hidden {
				s.members = append(s.members, userstore.CollectionItem{MediaItemID: fmt.Sprintf("hidden-%05d", i), Position: position(i)})
			}
			s.members = append(s.members, userstore.CollectionItem{MediaItemID: "shown-b", Position: hidden + 1})
			if got := s.walk(t, 1, maxSkippedMembers+maxMembersWindow); !slices.Equal(got, []string{"shown-a", "shown-b"}) {
				t.Errorf("pages show %v, want [shown-a shown-b]", got)
			}
		})
	}
}

// TestPageShownMembersLookAheadFollowsTheGap: past a short run of members
// the viewer can't open, a small page looks up about as many titles as the
// run is long, not a full window it would then discard.
func TestPageShownMembersLookAheadFollowsTheGap(t *testing.T) {
	s := &memberStore{members: []userstore.CollectionItem{{MediaItemID: "hidden-0", Position: 0}}}
	for i := range 2 * maxMembersWindow {
		s.members = append(s.members, userstore.CollectionItem{MediaItemID: fmt.Sprintf("shown-%04d", i), Position: 1 + i})
	}
	page, _, _, err := pageShownMembers(t.Context(), userstore.CollectionItemsPageOptions{Limit: 1}, s.page, s.visible)
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Items) != 1 || page.Items[0].MediaItemID != "shown-0000" {
		t.Fatalf("first page %v, want [shown-0000]", page.Items)
	}
	if s.looks > 3 {
		t.Errorf("first page looked up %d titles, want at most 3 (the hidden one, then a window of two)", s.looks)
	}
}
