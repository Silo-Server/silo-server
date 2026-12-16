package auth

import (
	"context"
	"log/slog"
	"time"
)

// SessionWithdrawer withdraws what a login session holds outside
// auth_sessions once the session has ended: the direct-connection entries it
// enrolled or renewed (directconn.Coordination.RevokeSessions). It reports no
// error; an entry it cannot withdraw lapses at its lease end.
type SessionWithdrawer interface {
	// RevokeSessions withdraws several of the account's sessions from one
	// read of the account's entries, and stops when ctx ends. Unlike a
	// RevokeSession per session it carries on past an entry that keeps
	// changing (directconn.Coordination.RevokeSessions).
	RevokeSessions(ctx context.Context, userID int, sessionIDs []string)
}

// RunSessionCleanup runs an optional hook after session revocation commits.
// A disconnect must not prevent cleanup or notification of other replicas.
// Hooks log their own failures since revocation can no longer roll back.
func RunSessionCleanup(ctx context.Context, userID int, run func(context.Context, int)) {
	if run == nil {
		return
	}
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
	defer cancel()
	run(cleanup, userID)
	if err := cleanup.Err(); err != nil {
		slog.WarnContext(ctx, "session cleanup exceeded its deadline", "component", "auth", "user_id", userID, "error", err)
	}
}

func withdrawEndedSessions(ctx context.Context, w SessionWithdrawer, userID int, sessionIDs []string) {
	if w == nil || len(sessionIDs) == 0 {
		return
	}
	RunSessionCleanup(ctx, userID, func(ctx context.Context, id int) {
		w.RevokeSessions(ctx, id, sessionIDs)
	})
}

// EndedSession is a login session a committed change ended, named by its
// account and id: what a withdrawal needs for a change that ends sessions on
// more than one account (the app key switch-off's sweep).
type EndedSession struct {
	UserID    int
	SessionID string
}

// WithdrawSessions withdraws what the sessions in ended held, once the change
// that ended them has committed: one w.RevokeSessions per account, in the
// order the accounts first appear. It stops when ctx ends, so the caller's
// deadline bounds the whole withdrawal however many accounts it spans; an
// account it does not reach keeps its entries until their lease ends, as
// after any failed withdrawal. A nil w withdraws nothing.
func WithdrawSessions(ctx context.Context, w SessionWithdrawer, ended []EndedSession) {
	if w == nil {
		return
	}
	var accounts []int
	byAccount := map[int][]string{}
	for _, session := range ended {
		if _, seen := byAccount[session.UserID]; !seen {
			accounts = append(accounts, session.UserID)
		}
		byAccount[session.UserID] = append(byAccount[session.UserID], session.SessionID)
	}
	for i, userID := range accounts {
		if ctx.Err() != nil {
			slog.WarnContext(ctx, "withdrawing ended sessions ran out of time; the rest lapse at their lease end",
				"component", "auth", "accounts_left", len(accounts)-i)
			return
		}
		w.RevokeSessions(ctx, userID, byAccount[userID])
	}
}
