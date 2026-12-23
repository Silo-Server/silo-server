package apiv2

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/Silo-Server/silo-server/internal/notifications"
)

type fakeOrderedPush struct {
	cmd   notifications.AndroidPushCommand
	calls int
	err   error
}

func (*fakeOrderedPush) OrderedAndroidPushAvailable() bool { return true }
func (f *fakeOrderedPush) ApplyAndroidPush(_ context.Context, cmd notifications.AndroidPushCommand) (notifications.AndroidPushReceipt, error) {
	f.cmd = cmd
	f.calls++
	return notifications.AndroidPushReceipt{Generation: cmd.Generation, RegistrationID: "registration", ServerDeviceID: "server-device", PushMode: notifications.PushModePrivatePush, Removed: cmd.Remove}, f.err
}

type fakeAndroidReset struct {
	cmd  notifications.AndroidPushReset
	done bool
	err  error
}

func (*fakeAndroidReset) AndroidPushResetAvailable() bool { return true }
func (f *fakeAndroidReset) ResetAndroidPushInstallation(_ context.Context, cmd notifications.AndroidPushReset) (bool, error) {
	f.cmd = cmd
	return f.done, f.err
}

// TestAndroidPushInstallationReset: the owner of an Android installation that
// lost its key is told push_installation_key_mismatch, the capability read
// offers the reset, and the reset answers for the caller's own account and
// key. Regression: Android answered permission_denied with no way back.
func TestAndroidPushInstallationReset(t *testing.T) {
	deps := pilotDeps(nil, nil)
	deps.OrderedAndroidPush = &fakeOrderedPush{err: notifications.ErrPushInstallationKeyMismatch}
	reset := &fakeAndroidReset{done: true}
	deps.AndroidPushReset = reset
	h := newTestHandler(t, deps)
	key := base64.RawURLEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))
	headers := with(with(with(bearer(liveMemberToken), "X-Profile-Id", "p-owner"), "X-Push-Installation-Key", key), "X-Push-Generation", "1")

	register := do(t, h, http.MethodPost, Prefix+"/notifications/push/devices", `{"device_id":"phone-1","platform":"android","token":"`+strings.Repeat("a", 64)+`"}`, headers)
	requireProblem(t, register, TypePushInstallationKeyMismatch)

	capability := do(t, h, http.MethodGet, Prefix+"/notifications/push/devices/capabilities", "", with(bearer(liveMemberToken), "X-Profile-Id", "p-owner"))
	var offered struct {
		InstallationResetAvailable bool `json:"installation_reset_available"`
	}
	if capability.Code != http.StatusOK || json.Unmarshal(capability.Body.Bytes(), &offered) != nil || !offered.InstallationResetAvailable {
		t.Fatalf("capability %d %s", capability.Code, capability.Body.String())
	}

	rec := do(t, h, http.MethodPost, Prefix+"/notifications/push/devices/phone-1/reset", "", headers)
	var body struct {
		Reset *bool `json:"reset"`
	}
	if rec.Code != http.StatusOK || json.Unmarshal(rec.Body.Bytes(), &body) != nil || body.Reset == nil || !*body.Reset {
		t.Fatalf("reset %d %s", rec.Code, rec.Body.String())
	}
	if reset.cmd != (notifications.AndroidPushReset{UserID: 1, DeviceID: "phone-1", InstallationKey: key}) {
		t.Fatalf("reset command %+v", reset.cmd)
	}

	reset.err = notifications.ErrPushInstallationProof
	requireProblem(t, do(t, h, http.MethodPost, Prefix+"/notifications/push/devices/phone-1/reset", "", headers), TypePermissionDenied)
}
