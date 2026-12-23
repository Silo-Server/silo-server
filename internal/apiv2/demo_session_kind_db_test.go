package apiv2

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/demomode"
)

// TestDemoSessionRoutesDB: through the real services, a demo session (demo
// sign-in, no credential) is refused every route that leaves lasting access
// to the account, with the answer the other limited sessions get (403
// permission_denied), after demo mode is turned off with
// app keys on, and while the demo setting cannot be read (the server's
// remembering reader answers the last value it read, off). On a demo server
// demo mode refuses the changes to every visitor first, and the three key
// lists answer a demo session empty, as they answer a password session of the
// demo account. It may still approve a device sign-in waiting now. A password session of the same
// account is not refused for how it was opened. Regression: with demo mode
// off, demo sign-in's session had no recorded origin and kept what sessions
// older than the record keep.
func TestDemoSessionRoutesDB(t *testing.T) {
	unreadable := demomode.New(&flakySettings{value: "false"})
	if _, err := unreadable.Get(context.Background(), demomode.SettingKey); err != nil {
		t.Fatal(err)
	}
	states := []struct {
		name     string
		settings apimw.DemoSettingsReader
		demo     bool
	}{
		{"demo server", fakeSettings{demo: true}, true},
		{"demo mode off, app keys on", fakeSettings{}, false},
		{"demo setting unreadable", unreadable, false},
	}
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		t.Fatal(err)
	}
	binding := sha256.Sum256(secret)
	preapprove, _ := json.Marshal(map[string]string{"device_name": "TV", "binding": base64.RawURLEncoding.EncodeToString(binding[:])})
	refused := []struct{ method, path, body string }{
		{http.MethodGet, Prefix + "/auth/keys", ""},
		{http.MethodGet, Prefix + "/auth/keys/pending", ""},
		{http.MethodGet, Prefix + "/auth/device/preapprovals", ""},
		{http.MethodPost, Prefix + "/auth/device/preapprove", string(preapprove)},
		{http.MethodPost, Prefix + "/auth/app-codes", "{}"},
		{http.MethodPost, Prefix + "/account/password", `{"current_password":"pw","new_password":"margin fossil quench"}`},
	}
	for _, state := range states {
		t.Run(state.name, func(t *testing.T) {
			d := newKeyRoutesDB(t, func(deps *Dependencies) {
				deps.DemoSettings = state.settings
				// Every caller may change the password as far as the
				// account is concerned, so only the session can say no.
				deps.Accounts = passwordChanger{deps.Accounts.(fakeAccounts)}
			})
			keySwitch(t, d, "true")
			for _, r := range refused {
				rec := do(t, d.handler, r.method, r.path, r.body, bearer("tok-demo"))
				if state.demo && r.method == http.MethodGet {
					// The three lists answer every demo visitor empty,
					// however the session was opened, before the session
					// rule: a demo session gets exactly what a password
					// session of the demo account gets.
					phone := do(t, d.handler, r.method, r.path, r.body, bearer("tok-phone"))
					if rec.Code != http.StatusOK || rec.Body.String() != phone.Body.String() {
						t.Errorf("demo session %s %s on a demo server: %d %s, password session %d %s", r.method, r.path, rec.Code, rec.Body.String(), phone.Code, phone.Body.String())
					}
					continue
				}
				if state.demo {
					// Demo mode refuses these to every visitor first, as it
					// does without this change: the demo refusal, or app
					// keys answering disabled.
					if rec.Code != http.StatusForbidden && rec.Code != http.StatusConflict {
						t.Errorf("demo session %s %s on a demo server: %d %s", r.method, r.path, rec.Code, rec.Body.String())
					}
					continue
				}
				if p := requireProblem(t, rec, TypePermissionDenied); p.Detail != handlers.SessionNotAllowedDetail {
					t.Errorf("demo session %s %s: detail %q, want the session refusal", r.method, r.path, p.Detail)
				}
				rec = do(t, d.handler, r.method, r.path, r.body, bearer("tok-phone"))
				var body problemDoc
				if rec.Code == http.StatusForbidden && json.Unmarshal(rec.Body.Bytes(), &body) == nil && body.Detail == handlers.SessionNotAllowedDetail {
					t.Errorf("password session %s %s refused for how it was opened", r.method, r.path)
				}
			}
			// The capability says what the operation will answer.
			for token, want := range map[string]bool{"tok-demo": false, "tok-phone": !state.demo} {
				rec := do(t, d.handler, http.MethodGet, Prefix+"/account/password/capability", "", bearer(token))
				var body map[string]any
				if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body["allowed"] != want {
					t.Errorf("%s password capability: %d %s, want allowed %v", token, rec.Code, rec.Body.String(), want)
				}
			}
			start, err := d.devices.Start(t.Context(), auth.DeviceLoginStartInput{DeviceName: "Living room TV"})
			if err != nil {
				t.Fatal(err)
			}
			rec := do(t, d.handler, http.MethodPost, Prefix+"/auth/device/approve", `{"code":"`+start.UserCode+`"}`, bearer("tok-demo"))
			if rec.Code != http.StatusOK {
				t.Fatalf("demo session approving a waiting device: %d %s", rec.Code, rec.Body.String())
			}
		})
	}
}

// keySwitch sets auth.app_key_sign_in for the test and restores it after.
func keySwitch(t *testing.T, d *keyRoutesDB, value string) {
	t.Helper()
	ctx := t.Context()
	var before *string
	_ = d.pool.QueryRow(ctx, `SELECT value FROM server_settings WHERE key = $1`, config.AuthAppKeySignInSettingKey).Scan(&before)
	if _, err := d.pool.Exec(ctx, `INSERT INTO server_settings (key, value) VALUES ($1, $2)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, config.AuthAppKeySignInSettingKey, value); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		cleanup := context.WithoutCancel(ctx)
		if before == nil {
			_, _ = d.pool.Exec(cleanup, `DELETE FROM server_settings WHERE key = $1`, config.AuthAppKeySignInSettingKey)
			return
		}
		_, _ = d.pool.Exec(cleanup, `UPDATE server_settings SET value = $2 WHERE key = $1`, config.AuthAppKeySignInSettingKey, *before)
	})
}
