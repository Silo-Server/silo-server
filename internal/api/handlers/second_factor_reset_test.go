package handlers

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/mail"
	"github.com/Silo-Server/silo-server/internal/models"
)

type resetFactors struct {
	got auth.SecondFactorReset
	err error
}

func (f *resetFactors) Reset(_ context.Context, in auth.SecondFactorReset) error {
	f.got = in
	return f.err
}

type resetUsers struct{ user *models.User }

func (u resetUsers) GetByID(context.Context, int) (*models.User, error) { return u.user, nil }

type resetMail struct {
	enabled bool
	err     error
	sent    []mail.Message
}

func (m *resetMail) Enabled(context.Context) bool { return m.enabled }
func (m *resetMail) Send(_ context.Context, msg mail.Message) error {
	m.sent = append(m.sent, msg)
	return m.err
}

// The person is told once the reset is stored, never about a refused one,
// and mail that cannot be sent does not fail it.
func TestResetAccountSecondFactorTellsThePerson(t *testing.T) {
	ctx := apimw.SetClaims(t.Context(), &auth.Claims{UserID: 1, SessionID: "s", TokenType: auth.TokenTypeAccess})
	for _, tc := range []struct {
		name    string
		err     error
		status  int
		mailOn  bool
		mailErr error
		email   string
		sent    int
		answer  string
	}{
		{name: "told", mailOn: true, email: "a@example.test", sent: 1, answer: "sent"},
		{name: "mail fails", mailOn: true, mailErr: errors.New("smtp down"), email: "a@example.test", sent: 1, answer: "failed_or_unknown"},
		{name: "no mail", email: "a@example.test", answer: "not_configured"},
		{name: "no address", mailOn: true, answer: "no_address"},
		{name: "own account", err: auth.ErrSecondFactorResetSelf, status: http.StatusForbidden, mailOn: true, email: "a@example.test"},
		{name: "the Owner", err: auth.ErrOwnerProtected, status: http.StatusForbidden, mailOn: true, email: "a@example.test"},
		{name: "scoped key", err: auth.ErrScopedKeyAdminCredentials, status: http.StatusForbidden, mailOn: true, email: "a@example.test"},
		{name: "not enrolled", err: auth.ErrSecondFactorNotEnrolled, status: http.StatusConflict, mailOn: true, email: "a@example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			factors, sender := &resetFactors{err: tc.err}, &resetMail{enabled: tc.mailOn, err: tc.mailErr}
			h := &SecondFactorResetHandler{Factors: factors, Mail: sender, Users: resetUsers{&models.User{ID: 2, Username: "<b>alice", Email: tc.email}}}
			delivery, err := h.ResetAccountSecondFactor(ctx, 2)
			apiErr, _ := errors.AsType[*APIError](err)
			if (tc.status == 0 && err != nil) || (tc.status != 0 && (apiErr == nil || apiErr.Status != tc.status)) {
				t.Fatalf("err = %v, want status %d", err, tc.status)
			}
			if delivery != tc.answer {
				t.Fatalf("answered %q, want %q", delivery, tc.answer)
			}
			if factors.got != (auth.SecondFactorReset{ActorID: 1, UserID: 2}) || len(sender.sent) != tc.sent {
				t.Fatalf("reset %+v, %d emails", factors.got, len(sender.sent))
			}
			if tc.sent == 1 {
				msg := sender.sent[0]
				if msg.To[0] != tc.email || !strings.Contains(msg.TextBody, "signed it out everywhere") || strings.Contains(msg.HTMLBody, "<b>alice") {
					t.Fatalf("email = %+v", msg)
				}
			}
		})
	}
}
