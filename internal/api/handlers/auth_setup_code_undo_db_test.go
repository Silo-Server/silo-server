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
	keys.SetSetupCodeIssuance(true) // as the release that issues them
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

// A phone a setup code signed in that signs itself out also signs out the TV
// it approved within the last day, and both ends are announced. A TV it
// approved longer ago stays signed in.
func TestSetupCodePhoneSignOutEndsItsTVDB(t *testing.T) {
	e := newCreatedAtEnv(t)
	userID := e.account(t, "setuptie", models.RoleUser, time.Now())
	issuing := models.AuthSession{ID: uuid.NewString(), UserID: userID, DeviceName: "browser",
		ExpiresAt: time.Now().Add(time.Hour), OpenedVia: models.SessionOpenedPassword}
	if err := e.sessions.Create(t.Context(), issuing); err != nil {
		t.Fatal(err)
	}
	claims := &auth.Claims{UserID: userID, Role: models.RoleUser, SessionID: issuing.ID, TokenType: auth.TokenTypeAccess}
	keys := auth.NewAppKeySignIn(e.pool, e.svc, auth.ExistingAppKeysOnly)
	keys.SetSetupCodeIssuance(true) // as the release that issues them
	issued, err := keys.IssueSessionAppCode(t.Context(), claims, auth.ActingProfile{}, auth.AppCodePurposeSetup)
	if err != nil {
		t.Fatal(err)
	}
	pair, err := keys.SignInWithSetupCode(t.Context(), auth.SetupCodeSignIn{Code: issued.Code, IP: "203.0.113.9"})
	if err != nil {
		t.Fatal(err)
	}
	// Two TVs the phone approved: one an hour ago, one two days ago.
	tv := func(age time.Duration) string {
		t.Helper()
		session := models.AuthSession{ID: uuid.NewString(), UserID: userID, DeviceName: "TV",
			ExpiresAt: time.Now().Add(30 * 24 * time.Hour), OpenedVia: models.SessionOpenedDeviceLogin}
		if err := e.sessions.Create(t.Context(), session); err != nil {
			t.Fatal(err)
		}
		if _, err := e.pool.Exec(t.Context(), `UPDATE auth_sessions SET approved_by_session_id = $2, created_at = NOW() - make_interval(secs => $3)
			WHERE id = $1`, session.ID, pair.SessionID, age.Seconds()); err != nil {
			t.Fatal(err)
		}
		return session.ID
	}
	recent, older := tv(time.Hour), tv(48*time.Hour)
	h := NewAuthHandler(e.svc, e.jwt, nil)
	var announced int
	h.SetLoginSessionEnded(func(context.Context, int) { announced++ })
	phone := &auth.Claims{UserID: userID, Role: models.RoleUser, SessionID: pair.SessionID, TokenType: auth.TokenTypeAccess}
	if err := h.Logout(t.Context(), phone); err != nil {
		t.Fatalf("sign the phone out: %v", err)
	}
	if announced != 2 {
		t.Errorf("announced %d ends, want the phone's and the recent TV's", announced)
	}
	for id, want := range map[string]bool{pair.SessionID: false, recent: false, older: true} {
		if live, err := e.svc.LoginSessionActive(t.Context(), id); err != nil || live != want {
			t.Errorf("session %s live = %v, %v; want %v", id, live, err, want)
		}
	}
}
