package handlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"

	"github.com/Silo-Server/silo-server/internal/auth"
)

// SetSecondFactors gives the handler the service that completes a password
// sign-in with its second step. Without it CompleteSecondFactor answers 503.
func (h *AuthHandler) SetSecondFactors(f *auth.SecondFactors) { h.secondFactors = f }

// CompleteSecondFactor answers the challenge a password login of an account
// with two-step sign-in got, and opens the login session. v2
// completeLoginSecondFactor calls it. The second-factor refusals
// (auth.ErrSecondFactorChallengeInvalid, auth.ErrSecondFactorCodeInvalid,
// *auth.SecondFactorThrottledError) are returned as they are, for the route
// to map; any other failure is an *APIError.
func (h *AuthHandler) CompleteSecondFactor(ctx context.Context, in auth.SecondFactorSignIn) (TokenPairView, error) {
	if h.secondFactors == nil {
		return TokenPairView{}, apiError(http.StatusServiceUnavailable, "service_unavailable", "Two-step sign-in is unavailable")
	}
	pair, user, err := h.secondFactors.CompleteSignIn(ctx, in)
	if err != nil {
		if _, ok := errors.AsType[*auth.SecondFactorThrottledError](err); ok ||
			errors.Is(err, auth.ErrSecondFactorChallengeInvalid) || errors.Is(err, auth.ErrSecondFactorCodeInvalid) {
			return TokenPairView{}, err
		}
		refused := passwordSignInError(err)
		if refused.Status == http.StatusInternalServerError {
			slog.ErrorContext(ctx, "completing a two-step sign-in failed", "component", "auth", "error", err)
		}
		return TokenPairView{}, refused
	}
	return h.tokenPairView(ctx, pair, user), nil
}
