package notifications

import (
	"context"
	"maps"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// panicSettingReader panics on every read, standing in for a fault between
// taking the relay credential's lock and releasing it.
type panicSettingReader struct{}

func (panicSettingReader) Get(context.Context, string) (string, error) { panic("settings read failed") }

func TestRelayCredentialLockHonorsSendCancellation(t *testing.T) {
	store := mapSettingStore{SettingPushRelayURL: DefaultPushRelayURL, SettingPushRelayAPIKey: "relay-key"}
	before := maps.Clone(store)
	var relayed atomic.Int32
	sender := newPushSender(nil, nil, nil, NewSettings(store))
	sender.client = &http.Client{Transport: relayRoundTripFunc(func(*http.Request) (*http.Response, error) {
		relayed.Add(1)
		return relayResponse(http.StatusOK, `{"request_id":"r","status":"accepted"}`), nil
	})}
	device := &PushDevice{Platform: PushPlatformAndroid, ProfileID: "profile-1", ServerDeviceID: "server-device-1"}
	ended, cancel := context.WithCancel(context.Background())
	cancel()

	for _, trigger := range []string{PushTriggerDelivery, PushTriggerTest, PushTriggerProfileSet} {
		sender.renewLock <- struct{}{} // another send holds the lock
		done := make(chan pushSendResult, 1)
		go func() {
			done <- sender.send(ended, PushDeliveryAttempt{ID: "attempt-" + trigger, TriggerType: trigger}, device, "token")
		}()
		select {
		case result := <-done:
			sender.unlockRenew()
			if result.UpstreamReason != "relay_credential_unavailable" || result.evidence != relayNotDispatched {
				t.Fatalf("%s under a held lock: %+v", trigger, result)
			}
		case <-time.After(3 * time.Second):
			sender.unlockRenew()
			t.Fatalf("%s still waiting after cancellation", trigger)
		}
	}
	if relayed.Load() != 0 {
		t.Fatal("sent after cancellation")
	}
	if !maps.Equal(store, before) {
		t.Fatalf("relay credential settings changed: %v, want %v", store, before)
	}
}

// A panic between taking the relay credential's lock and releasing it
// releases the lock exactly once, so a later send can take it. Regression: a
// lock left held after a panic stops every push for the process; one
// released twice blocks the second release.
func TestRelayCredentialLockIsReleasedAfterAPanic(t *testing.T) {
	sender := newPushSender(nil, nil, nil, NewSettings(panicSettingReader{}))
	done := make(chan any, 1)
	go func() {
		defer func() { done <- recover() }()
		_, _ = sender.prepareRelayCredential(context.Background())
	}()
	select {
	case p := <-done:
		if p == nil {
			t.Fatal("prepareRelayCredential did not panic")
		}
	case <-time.After(10 * time.Second):
		t.Fatal("prepareRelayCredential never returned after its panic")
	}
	select {
	case sender.renewLock <- struct{}{}:
		sender.unlockRenew()
	default:
		t.Fatal("the credential lock is still held after the panic")
	}
}
