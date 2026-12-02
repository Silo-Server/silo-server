package recommendations

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// A refresh that fails, by error or by panic, leaves the expired base in
// service and is not retried until tasteSeedBaseRetry has passed.
func TestTasteSeedBaseKeepsStaleBaseWhenRefreshFails(t *testing.T) {
	for _, tc := range []struct {
		name string
		fail func()
	}{
		{"error", func() {}},
		{"panic", func() { panic("ranking failed") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var c tasteSeedBaseCache
				filter := catalog.AccessFilter{}
				c.store(tasteSeedBaseKey(filter), []string{"stale"}, time.Minute)
				time.Sleep(2 * time.Minute) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
				loads := 0
				load := func(context.Context) ([]string, error) {
					loads++
					tc.fail()
					return nil, errors.New("ranking failed")
				}
				for range 2 {
					got, err := c.get(t.Context(), filter, load)
					if err != nil || !slices.Equal(got, []string{"stale"}) {
						t.Fatalf("get = %v, %v; want the stale base", got, err)
					}
					synctest.Wait()
				}
				if loads != 1 {
					t.Fatalf("refresh read %d times within the retry window, want 1", loads)
				}
				time.Sleep(tasteSeedBaseRetry + time.Second) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
				if _, err := c.get(t.Context(), filter, load); err != nil {
					t.Fatalf("get after the retry window: %v", err)
				}
				synctest.Wait()
				if loads != 2 {
					t.Fatalf("refresh read %d times after the retry window, want 2", loads)
				}
			})
		})
	}
}
