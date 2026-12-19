package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
)

// "Not you? Remove it" on a code an app traded for a session announces the
// end of that session, as signing it out does, so every server stops the
// media it is still being sent. Regression: the undo only withdrew its
// direct-connection entries, and its streams ran on until the next periodic
// check.
func TestUndoSetupCodeAnnouncesEndedSessionDB(t *testing.T) {
	e := newCreatedAtEnv(t)
	userID := e.account(t, "setupundo", models.RoleUser, time.Now())
	issuing := models.AuthSession{ID: uuid.NewString(), UserID: userID, DeviceName: "browser",
		ExpiresAt: time.Now().Add(time.Hour), OpenedVia: models.SessionOpenedPassword}
	if err := e.sessions.Create(t.Context(), issuing); err != nil {
		t.Fatal(err)
	}
	claims := &auth.Claims{UserID: userID, Role: models.RoleUser, SessionID: issuing.ID, TokenType: auth.TokenTypeAccess}
	keys := auth.NewAppKeySignIn(e.pool, e.svc, auth.ExistingAppKeysOnly)
	issued, err := keys.IssueSessionAppCode(t.Context(), claims, auth.ActingProfile{}, auth.AppCodePurposeSetup)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := keys.SignInWithSetupCode(t.Context(), auth.SetupCodeSignIn{Code: issued.Code, IP: "203.0.113.9"})
	if err != nil {
		t.Fatal(err)
	}
	h := NewAuthHandler(e.svc, e.jwt, nil)
	h.SetAppKeySignIn(keys)
	var announced []int
	h.SetLoginSessionEnded(func(_ context.Context, id int) { announced = append(announced, id) })
	if _, err := h.UndoSetupAppCode(t.Context(), claims, issued.Handle); err != nil {
		t.Fatalf("undo: %v", err)
	}
	if len(announced) != 1 || announced[0] != userID {
		t.Fatalf("announced = %v, want one end on account %d", announced, userID)
	}
	if live, err := e.svc.LoginSessionActive(t.Context(), pair.SessionID); err != nil || live {
		t.Fatalf("the code's session is live after the undo: %v, %v", live, err)
	}
	// A repeat ends nothing, so it announces nothing.
	if _, err := h.UndoSetupAppCode(t.Context(), claims, issued.Handle); err != nil || len(announced) != 1 {
		t.Fatalf("repeat: %v, announced %v", err, announced)
	}
}
