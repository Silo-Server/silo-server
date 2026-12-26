package api

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/livetv/session"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TestTheLiveSwitchTakesEffectOnTheNextStartThroughTheRouterDB: turning
// live channels off through the settings route refuses the very next start,
// and turning them on lets the very next start through, however long the
// server has kept the switch. A write another server took (the table
// written directly) arrives with the refresher, within about
// session.SettingsAge.
func TestTheLiveSwitchTakesEffectOnTheNextStartThroughTheRouterDB(t *testing.T) {
	f := newLiveRoute(t, false)
	admin := f.adminToken()
	if f.offered() {
		t.Fatal("live channels offered before either switch was enabled")
	}
	f.patchTVSettings(admin, `{"enabled":true,"live_enabled":true}`)
	f.eventually("live in supported_modes", f.offered)
	f.eventually("the channel in the lineup", f.lists)

	var problem apiv2.Problem
	f.patchTVSettings(admin, `{"live_enabled":false}`)
	if status := f.start("tv", "switch-1", &problem); status != http.StatusNotFound {
		t.Fatalf("the first start after live channels were turned off: %d, want 404", status)
	}
	f.patchTVSettings(admin, `{"live_enabled":true}`)
	var started apiv2.TVLiveSession
	if status := f.start("tv", "switch-2", &started); status != http.StatusCreated {
		t.Fatalf("the first start after live channels were turned on: %d %+v, want 201", status, started)
	}
	if err := f.settings.Set(t.Context(), tv.SettingLiveEnabled, "false"); err != nil {
		t.Fatal(err)
	}
	written := time.Now()
	f.eventually("the lineup without the live channel", func() bool { return !f.lists() })
	if took := time.Since(written); took > 3*session.SettingsAge {
		t.Errorf("another server's write took %v to arrive", took)
	}
	if status := f.start("phone", "switch-3", &problem); status != http.StatusNotFound {
		t.Fatalf("the first start after another server turned live channels off: %d, want 404", status)
	}
}

// adminToken makes an administrator with a profile and answers its access
// token.
func (f *liveRoute) adminToken() string {
	t, ctx := f.t, f.t.Context()
	var id int
	name := fmt.Sprintf("live-admin-%d", time.Now().UnixNano())
	if err := f.pool.QueryRow(ctx, `INSERT INTO users (username, role) VALUES ($1, 'admin') RETURNING id`, name).Scan(&id); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = f.pool.Exec(context.Background(), `DELETE FROM users WHERE id = $1`, id) })
	f.exec(`INSERT INTO user_profiles (id, user_id, name) VALUES ($1, $2, 'Admin')`, name+"-profile", id)
	loginID := uuid.NewString()
	if err := auth.NewSessionRepository(f.pool).Create(ctx, models.AuthSession{ID: loginID, UserID: id, DeviceName: "test",
		CreatedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	token, err := auth.NewJWTService("live-route-test-secret-0123456789abcdef", time.Hour, time.Hour).GenerateAccessToken(id, models.RoleAdmin, loginID)
	if err != nil {
		t.Fatal(err)
	}
	return token
}

// patchTVSettings changes the TV settings through the admin route, under
// the validator it reads first.
func (f *liveRoute) patchTVSettings(token, body string) {
	f.t.Helper()
	send := func(method, ifMatch, body string) *http.Response {
		request, err := http.NewRequestWithContext(f.t.Context(), method, f.url+"/api/v2/admin/tv/settings", strings.NewReader(body))
		if err != nil {
			f.t.Fatal(err)
		}
		request.Header.Set("Authorization", "Bearer "+token)
		if ifMatch != "" {
			request.Header.Set("If-Match", ifMatch)
			request.Header.Set("Content-Type", "application/json")
		}
		response, err := http.DefaultClient.Do(request)
		if err != nil {
			f.t.Fatal(err)
		}
		return response
	}
	read := send(http.MethodGet, "", "")
	_ = read.Body.Close()
	written := send(http.MethodPatch, read.Header.Get("ETag"), body)
	answer, _ := io.ReadAll(written.Body)
	_ = written.Body.Close()
	if written.StatusCode != http.StatusOK {
		f.t.Fatalf("PATCH /admin/tv/settings %s: %d %s", body, written.StatusCode, answer)
	}
}
