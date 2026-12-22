package handlers

import (
	"context"
	"net/http"
	"testing"

	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
	"github.com/Silo-Server/silo-server/internal/auth"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/userstore"
)

// registeredDevice returns the registry row for (profile, device), or nil.
func registeredDevice(t *testing.T, store userstore.UserStore, profileID, deviceID string) *userstore.DeviceEntry {
	t.Helper()
	devices, err := store.(userstore.DeviceRegistry).ListDevices(context.Background())
	if err != nil {
		t.Fatalf("ListDevices: %v", err)
	}
	for i := range devices {
		if devices[i].ProfileID == profileID && devices[i].DeviceID == deviceID {
			return &devices[i]
		}
	}
	return nil
}

func requireRegisteredDevice(t *testing.T, store userstore.UserStore, profileID, deviceID, name, platform string) {
	t.Helper()
	got := registeredDevice(t, store, profileID, deviceID)
	if got == nil {
		t.Fatalf("device %s is not registered for %s", deviceID, profileID)
	}
	if got.DeviceName != name || got.DevicePlatform != platform {
		t.Errorf("registered name/platform = %q/%q, want %q/%q", got.DeviceName, got.DevicePlatform, name, platform)
	}
	if got.LastSeenAt == "" {
		t.Error("registered device has no last_seen_at")
	}
}

// impersonating marks a context as an administrator's view-as session on the
// account's profile-1.
func impersonating(ctx context.Context) context.Context {
	admin := 99
	ctx = apimw.SetClaims(ctx, &auth.Claims{UserID: 1, Role: "user", TokenType: auth.TokenTypeAccess, ImpersonatorUserID: &admin})
	return apimw.SetProfileID(ctx, "profile-1")
}

// livingRoom is the caller's own device as it declares itself.
var livingRoom = NewDeviceMetadata("device-1", "Living room", "tvOS")

// readEffectiveAs resolves effective settings acting as profile-1 from
// livingRoom; query fills in the rest.
func readEffectiveAs(t *testing.T, ctx context.Context, h *SettingValuesHandler, query EffectiveSettingsQuery) {
	t.Helper()
	query.Keys = []string{"playback.subtitle_mode"}
	query.ActiveProfileID = "profile-1"
	query.Device = livingRoom
	if _, err := h.ResolveEffectiveSettings(ctx, 1, query); err != nil {
		t.Fatalf("ResolveEffectiveSettings: %v", err)
	}
}

// A settings read registers only the caller's own device on the caller's own
// profile, at most once per throttle window: a read of another device or on
// another profile's behalf is a household parent inspecting it, and an
// administrator viewing as the account is using their own browser.
func TestEffectiveReadRegistersOnlyTheCallersOwnDevice(t *testing.T) {
	ctx := apimw.SetProfileID(apimw.SetClaims(context.Background(), &auth.Claims{UserID: 1}), "profile-1")

	t.Run("another device", func(t *testing.T) {
		handler, store := newValuesTestHandler(t)
		if err := store.(userstore.DeviceRegistry).RegisterDevice(context.Background(), userstore.DeviceEntry{
			ProfileID: "profile-1", DeviceID: "apple-tv",
		}); err != nil {
			t.Fatalf("registering apple-tv: %v", err)
		}
		readEffectiveAs(t, ctx, handler, EffectiveSettingsQuery{DeviceID: "apple-tv"})
		if registeredDevice(t, store, "profile-1", "device-1") != nil {
			t.Error("registered the caller's device while it read another device's settings")
		}
		if got := registeredDevice(t, store, "profile-1", "apple-tv"); got == nil || got.DeviceName != "" {
			t.Errorf("the named device's row was rewritten from the caller's device: %+v", got)
		}
	})

	t.Run("another profile", func(t *testing.T) {
		handler, store := newHouseholdValuesHandler(t, "")
		readEffectiveAs(t, ctx, handler, EffectiveSettingsQuery{ProfileID: "profile-2", VerifyProfile: noProfileVerification})
		if registeredDevice(t, store, "profile-2", "device-1") != nil {
			t.Error("registered the parent's device under the child's profile")
		}
		if registeredDevice(t, store, "profile-1", "device-1") != nil {
			t.Error("registered the parent's device from a read made on the child's behalf")
		}
	})

	t.Run("impersonation", func(t *testing.T) {
		handler, store := newValuesTestHandler(t)
		readEffectiveAs(t, impersonating(context.Background()), handler, EffectiveSettingsQuery{})
		if registeredDevice(t, store, "profile-1", "device-1") != nil {
			t.Error("an impersonated settings read registered the administrator's device")
		}
		// It did not hold the throttle against the profile's own sessions.
		readEffectiveAs(t, ctx, handler, EffectiveSettingsQuery{})
		requireRegisteredDevice(t, store, "profile-1", "device-1", "Living room", "tvOS")
	})

	// Within the throttle window a repeat read does not upsert again.
	// Forgetting the row in between makes a second upsert observable.
	t.Run("throttled", func(t *testing.T) {
		handler, store := newValuesTestHandler(t)
		readEffectiveAs(t, ctx, handler, EffectiveSettingsQuery{})
		requireRegisteredDevice(t, store, "profile-1", "device-1", "Living room", "tvOS")
		if err := store.(userstore.DeviceRegistry).ForgetDevice(context.Background(), "profile-1", "device-1"); err != nil {
			t.Fatalf("ForgetDevice: %v", err)
		}
		readEffectiveAs(t, ctx, handler, EffectiveSettingsQuery{})
		if registeredDevice(t, store, "profile-1", "device-1") != nil {
			t.Error("a repeat read within the throttle window upserted the device again")
		}
	})

	// The throttle does not hide an app update or a rollback: the device
	// registers again with the build it now runs.
	t.Run("app updated", func(t *testing.T) {
		handler, store := newValuesTestHandler(t)
		for _, build := range []string{"30", "31", "30"} {
			headers := http.Header{"X-Silo-Client-Version": {"1.3.0"}, "X-Silo-Client-Build": {build}}
			readEffectiveAs(t, WithClientHeaders(ctx, headers), handler, EffectiveSettingsQuery{})
			if got := registeredDevice(t, store, "profile-1", "device-1"); got == nil || got.ClientVersion != "1.3.0" || got.ClientBuild != build {
				t.Errorf("device after a read from build %s = %+v", build, got)
			}
		}
	})
}

// A client may report its version and build only in the start body. The device
// records what the session does.
func TestPlaybackStartRegistersTheAppNamedInTheBody(t *testing.T) {
	file := v3HandlerFixtureFile(t)
	_, store := newValuesTestHandler(t)
	handler := newKeyedPlaybackHandler(playback.NewSessionManager(0, 0), mapPlaybackFileResolver{files: map[int]*models.MediaFile{file.ID: file}})
	handler.ItemAccess = allowAllPlaybackItemAccess{}
	handler.StoreProvider = testUserStoreProvider{store: store}
	handler.DeviceSightings = NewDeviceSightings()
	handler.InstallationID = serviceInstallation
	request := v3HandlerStartRequest()
	request.ClientPlaybackContext.AppVersion, request.ClientPlaybackContext.AppBuild = "1.3.0", "31"

	ctx := apimw.SetProfileID(apimw.SetClaims(t.Context(), &auth.Claims{UserID: 1}), "profile-1")
	response, err := handler.StartPlaybackV2(ctx, PlaybackCaller{
		UserID: 1, ProfileID: "profile-1", InstallationID: serviceInstallation, ClientName: "Silo tvOS", DeclaredDevice: livingRoom,
	}, request)
	if err != nil || response.Outcome != playback.OutcomePlayableV3 {
		t.Fatalf("start: err=%v terminal=%+v", err, response.Terminal)
	}
	if got := registeredDevice(t, store, "profile-1", "device-1"); got == nil || got.ClientVersion != "1.3.0" || got.ClientBuild != "31" {
		t.Errorf("registered device = %+v, want version 1.3.0 build 31", got)
	}
}
