package notifications

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

type mapSettingStore map[string]string

func (m mapSettingStore) Get(_ context.Context, key string) (string, error) {
	return m[key], nil
}

func (m mapSettingStore) Set(_ context.Context, key, value string) error {
	m[key] = value
	return nil
}

func (m mapSettingStore) SetMany(_ context.Context, values map[string]string) error {
	for key, value := range values {
		m[key] = value
	}
	return nil
}

// newRelayTestSender sends through server as the push relay, with an API key.
func newRelayTestSender(server *httptest.Server) *pushSender {
	sender := newPushSender(nil, nil, nil, NewSettings(mapSettingReader{
		SettingPushRelayURL:    server.URL,
		SettingPushRelayAPIKey: "relay-key",
	}))
	sender.client = server.Client()
	sender.developmentRelayURL = server.URL
	return sender
}

func TestPushSenderRenewsExpiredCapabilityAndRetriesStableDelivery(t *testing.T) {
	token := strings.Repeat("a", 64)
	var sendKeys []string
	var sendAuth []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case relayAppleSendPath:
			sendKeys = append(sendKeys, r.Header.Get("Idempotency-Key"))
			sendAuth = append(sendAuth, r.Header.Get("Authorization"))
			if len(sendAuth) == 1 {
				w.WriteHeader(http.StatusUnauthorized)
				_, _ = w.Write([]byte(`{"error":{"code":"token_expired","message":"relay capability has expired"}}`))
				return
			}
			_ = json.NewEncoder(w).Encode(pushRelayAppleResponse{
				RequestID: "relay-request-renewed",
				APNsID:    "apns-renewed",
				Status:    "accepted",
			})
		case relayRenewPath:
			if got := r.Header.Get("Authorization"); got != "Bearer expired-capability" {
				t.Fatalf("renew Authorization = %q", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"request_id":    "renew-request",
				"deployment_id": "deployment-renew",
				"api_key":       "renewed-capability",
				"key_prefix":    "cap_v1_renewed",
				"expires_at":    "2026-08-10T00:00:00Z",
			})
		default:
			t.Fatalf("unexpected relay path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	store := &atomicRelaySettings{lockedRelaySettings: lockedRelaySettings{values: map[string]string{
		SettingPushRelayURL:          server.URL,
		SettingPushRelayDeploymentID: "deployment-renew",
		SettingPushRelayAPIKey:       "expired-capability",
	}}}
	sender := newPushSender(nil, nil, nil, NewSettings(store))
	sender.client = server.Client()
	sender.developmentRelayURL = server.URL
	result := sender.send(context.Background(), PushDeliveryAttempt{ID: "attempt-renew"}, &PushDevice{
		APNsEnvironment: APNsEnvironmentSandbox,
		APNsTopic:       ApplePushTopicSilo,
		ServerDeviceID:  "server-device-renew",
	}, token)

	if !result.OK || result.RelayRequestID != "relay-request-renewed" {
		t.Fatalf("result = %+v", result)
	}
	if got := store.values[SettingPushRelayAPIKey]; got != "renewed-capability" {
		t.Fatalf("stored renewed capability = %q", got)
	}
	if len(sendKeys) != 2 || sendKeys[0] != "attempt-renew" || sendKeys[1] != "attempt-renew" {
		t.Fatalf("send Idempotency-Keys = %#v", sendKeys)
	}
	if len(sendAuth) != 2 || sendAuth[1] != "Bearer renewed-capability" {
		t.Fatalf("send Authorization headers = %#v", sendAuth)
	}
}

func TestPushSenderRegistersRelayOnFirstSendWithoutCredential(t *testing.T) {
	token := strings.Repeat("a", 64)
	var registerCalls int
	var sendAuth []string
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case relayRegisterPath:
			registerCalls++
			if got := r.Header.Get("Authorization"); got != "" {
				t.Fatalf("register Authorization = %q, want none", got)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"request_id":    "register-request",
				"deployment_id": "deployment-auto",
				"api_key":       "auto-capability",
				"key_prefix":    "cap_v1_auto",
				// Well past the renewal window from any run date, so the
				// first send uses this credential instead of renewing it.
				"expires_at": time.Now().Add(90 * 24 * time.Hour).UTC().Format(time.RFC3339),
			})
		case relayAppleSendPath:
			sendAuth = append(sendAuth, r.Header.Get("Authorization"))
			_ = json.NewEncoder(w).Encode(pushRelayAppleResponse{
				RequestID: "relay-request-auto",
				APNsID:    "apns-auto",
				Status:    "accepted",
			})
		default:
			t.Fatalf("unexpected relay path %q", r.URL.Path)
		}
	}))
	defer server.Close()

	store := mapSettingStore{SettingPushRelayURL: server.URL}
	sender := newPushSender(nil, nil, nil, NewSettings(store))
	sender.client = server.Client()
	sender.developmentRelayURL = server.URL
	device := &PushDevice{
		APNsEnvironment: APNsEnvironmentSandbox,
		APNsTopic:       ApplePushTopicSilo,
		ServerDeviceID:  "server-device-auto",
	}

	result := sender.send(context.Background(), PushDeliveryAttempt{ID: "attempt-auto-1"}, device, token)
	if !result.OK || result.RelayRequestID != "relay-request-auto" {
		t.Fatalf("result = %+v", result)
	}
	if got := store[SettingPushRelayAPIKey]; got != "auto-capability" {
		t.Fatalf("stored capability = %q", got)
	}
	if got := store[SettingPushRelayDeploymentID]; got != "deployment-auto" {
		t.Fatalf("stored deployment id = %q", got)
	}

	// The persisted credential is reused; no second registration.
	result = sender.send(context.Background(), PushDeliveryAttempt{ID: "attempt-auto-2"}, device, token)
	if !result.OK {
		t.Fatalf("second result = %+v", result)
	}
	if registerCalls != 1 {
		t.Fatalf("register calls = %d, want 1", registerCalls)
	}
	if len(sendAuth) != 2 || sendAuth[0] != "Bearer auto-capability" || sendAuth[1] != "Bearer auto-capability" {
		t.Fatalf("send Authorization headers = %#v", sendAuth)
	}
}

func TestPushSenderDoesNotAutoRegisterAfterAdminClear(t *testing.T) {
	registrations := 0
	store := mapSettingStore{SettingPushRelayReregister: "true"}
	sender := newPushSender(nil, nil, nil, NewSettings(store))
	sender.client = &http.Client{Transport: relayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		registrations++
		return relayResponse(http.StatusOK, credentialJSON("deployment-unwanted", "unwanted.capability", time.Now().Add(24*time.Hour))), nil
	})}

	_, err := sender.prepareRelayCredential(context.Background())
	if err == nil || registrations != 0 {
		t.Fatalf("err = %v, registrations = %d; cleared state must block first-use registration", err, registrations)
	}
	if got := store[SettingPushRelayAPIKey]; got != "" {
		t.Fatalf("stored key = %q, want empty", got)
	}
}

type erroringSettingReader struct{ err error }

func (r erroringSettingReader) Get(context.Context, string) (string, error) { return "", r.err }

func TestPushDeliveryEnabledFailsClosedOnReadError(t *testing.T) {
	ctx := context.Background()
	settings := NewSettings(erroringSettingReader{err: errors.New("db down")})
	if settings.ApplePushDeliveryEnabled(ctx) || settings.AndroidPushDeliveryEnabled(ctx) {
		t.Fatal("push delivery must report disabled when the settings row cannot be read")
	}
	if got := settings.EnabledPushPlatforms(ctx); len(got) != 0 {
		t.Fatalf("EnabledPushPlatforms = %v, want empty on read error", got)
	}
}

// rejectingRelay serves a relay whose send endpoint rejects every capability
// except accepted with the given 401 code, and whose register endpoint mints
// minted (accepted when empty).
type rejectingRelay struct {
	t             *testing.T
	accepted      string
	minted        string
	rejectCode    string
	renewCode     string
	registrations int
	sendAuth      []string
}

func (r *rejectingRelay) roundTrip(req *http.Request) (*http.Response, error) {
	switch req.URL.Path {
	case relayAppleSendPath:
		auth := req.Header.Get("Authorization")
		r.sendAuth = append(r.sendAuth, auth)
		if auth == "Bearer "+r.accepted {
			return relayResponse(http.StatusOK, `{"request_id":"relay-request-ok","status":"accepted"}`), nil
		}
		return relayResponse(http.StatusUnauthorized, `{"error":{"code":"`+r.rejectCode+`","message":"rejected"}}`), nil
	case relayRenewPath:
		return relayResponse(http.StatusUnauthorized, `{"error":{"code":"`+r.renewCode+`","message":"rejected"}}`), nil
	case relayRegisterPath:
		r.registrations++
		minted := r.minted
		if minted == "" {
			minted = r.accepted
		}
		return relayResponse(http.StatusOK, credentialJSON("deployment-fresh", minted, time.Now().Add(30*24*time.Hour))), nil
	default:
		r.t.Fatalf("unexpected relay path %q", req.URL.Path)
		return nil, nil
	}
}

func newRejectedCredentialSender(t *testing.T, relay *rejectingRelay) (*pushSender, *atomicRelaySettings) {
	t.Helper()
	store := &atomicRelaySettings{lockedRelaySettings: lockedRelaySettings{values: map[string]string{
		SettingPushRelayURL:          DefaultPushRelayURL,
		SettingPushRelayDeploymentID: "deployment-shared",
		SettingPushRelayAPIKey:       "superseded.capability",
		SettingPushRelayExpiresAt:    time.Now().Add(20 * 24 * time.Hour).UTC().Format(time.RFC3339),
	}}}
	sender := newPushSender(nil, nil, nil, NewSettings(store))
	sender.client = &http.Client{Transport: relayRoundTripFunc(relay.roundTrip)}
	return sender, store
}

func sendTestPush(sender *pushSender, attemptID string) pushSendResult {
	return sender.send(context.Background(), PushDeliveryAttempt{ID: attemptID}, &PushDevice{
		APNsEnvironment: APNsEnvironmentSandbox,
		APNsTopic:       ApplePushTopicSilo,
		ServerDeviceID:  "server-device-rejected",
	}, strings.Repeat("a", 64))
}

func TestPushSenderReplacesRejectedCapabilityAndResends(t *testing.T) {
	// The relay rejects a capability whose generation another holder of the
	// same credential (for example a cloned database) rotated away.
	for _, code := range []string{"unauthorized", "capability_revoked"} {
		t.Run(code, func(t *testing.T) {
			relay := &rejectingRelay{t: t, accepted: "fresh.capability", rejectCode: code}
			sender, store := newRejectedCredentialSender(t, relay)

			result := sendTestPush(sender, "attempt-rejected")
			if !result.OK {
				t.Fatalf("result = %+v, want delivery after replacement", result)
			}
			if relay.registrations != 1 || len(relay.sendAuth) != 2 || relay.sendAuth[1] != "Bearer fresh.capability" {
				t.Fatalf("registrations = %d, send auth = %#v", relay.registrations, relay.sendAuth)
			}
			if store.values[SettingPushRelayAPIKey] != "fresh.capability" || store.values[SettingPushRelayReregister] != "false" {
				t.Fatalf("stored state = %#v", store.values)
			}
		})
	}
}
