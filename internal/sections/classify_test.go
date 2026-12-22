package sections

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// slowAccounts is a user list that takes its time.
type slowAccounts struct {
	takes  time.Duration
	listed bool
}

func (a *slowAccounts) List(ctx context.Context) ([]*models.User, error) {
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(a.takes):
	}
	a.listed = true
	return nil, nil
}

// The server waits for the comparison of older overrides, but only so long; the
// comparison then finishes in the background.
func TestClassifyBeforeServingWaitsUpToItsLimit(t *testing.T) {
	for name, tc := range map[string]struct{ takes, waits time.Duration }{
		"done in time": {time.Second, time.Second},
		"slow":         {time.Minute, 10 * time.Second},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				accounts, start := &slowAccounts{takes: tc.takes}, time.Now()
				ClassifyBeforeServing(t.Context(), 10*time.Second, nil, accounts, nil)
				if waited := time.Since(start); waited != tc.waits {
					t.Errorf("waited %v, want %v", waited, tc.waits)
				}
				time.Sleep(2 * time.Minute) //nolint:forbidigo // synctest fake clock: sleeping advances time; nothing waits on the real clock.
				synctest.Wait()
				if !accounts.listed {
					t.Error("the comparison did not finish")
				}
			})
		})
	}
}
