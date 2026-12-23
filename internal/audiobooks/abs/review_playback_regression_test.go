package abs

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"testing"
	"time"
)

// Client-supplied lastUpdate values far in the future or overflowing int64 must
// be clamped to <= now so clients cannot poison progress ordering.
func TestProgressLastUpdateFutureClampedAndOverflowSafe(t *testing.T) {
	now := time.Now()
	huge := 1e30
	future := float64(now.Add(365 * 24 * time.Hour).UnixMilli())
	for _, tc := range []struct {
		name string
		val  float64
	}{
		{"float overflow 1e30", huge},
		{"far future +1y", future},
	} {
		t.Run(tc.name, func(t *testing.T) {
			b := progressBody{LastUpdate: &tc.val}
			p := b.patch(ctxAuth{UserID: "1", ProfileID: "p1"}, "book-1")
			if p.LastUpdate.IsZero() {
				t.Fatalf("LastUpdate was zero for %s", tc.name)
			}
			if p.LastUpdate.After(time.Now().Add(2 * time.Second)) {
				t.Fatalf("LastUpdate = %v, exceeds now (future poisoning)", p.LastUpdate)
			}
			if p.LastUpdate.Before(now.Add(-2 * time.Second)) {
				t.Fatalf("LastUpdate = %v, underflowed/wrapped around", p.LastUpdate)
			}
		})
	}
}

// When ApplyProgress fails during offline sync, the response must report
// success:false so the client retries instead of dropping its offline session.
func TestLocalSyncFailureReturnsErrorResult(t *testing.T) {
	c := newABSRouterClient(t)
	c.h.deps.ProgressStore = &failingProgressStore{ProgressStore: c.progress, applyErr: errors.New("db down")}

	body := `{"sessions":[{"id":"off-1","libraryItemId":"book","currentTime":120,"timeListening":30}]}`
	respBody := c.expect(http.MethodPost, "/api/session/local-all", body, http.StatusOK, "")
	var out struct {
		Results []localSyncResult `json:"results"`
	}
	if err := json.Unmarshal([]byte(respBody), &out); err != nil {
		t.Fatal(err)
	}
	if len(out.Results) != 1 || out.Results[0].Success {
		t.Fatalf("local-all on ApplyProgress failure = %+v, want success:false", out.Results)
	}
}

type failingProgressStore struct {
	ProgressStore
	applyErr error
}

func (s *failingProgressStore) ApplyProgress(_ context.Context, _ ProgressPatch) (*ProgressRow, error) {
	return nil, s.applyErr
}
