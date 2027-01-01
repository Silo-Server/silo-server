package handlers

import (
	"context"
	"errors"
	"fmt"
	"html"
	"log/slog"
	"net/http"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/mail"
	"github.com/Silo-Server/silo-server/internal/models"
)

// What became of the email that tells a person about a reset.
const (
	ResetMailSent            = "sent"
	ResetMailNotConfigured   = "not_configured"
	ResetMailNoAddress       = "no_address"
	ResetMailFailedOrUnknown = "failed_or_unknown"
)

// SecondFactorResetHandler turns another account's two-step sign-in off for
// an administrator and tells the person by email.
type SecondFactorResetHandler struct {
	Factors interface {
		Reset(ctx context.Context, in auth.SecondFactorReset) error
	}
	Users interface {
		GetByID(ctx context.Context, id int) (*models.User, error)
	}
	Mail     mail.Sender
	Settings mail.SettingReader
	Brand    *mail.BrandLoader
}

// ResetAccountSecondFactor resets account id for the acting administrator.
// The email goes out after the reset is stored: one that cannot be sent is
// logged and does not fail the reset, and the answer says what became of it.
func (h *SecondFactorResetHandler) ResetAccountSecondFactor(ctx context.Context, id int) (string, error) {
	claims := apimw.GetClaims(ctx)
	if claims == nil {
		return "", apiError(http.StatusUnauthorized, "unauthorized", "Authentication is required")
	}
	err := h.Factors.Reset(ctx, auth.SecondFactorReset{ActorID: claims.UserID, UserID: id, ScopedKey: apimw.IsScopedAPIKey(ctx)})
	switch {
	case errors.Is(err, auth.ErrSecondFactorResetSelf):
		return "", apiError(http.StatusForbidden, "forbidden", "You cannot reset your own two-step sign-in; turn it off in your account settings").WithCause(err)
	case errors.Is(err, auth.ErrScopedKeyAdminCredentials):
		return "", apiError(http.StatusForbidden, "insufficient_scope", "A scoped API key may not reset an admin account's two-step sign-in").WithCause(err)
	case errors.Is(err, auth.ErrSecondFactorNotEnrolled):
		return "", apiError(http.StatusConflict, "conflict", "The account does not use two-step sign-in").WithCause(err)
	case err != nil:
		return "", ownerError(err)
	}
	return h.notify(context.WithoutCancel(ctx), id), nil
}

func (h *SecondFactorResetHandler) notify(ctx context.Context, id int) string {
	if h.Mail == nil || !h.Mail.Enabled(ctx) {
		return ResetMailNotConfigured
	}
	user, err := h.Users.GetByID(ctx, id)
	if err == nil && user.Email == "" {
		return ResetMailNoAddress
	}
	if err == nil {
		err = h.Mail.Send(ctx, secondFactorResetEmail(h.Brand.Load(ctx), mail.ServerName(ctx, h.Settings), user))
	}
	if err != nil {
		slog.WarnContext(ctx, "two-step sign-in reset email was not sent", "component", "api", "user_id", id, "error", err)
		return ResetMailFailedOrUnknown
	}
	return ResetMailSent
}

func secondFactorResetEmail(brand mail.Brand, server string, user *models.User) mail.Message {
	if server == "" {
		server = "Silo"
	}
	what := fmt.Sprintf("An administrator turned off two-step sign-in for your %s account and signed it out everywhere.", server)
	// Whether a password signs the account in is not known here.
	next := "Sign in the way you usually do. If that is with a password, set two-step sign-in up again in your account settings."
	fine := "If you didn't ask for this, tell the server's administrator, and change your password if you have one."
	return mail.Message{
		To:       []string{user.Email},
		Subject:  "Two-step sign-in was turned off for " + server,
		TextBody: fmt.Sprintf("%s\n\n%s\n\nAccount: %s\n\n%s\n", what, next, user.Username, fine),
		HTMLBody: mail.RenderLayout(mail.LayoutOptions{
			Brand:     brand,
			Preheader: what,
			Title:     "Two-step sign-in is off",
			BodyHTML: mail.EmailParagraph(what) + mail.EmailParagraph(next) +
				mail.EmailFacts(mail.EmailFact{Label: "Account", ValueHTML: html.EscapeString(user.Username), Mono: true}),
			FooterHTML: html.EscapeString(fine),
		}),
		Inline: brand.InlineImages(),
	}
}
