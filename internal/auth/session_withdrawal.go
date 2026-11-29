package auth

import "context"

// SessionWithdrawer withdraws what a login session holds outside
// auth_sessions once the session has ended: the direct-connection entries it
// enrolled or renewed (directconn.Coordination.RevokeSession). It reports no
// error; an entry it cannot withdraw lapses at its lease end.
type SessionWithdrawer interface {
	RevokeSession(ctx context.Context, userID int, sessionID string)
}

// withdrawEndedSessions runs w for each login session of userID that a
// committed change ended. A nil w withdraws nothing.
func withdrawEndedSessions(ctx context.Context, w SessionWithdrawer, userID int, sessionIDs []string) {
	if w == nil {
		return
	}
	for _, id := range sessionIDs {
		w.RevokeSession(ctx, userID, id)
	}
}
