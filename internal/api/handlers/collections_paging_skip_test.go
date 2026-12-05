package handlers

import (
	"cmp"
	"fmt"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// TestPageShownMembersBoundsSkippedMembers: a request skips a bounded number
// of members the viewer can't open, then continues at a position without
// naming one of them; pages still reach every shown member, and only the
// shown members' catalog items come back. When every member it read shares
// one position, that continuation would not move forward, so it keeps reading.
func TestPageShownMembersBoundsSkippedMembers(t *testing.T) {
	hidden := 2*maxSkippedWindows*skippedMembersWindow + 7
	for _, tc := range []struct {
		name         string
		hiddenAt     func(i int) int
		wantRequests int
		bounded      bool
	}{
		{"distinct positions", func(i int) int { return 1 + i }, 4, true},
		{"one shared position", func(int) int { return 1 }, 2, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			members := []userstore.CollectionItem{{MediaItemID: "shown-a", Position: 0}}
			for i := range hidden {
				members = append(members, userstore.CollectionItem{MediaItemID: fmt.Sprintf("hidden-%05d", i), Position: tc.hiddenAt(i)})
			}
			members = append(members, userstore.CollectionItem{MediaItemID: "shown-b", Position: hidden + 1})
			order := func(m userstore.CollectionItem, pos int, id string) int {
				return cmp.Or(cmp.Compare(m.Position, pos), cmp.Compare(m.MediaItemID, id))
			}
			reads := 0
			read := func(o userstore.CollectionItemsPageOptions) (userstore.CollectionItemsPage, error) {
				reads++
				start := 0
				if o.After != nil {
					start = slices.IndexFunc(members, func(m userstore.CollectionItem) bool { return order(m, o.After.Position, o.After.MediaItemID) > 0 })
				}
				end := min(start+o.Limit, len(members))
				return userstore.CollectionItemsPage{Items: slices.Clone(members[start:end]), Revision: 1, HasMore: end < len(members)}, nil
			}
			visible := func(ids []string) ([]*models.MediaItem, error) {
				var out []*models.MediaItem
				for _, id := range ids {
					if id == "shown-a" || id == "shown-b" {
						out = append(out, &models.MediaItem{ContentID: id})
					}
				}
				return out, nil
			}

			var got []string
			opts := userstore.CollectionItemsPageOptions{Limit: 1}
			for requests := 1; ; requests++ {
				reads = 0
				page, items, last, err := pageShownMembers(t.Context(), opts, read, visible)
				if err != nil {
					t.Fatal(err)
				}
				if tc.bounded && reads > 1+maxSkippedWindows {
					t.Fatalf("request %d read %d windows, want at most %d", requests, reads, 1+maxSkippedWindows)
				}
				for i, m := range page.Items {
					got = append(got, m.MediaItemID)
					if items[i].ContentID != m.MediaItemID {
						t.Fatalf("request %d answers catalog items %v for members %v", requests, items, page.Items)
					}
				}
				if len(items) != len(page.Items) {
					t.Fatalf("request %d answers %d catalog items for %d members", requests, len(items), len(page.Items))
				}
				if !page.HasMore {
					if requests != tc.wantRequests {
						t.Errorf("pages took %d requests, want %d", requests, tc.wantRequests)
					}
					break
				}
				if last == nil || (last.MediaItemID != "" && !slices.Contains(got, last.MediaItemID)) {
					t.Fatalf("request %d continues from %+v, which is neither a position alone nor a shown member", requests, last)
				}
				opts.After, opts.Revision = last, page.Revision
			}
			if !slices.Equal(got, []string{"shown-a", "shown-b"}) {
				t.Errorf("pages show %v, want [shown-a shown-b]", got)
			}
		})
	}
}
