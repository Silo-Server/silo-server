package boxsets

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	evt "github.com/Silo-Server/silo-server/internal/events"
	"github.com/Silo-Server/silo-server/internal/notifications"
)

type fakeLibraries struct{ err error }

func (l fakeLibraries) BoxSetLibraries(context.Context) ([]catalog.BoxSetLibrary, error) {
	return []catalog.BoxSetLibrary{{ID: 7}}, l.err
}

// A sync reads every movie of the box set libraries, so new episodes elsewhere
// must not start one, while a change that may concern a box set library must.
func TestWatchStartsForBoxSetLibraries(t *testing.T) {
	for name, tc := range map[string]struct {
		libraries []int
		listErr   error
		want      int
	}{
		"another library":              {libraries: []int{3, 4}},
		"a box set library among them": {libraries: []int{3, 7, 7}, want: 1},
		"no library named":             {libraries: []int{0}, want: 1},
		"the libraries cannot be read": {libraries: []int{3}, listErr: errors.New("down"), want: 1},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				hub := evt.NewHub("node", nil)
				starts := 0
				go Watch(t.Context(), hub, fakeLibraries{tc.listErr}, func() { starts++ })
				synctest.Wait()
				for _, id := range tc.libraries {
					if err := hub.PublishJSON(t.Context(), evt.ChannelCatalog, string(notifications.TypeCatalogItemChanged),
						notifications.NewCatalogItemChange(id, "item", "matched"), evt.PublishOptions{}); err != nil {
						t.Fatal(err)
					}
				}
				time.Sleep(matchSettle + time.Second) //nolint:forbidigo // synctest runs this on its fake clock
				synctest.Wait()
				if starts != tc.want {
					t.Fatalf("started %d syncs, want %d", starts, tc.want)
				}
			})
		})
	}
}
