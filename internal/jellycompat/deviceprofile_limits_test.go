package jellycompat

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestDeviceProfileRequestLimits(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
	}{
		{"body", `{"Ignored":"` + strings.Repeat("x", maxDeviceProfileRequestBytes) + `"}`},
		{"profile bytes", `{"DeviceProfile":{"Name":"` + strings.Repeat("x", maxDeviceProfileBytes) + `"}}`},
		{"profile entries", `{"DeviceProfile":{"DirectPlayProfiles":[` + strings.Repeat(`{},`, maxDeviceProfileEntries) + `{}]}}`},
		{"nested conditions", `{"DeviceProfile":{"CodecProfiles":[{"Conditions":[` + strings.Repeat(`{},`, maxDeviceProfileEntries) + `{}]}]}}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := NewDeviceProfileStore(time.Hour, nil)
			h := &PlaybackHandler{deviceProfiles: store}
			rec := httptest.NewRecorder()
			h.HandleCapabilitiesFull(rec, viewerRequest(http.MethodPost, "/Sessions/Capabilities/Full?DeviceId=tv", tc.body, "", "", &Session{Token: "token"}))
			if rec.Code != http.StatusRequestEntityTooLarge {
				t.Fatalf("capabilities status=%d body=%s", rec.Code, rec.Body.String())
			}
			_, _, err := h.parsePlaybackRequest(httptest.NewRequest(http.MethodPost, "/Items/item/PlaybackInfo?DeviceId=tv", strings.NewReader(tc.body)), "token")
			httpErr, ok := errors.AsType[*HTTPError](err)
			if !ok || httpErr.StatusCode != http.StatusRequestEntityTooLarge {
				t.Fatalf("playback error=%v", err)
			}
			if len(store.profiles) != 0 {
				t.Fatal("rejected profile was stored")
			}
		})
	}
}

// Jellyfin Web derives DeviceId from the user agent; embedded browsers exceed
// the storage bound and must still negotiate playback.
func TestDeviceProfileLongDeviceIDsAreKeyedByHash(t *testing.T) {
	store := NewDeviceProfileStore(time.Hour, nil)
	long := strings.Repeat("x", maxDeviceIDBytes+8)
	otherLong := strings.Repeat("x", maxDeviceIDBytes+7) + "y"
	if err := store.PutForDevice(t.Context(), "token", long, DeviceProfile{Name: "long"}); err != nil {
		t.Fatalf("long device ID: %v", err)
	}
	if err := store.PutForDevice(t.Context(), "token", otherLong, DeviceProfile{Name: "other"}); err != nil {
		t.Fatalf("second long device ID: %v", err)
	}
	for id, want := range map[string]string{long: "long", otherLong: "other"} {
		profile, ok, err := store.GetForDevice(t.Context(), "token", id)
		if err != nil || !ok || profile.Name != want {
			t.Fatalf("GetForDevice = %+v, %t, %v; want %q", profile, ok, err, want)
		}
	}
	if got := deviceProfileStorageID(long); len(got) > maxDeviceIDBytes || got == deviceProfileStorageID(otherLong) {
		t.Fatalf("storage ID %q is unbounded or collides", got)
	}
	exact := strings.Repeat("x", maxDeviceIDBytes)
	if got := deviceProfileStorageID(exact); got != exact {
		t.Fatalf("device ID within the bound was rewritten: %q", got)
	}

	// A short ID spelled like a stored digest must not reach the long ID's key.
	lookalike := deviceProfileStorageID(long)
	if err := store.PutForDevice(t.Context(), "token", lookalike, DeviceProfile{Name: "lookalike"}); err != nil {
		t.Fatalf("digest-shaped device ID: %v", err)
	}
	for id, want := range map[string]string{long: "long", lookalike: "lookalike"} {
		profile, ok, err := store.GetForDevice(t.Context(), "token", id)
		if err != nil || !ok || profile.Name != want {
			t.Fatalf("GetForDevice(%q...) = %+v, %t, %v; want %q", id[:12], profile, ok, err, want)
		}
	}
}
