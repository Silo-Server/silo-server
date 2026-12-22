package auth

import (
	"context"
	"reflect"
	"testing"
)

// recordedWithdrawal is one RevokeSessions call.
type recordedWithdrawal struct {
	userID     int
	sessionIDs []string
}

// withdrawalRecorder records RevokeSessions calls and runs onCall after each.
type withdrawalRecorder struct {
	calls   []recordedWithdrawal
	bounded bool
	onCall  func()
}

func (r *withdrawalRecorder) RevokeSessions(ctx context.Context, userID int, sessionIDs []string) {
	_, deadline := ctx.Deadline()
	r.bounded = deadline && ctx.Err() == nil
	r.calls = append(r.calls, recordedWithdrawal{userID, sessionIDs})
	if r.onCall != nil {
		r.onCall()
	}
}

// The app key switch-off's withdrawal spans every account. It makes one call
// per account, with all of that account's sessions, so the coordination
// store is read once per account, not once per session; and once its
// deadline has passed it starts no further call, so a store that hangs costs
// the caller's one budget rather than a cleanup timeout per account.
func TestWithdrawSessionsGroupsByAccountAndStopsAtItsDeadline(t *testing.T) {
	ended := []EndedSession{{1, "a"}, {2, "b"}, {1, "c"}, {3, "d"}}
	rows := []struct {
		name string
		// endAfter ends the context after that many calls; 0 never does.
		endAfter int
		want     []recordedWithdrawal
	}{
		{name: "one call per account", want: []recordedWithdrawal{{1, []string{"a", "c"}}, {2, []string{"b"}}, {3, []string{"d"}}}},
		{name: "the deadline passes during the first call", endAfter: 1, want: []recordedWithdrawal{{1, []string{"a", "c"}}}},
	}
	for _, row := range rows {
		t.Run(row.name, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			w := &withdrawalRecorder{}
			w.onCall = func() {
				if len(w.calls) == row.endAfter {
					cancel()
				}
			}
			WithdrawSessions(ctx, w, ended)
			if !reflect.DeepEqual(w.calls, row.want) {
				t.Fatalf("calls = %v, want %v", w.calls, row.want)
			}
		})
	}
}

func TestWithdrawEndedSessionsBatchesAfterDisconnect(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	w := &withdrawalRecorder{}
	withdrawEndedSessions(ctx, w, 7, []string{"a", "b"})
	if !w.bounded || !reflect.DeepEqual(w.calls, []recordedWithdrawal{{7, []string{"a", "b"}}}) {
		t.Fatalf("expected one live bounded withdrawal, got %+v", w)
	}
}
