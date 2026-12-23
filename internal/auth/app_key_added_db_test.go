package auth

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/Silo-Server/silo-server/internal/appkeys"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/auditmutation/audittest"
	"github.com/Silo-Server/silo-server/internal/clientip"
	"github.com/Silo-Server/silo-server/internal/models"
)

// addedCtx is the context of an audited v2 request on pattern, from the
// address audittest's request comes from, signed in as userID when set.
func (e *keyEnv) addedCtx(t *testing.T, pattern string, userID *int) context.Context {
	t.Helper()
	ctx, _ := audittest.Context(t, e.pool, audittest.Request{Method: http.MethodPost, Pattern: pattern, Path: pattern, UserID: userID, OptIn: true})
	if clientip.FromContext(ctx) == "" {
		t.Fatal("the request has no client address")
	}
	return ctx
}

// added is what one key-adding call did, for checkAdded.
type added struct {
	userID int
	// after is each change's after side as JSON; before likewise.
	after, before map[string]string
	// secrets must appear nowhere in the row.
	secrets []string
}

// keyAddingCase is one way a key or an approval in advance comes to exist.
type keyAddingCase struct {
	name, action, pattern string
	run                   func(t *testing.T, label string) added
}

func quoted(s string) string { raw, _ := json.Marshal(s); return string(raw) }

func keyAddingCases(env *keyEnv, devices *DeviceLoginService) []keyAddingCase {
	return []keyAddingCase{
		{"enroll from a session", auditmutation.ActionAppKeysEnrolled, "/api/v2/auth/keys/enroll", func(t *testing.T, label string) added {
			user := env.localAccount(t, label, models.RoleUser)
			person, device := newTestKey(t), newTestKey(t)
			reqCtx := env.addedCtx(t, "/api/v2/auth/keys/enroll", &user.ID)
			result, err := env.signIn.Enroll(reqCtx, KeyEnrollRequest{
				KeyRequest: env.request(t, message{purpose: appkeys.PurposeEnroll, signer: person, device: &device}),
				PersonKey:  person.pub, Claims: env.loginSession(t, user, models.SessionOpenedPassword, nil),
			})
			if err != nil {
				t.Fatal(err)
			}
			return added{userID: user.ID, after: map[string]string{auditFieldDeviceKey: quoted(result.DeviceID), auditFieldPersonKey: quoted(person.pub.KeyID()),
				auditFieldSessionOpenedVia: quoted(models.SessionOpenedPassword)}}
		}},
		{"introduce", auditmutation.ActionDeviceKeyIntroduced, "/api/v2/auth/keys/introduce", func(t *testing.T, label string) added {
			user := env.localAccount(t, label, models.RoleUser)
			person, _, _ := env.enroll(t, user)
			device := newTestKey(t)
			reqCtx := env.addedCtx(t, "/api/v2/auth/keys/introduce", nil)
			result, err := env.signIn.Introduce(reqCtx, env.request(t, message{purpose: appkeys.PurposeIntroduce, signer: person, device: &device}))
			if err != nil {
				t.Fatal(err)
			}
			return added{userID: user.ID, after: map[string]string{auditFieldDeviceKey: quoted(result.DeviceID), auditFieldDeviceKeyStatus: quoted(models.DeviceKeyStatusActive)}}
		}},
		{"replace the person key", auditmutation.ActionPersonKeyReplaced, "/api/v2/auth/keys/person", func(t *testing.T, label string) added {
			user := env.localAccount(t, label, models.RoleUser)
			old, _, _ := env.enroll(t, user)
			replacement := newTestKey(t)
			reqCtx := env.addedCtx(t, "/api/v2/auth/keys/person", &user.ID)
			if err := env.signIn.ReplacePersonKey(reqCtx, env.loginSession(t, user, models.SessionOpenedPassword, nil), replacement.pub, ActingProfile{}); err != nil {
				t.Fatal(err)
			}
			return added{userID: user.ID, before: map[string]string{auditFieldPersonKey: quoted(old.pub.KeyID())},
				after: map[string]string{auditFieldPersonKey: quoted(replacement.pub.KeyID()), auditFieldSessionOpenedVia: quoted(models.SessionOpenedPassword)}}
		}},
		{"redeem an app code", auditmutation.ActionAppCodeRedeemed, "/api/v2/auth/app-codes/redeem", func(t *testing.T, label string) added {
			user := env.localAccount(t, label, models.RoleUser)
			issued, err := env.signIn.IssueSessionAppCode(t.Context(), env.loginSession(t, user, models.SessionOpenedPassword, nil), ActingProfile{})
			if err != nil {
				t.Fatal(err)
			}
			person, device := newTestKey(t), newTestKey(t)
			reqCtx := env.addedCtx(t, "/api/v2/auth/app-codes/redeem", nil)
			result, err := env.signIn.RedeemAppCode(reqCtx, KeyRedeemRequest{PersonKey: person.pub,
				KeyRequest: env.request(t, message{purpose: appkeys.PurposeRedeem, signer: person, device: &device, fields: map[string]any{"code": issued.Code}})})
			if err != nil {
				t.Fatal(err)
			}
			return added{userID: user.ID, after: map[string]string{auditFieldDeviceKey: quoted(result.DeviceID), auditFieldPersonKey: quoted(person.pub.KeyID()),
				auditFieldAppCodeKind: quoted(appCodeKindSession)}, secrets: []string{issued.Code}}
		}},
		{"redeem a grant", auditmutation.ActionAppGrantRedeemed, "/api/v2/auth/grants/redeem", func(t *testing.T, label string) added {
			user := env.localAccount(t, label, models.RoleUser)
			person, _, _ := env.enroll(t, user)
			app := newTestKey(t)
			reqCtx := env.addedCtx(t, "/api/v2/auth/grants/redeem", nil)
			result, err := env.signIn.RedeemGrant(reqCtx, env.request(t, message{purpose: appkeys.PurposeGrantRedeem, signer: app,
				fields: map[string]any{"grant": env.grantEnvelope(t, person, user.ID, app, nil), "device_platform": "android"}}))
			if err != nil {
				t.Fatal(err)
			}
			return added{userID: user.ID, after: map[string]string{auditFieldDeviceKey: quoted(result.DeviceID)}}
		}},
		{"approve a sign-in in advance", auditmutation.ActionDeviceSignInPreapproved, "/api/v2/auth/device/preapprove", func(t *testing.T, label string) added {
			user := env.localAccount(t, label, models.RoleUser)
			secret, binding := preapprovalSecret(t)
			reqCtx := env.addedCtx(t, "/api/v2/auth/device/preapprove", &user.ID)
			reqCtx = WithClaims(reqCtx, env.loginSession(t, user, models.SessionOpenedPassword, nil))
			result, err := devices.Preapprove(reqCtx, DevicePreapprovalInput{DeviceName: "Living room TV", Binding: binding}, user.ID)
			if err != nil {
				t.Fatal(err)
			}
			return added{userID: user.ID, after: map[string]string{auditFieldDeviceLoginRequest: quoted(result.ID), auditFieldDeviceName: quoted("Living room TV"),
				auditFieldExpiresAt: quoted(auditInstant(result.ExpiresAt))}, secrets: []string{result.DeviceCode, secret, binding}}
		}},
	}
}

// checkAdded asserts tc's one audit row.
func (env *keyEnv) checkAdded(t *testing.T, tc keyAddingCase, got added) {
	t.Helper()
	row := audittest.One(t, env.pool, tc.action, auditmutation.TargetUser, strconv.Itoa(got.userID))
	if row.PathPattern != tc.pattern || row.StatusCode < 200 || row.StatusCode > 201 {
		t.Fatalf("row %s at %d, want %s", row.PathPattern, row.StatusCode, tc.pattern)
	}
	fields := map[string]bool{}
	for field := range got.after {
		fields[field] = true
	}
	for field := range got.before {
		fields[field] = true
	}
	if len(row.Changes) != len(fields) {
		t.Fatalf("changes = %+v, want only %v", row.Changes, fields)
	}
	for field, want := range got.after {
		if v := audittest.Value(row.Change(t, field).After); v != want {
			t.Fatalf("%s after = %s, want %s", field, v, want)
		}
	}
	for field, want := range got.before {
		if v := audittest.Value(row.Change(t, field).Before); v != want {
			t.Fatalf("%s before = %s, want %s", field, v, want)
		}
	}
	row.AssertNoSecrets(t, got.secrets...)
}

// Each way a key or an approval in advance comes to exist leaves one audit
// row on the account, in the transaction that made it, naming what was
// added and never a secret. Without it a new way into the account leaves no
// trace its owner could read.
func TestKeyAddingOperationsAuditedDB(t *testing.T) {
	env := newKeyEnv(t, "keyadded")
	devices := NewDeviceLoginService(env.pool, NewUserRepository(env.pool), env.jwt, NewSessionRepository(env.pool), nil, nil)
	for i, tc := range keyAddingCases(env, devices) {
		t.Run(tc.name, func(t *testing.T) {
			env.checkAdded(t, tc, tc.run(t, "keyadded-"+strconv.Itoa(i)))
		})
	}
}
