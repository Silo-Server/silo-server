package auth

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/auditmutation"
)

// SecondFactorFreshness is how long a session's proved second step lets an
// enrolled account hand out access: administrator accounts, API keys, app
// keys, linked sign-ins, device approvals, app codes, and other accounts'
// credentials and email.
const SecondFactorFreshness = 10 * time.Minute

// FreshSecondFactorRequiredError refuses an action of an account with
// two-step sign-in whose session has not proved the second step within
// SecondFactorFreshness. SecondFactors.Verify proves it.
type FreshSecondFactorRequiredError struct{ Methods []SecondFactorMethod }

func (*FreshSecondFactorRequiredError) Error() string {
	return "this action needs a recent second sign-in step"
}

// ErrSecondFactorSessionRequired is ErrSessionNotAllowed for a caller that
// acts for an account with two-step sign-in and can never prove the second
// step: an API key, an Audiobookshelf sign-in, or an administrator acting as
// an account.
var ErrSecondFactorSessionRequired = fmt.Errorf("%w: the account uses two-step sign-in", ErrSessionNotAllowed)

// NeedsSecondFactor reports that RequireFreshSecondFactor refused, for a
// surface that cannot offer the step and only says so.
func NeedsSecondFactor(err error) bool {
	_, stale := errors.AsType[*FreshSecondFactorRequiredError](err)
	return stale || errors.Is(err, ErrSecondFactorSessionRequired)
}

type requestClaimsKey struct{}

// WithRequestClaims records who authenticated the request, for
// RequireFreshSecondFactor. Unlike WithClaims, which a caller passes to one
// operation on purpose, the authentication middleware sets it on every
// request.
func WithRequestClaims(ctx context.Context, claims *Claims) context.Context {
	return context.WithValue(ctx, requestClaimsKey{}, claims)
}

func requestClaims(ctx context.Context) *Claims {
	if claims := ClaimsFromContext(ctx); claims != nil {
		return claims
	}
	claims, _ := ctx.Value(requestClaimsKey{}).(*Claims)
	return claims
}

// RequireFreshSecondFactor is the rule for actions that hand out or change
// access. Its one exception is approving a nearby device
// (requireSecondFactorForNearby). An account without two-step sign-in passes. One with it
// passes only from its own login session, within SecondFactorFreshness of
// proving the second step there: *FreshSecondFactorRequiredError otherwise,
// or ErrSecondFactorSessionRequired for a caller that has no such session.
//
// The accounts judged are actorID (0: none given), the request's account and,
// while an administrator acts as an account, that administrator. A request
// whose claims are not in ctx is judged by actorID and the request's audit
// record, and has no session to prove the step in, so a path that forgets
// the claims refuses instead of passing.
//
// db is the transaction that makes the change. actorID's row is locked first
// (as a foreign key to it would), so turning two-step sign-in on is wholly
// before the check or after the change.
func RequireFreshSecondFactor(ctx context.Context, db pgx.Tx, actorID int) error {
	if _, err := db.Exec(ctx, `SELECT 1 FROM users WHERE id = $1 FOR KEY SHARE`, actorID); err != nil {
		return fmt.Errorf("locking the acting account: %w", err)
	}
	return requireFreshSecondFactor(ctx, db, actorID)
}

// requireFreshSecondFactor is RequireFreshSecondFactor for a caller that has
// locked the actor's account already.
func requireFreshSecondFactor(ctx context.Context, db rowQuerier, actorID int) error {
	return requireSessionStep(ctx, db, actorID, sessionStepIsFresh)
}

// requireSessionStep is requireFreshSecondFactor with proved deciding whether
// the step recorded in the caller's own session is enough.
func requireSessionStep(ctx context.Context, db rowQuerier, actorID int, proved func(context.Context, rowQuerier, *Claims) (bool, error)) error {
	claims := requestClaims(ctx)
	accounts := auditmutation.ActorIDs(ctx)
	if actorID > 0 {
		accounts = append(accounts, actorID)
	}
	if claims != nil {
		accounts = append(accounts, claims.UserID)
		if claims.ImpersonatorUserID != nil {
			accounts = append(accounts, *claims.ImpersonatorUserID)
		}
	}
	if len(accounts) == 0 {
		return nil
	}
	var enrolled bool
	if err := db.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM auth_second_factor_accounts WHERE user_id = ANY($1) AND enrolled)`,
		accounts).Scan(&enrolled); err != nil {
		return fmt.Errorf("reading whether the account uses two-step sign-in: %w", err)
	}
	if !enrolled {
		return nil
	}
	if !claims.IsOwnLoginSession() || (actorID > 0 && claims.UserID != actorID) {
		return ErrSecondFactorSessionRequired
	}
	enough, err := proved(ctx, db, claims)
	if err != nil || enough {
		return err
	}
	state, err := readSecondFactorState(ctx, db, claims.UserID)
	if err != nil {
		return err
	}
	return &FreshSecondFactorRequiredError{Methods: state.methods()}
}

// sessionStepIsFresh reports whether claims' own session proved the second step
// within SecondFactorFreshness. A session that has ended is ErrSessionRevoked.
func sessionStepIsFresh(ctx context.Context, db rowQuerier, claims *Claims) (bool, error) {
	return readSessionStep(ctx, db, `SELECT COALESCE(second_factor_at > clock_timestamp() - make_interval(secs => $3), false)
		FROM auth_sessions WHERE id = $1 AND user_id = $2 AND revoked_at IS NULL`,
		claims.SessionID, claims.UserID, SecondFactorFreshness.Seconds())
}

func readSessionStep(ctx context.Context, db rowQuerier, sql string, args ...any) (bool, error) {
	var enough bool
	err := db.QueryRow(ctx, sql, args...).Scan(&enough)
	if errors.Is(err, pgx.ErrNoRows) {
		return false, ErrSessionRevoked
	}
	if err != nil {
		return false, fmt.Errorf("reading the session's second step: %w", err)
	}
	return enough, nil
}

// requireSecondFactorForNearby is requireFreshSecondFactor for approving a
// device sign-in that the approver's app says it found on the local network.
// In a session the person opened themselves (ActionManageKeys) the claim
// replaces the age of the step: a code given at any time passes, and only if
// it was for the second factors the account has now. Any other session keeps
// the ordinary rule. The claim proves nothing and is never recorded as a step.
func requireSecondFactorForNearby(ctx context.Context, db rowQuerier, claims *Claims, origin SessionOrigin) error {
	if !origin.Allows(ActionManageKeys) {
		return requireFreshSecondFactor(ctx, db, claims.UserID)
	}
	return requireSessionStep(ctx, db, claims.UserID, sessionStepIsCurrent)
}

// sessionStepIsCurrent reports whether claims' own session proved a second
// step for the account's current second factors. A session that has ended is
// ErrSessionRevoked.
func sessionStepIsCurrent(ctx context.Context, db rowQuerier, claims *Claims) (bool, error) {
	return readSessionStep(ctx, db, `SELECT COALESCE(s.second_factor_at IS NOT NULL AND s.second_factor_generation = a.generation, false)
		FROM auth_sessions s LEFT JOIN auth_second_factor_accounts a ON a.user_id = s.user_id
		WHERE s.id = $1 AND s.user_id = $2 AND s.revoked_at IS NULL`, claims.SessionID, claims.UserID)
}

// CheckIdentityLinking refuses starting or finishing a linking flow for the
// account without a fresh second step (RequireFreshSecondFactor). It answers
// the generation of the account's second factors, read before the check: a
// flow carries it, and ends when it is no longer the account's
// (ErrLinkingFlowEnded).
func (s *Service) CheckIdentityLinking(ctx context.Context, userID int) (int64, error) {
	state, err := readSecondFactorState(ctx, s.sessions.pool, userID)
	if err != nil {
		return 0, err
	}
	return state.generation, requireFreshSecondFactor(ctx, s.sessions.pool, userID)
}

// SecondFactorVerification is a second step proved in a session.
type SecondFactorVerification struct {
	At         time.Time
	FreshUntil time.Time
}

// Verify proves the account's second step in the caller's own login session,
// for the actions RequireFreshSecondFactor guards. A wrong answer is counted
// against the account, as at sign-in.
func (f *SecondFactors) Verify(ctx context.Context, claims *Claims, answer SecondFactorAnswer) (SecondFactorVerification, error) {
	var out SecondFactorVerification
	if !claims.IsOwnLoginSession() {
		return out, NotOwnSessionError(claims)
	}
	normalized, shaped := answer.normalize()
	var (
		audit   *auditmutation.Entry
		refusal error
	)
	err := pgx.BeginFunc(ctx, f.service.sessions.pool, func(tx pgx.Tx) error {
		user, err := lockEnabledUser(ctx, tx, claims.UserID)
		if err != nil {
			return err
		}
		if err := SessionAllows(ctx, tx, claims, ActionApproveDeviceSignIn); err != nil {
			return err
		}
		state, err := readSecondFactorState(ctx, tx, user.ID)
		if err != nil {
			return err
		}
		if !state.enrolled {
			return ErrSecondFactorNotEnrolled
		}
		if !shaped {
			return ErrSecondFactorCodeInvalid
		}
		accepted, entry, err := f.judge(ctx, tx, user.ID, normalized, originSession)
		if err != nil {
			return err
		}
		if !accepted {
			refusal = ErrSecondFactorCodeInvalid
			return nil
		}
		audit = entry
		out.At, err = markSessionStepped(ctx, tx, claims.SessionID)
		return err
	})
	if err != nil {
		return SecondFactorVerification{}, err
	}
	if refusal != nil {
		return SecondFactorVerification{}, refusal
	}
	auditmutation.CommitMutation(ctx, audit)
	out.FreshUntil = out.At.Add(SecondFactorFreshness)
	return out, nil
}
