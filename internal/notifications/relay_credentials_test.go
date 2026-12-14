package notifications

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"
)

type relayDoerFunc func(*http.Request) (*http.Response, error)

func (f relayDoerFunc) Do(req *http.Request) (*http.Response, error) { return f(req) }

type relayRoundTripFunc func(*http.Request) (*http.Response, error)

func (f relayRoundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) { return f(req) }

type lockedRelaySettings struct {
	mu       sync.Mutex
	values   map[string]string
	batchErr error
}

func (s *lockedRelaySettings) Get(_ context.Context, key string) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.values[key], nil
}

func (s *lockedRelaySettings) Set(_ context.Context, key, value string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.values[key] = value
	return nil
}

func (s *lockedRelaySettings) SetMany(_ context.Context, values map[string]string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.batchErr != nil {
		return s.batchErr
	}
	for key, value := range values {
		s.values[key] = value
	}
	return nil
}

func credentialJSON(deploymentID, apiKey string, expiresAt time.Time) string {
	return `{"request_id":"relay-request","deployment_id":"` + deploymentID +
		`","api_key":"` + apiKey + `","key_prefix":"cap_v1_test","expires_at":"` +
		expiresAt.UTC().Format(time.RFC3339) + `"}`
}

func relayResponse(status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(body)),
	}
}

func TestRotateRelayCredentialReplaysLostResponseWithStableIdempotency(t *testing.T) {
	current := PushRelayCredential{
		RelayURL:     DefaultPushRelayURL,
		DeploymentID: "deployment-rotate",
		APIKey:       "old.capability.value",
		ExpiresAt:    time.Now().Add(30 * 24 * time.Hour),
		KeyPrefix:    "cap_v1_old",
	}
	store := &lockedRelaySettings{values: map[string]string{}}
	settings := NewSettings(store)
	var keys []string
	calls := 0
	doer := relayDoerFunc(func(req *http.Request) (*http.Response, error) {
		keys = append(keys, req.Header.Get("Idempotency-Key"))
		calls++
		if calls == 1 {
			return nil, io.ErrUnexpectedEOF
		}
		return relayResponse(http.StatusOK, credentialJSON(current.DeploymentID, "new.capability.value", time.Now().Add(30*24*time.Hour))), nil
	})

	if _, err := RotateRelayCredential(context.Background(), settings, doer, current); err == nil {
		t.Fatal("first rotation unexpectedly succeeded")
	}
	result, err := RotateRelayCredential(context.Background(), settings, doer, current)
	if err != nil {
		t.Fatalf("rotation replay: %v", err)
	}
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		t.Fatalf("rotation idempotency keys = %#v", keys)
	}
	if result.Credential.APIKey != "new.capability.value" {
		t.Fatalf("rotated capability = %q", result.Credential.APIKey)
	}
}

func TestRegisterRelayCredentialDoesNotPartiallyPersist(t *testing.T) {
	store := &lockedRelaySettings{
		values:   map[string]string{SettingPushRelayURL: "https://old.example"},
		batchErr: errors.New("commit failed"),
	}
	settings := NewSettings(store)
	doer := relayDoerFunc(func(*http.Request) (*http.Response, error) {
		return relayResponse(http.StatusOK, credentialJSON("deployment-new", "new.capability", time.Now().Add(30*24*time.Hour))), nil
	})
	if _, err := RegisterRelayCredential(context.Background(), settings, doer, DefaultPushRelayURL); err == nil {
		t.Fatal("registration unexpectedly persisted")
	}
	if got := store.values[SettingPushRelayURL]; got != "https://old.example" || len(store.values) != 1 {
		t.Fatalf("partial credential state = %#v", store.values)
	}
}

func TestPushSenderProactivelyRenewsOnceConcurrently(t *testing.T) {
	now := time.Date(2026, 7, 10, 12, 0, 0, 0, time.UTC)
	store := &atomicRelaySettings{lockedRelaySettings: lockedRelaySettings{values: map[string]string{
		SettingPushRelayURL:          DefaultPushRelayURL,
		SettingPushRelayDeploymentID: "deployment-renew",
		SettingPushRelayAPIKey:       "old.capability",
		SettingPushRelayExpiresAt:    now.Add(6 * 24 * time.Hour).Format(time.RFC3339),
		SettingPushRelayKeyPrefix:    "cap_v1_old",
	}}}
	renewals := 0
	var mu sync.Mutex
	sender := newPushSender(nil, nil, nil, NewSettings(store))
	sender.now = func() time.Time { return now }
	sender.client = &http.Client{Transport: relayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != relayRenewPath {
			t.Fatalf("path = %q", req.URL.Path)
		}
		mu.Lock()
		renewals++
		mu.Unlock()
		return relayResponse(http.StatusOK, credentialJSON("deployment-renew", "renewed.capability", now.Add(30*24*time.Hour))), nil
	})}

	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			credential, err := sender.prepareRelayCredential(context.Background(), context.Background())
			if err != nil || credential.APIKey != "renewed.capability" {
				t.Errorf("credential = %+v, err = %v", credential, err)
			}
		}()
	}
	wg.Wait()
	if renewals != 1 {
		t.Fatalf("renewal requests = %d, want 1", renewals)
	}
}

func TestRenewalYieldsToNewerRelaySettings(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	old := PushRelayCredential{RelayURL: DefaultPushRelayURL, DeploymentID: "A", APIKey: "initial", ExpiresAt: now.Add(time.Hour)}
	for _, tc := range []struct {
		name     string
		winner   PushRelayCredential
		reactive bool
	}{
		{"replacement", PushRelayCredential{RelayURL: DefaultPushRelayURL, DeploymentID: "B", APIKey: "replacement"}, false},
		{"rotation", PushRelayCredential{RelayURL: DefaultPushRelayURL, DeploymentID: "A", APIKey: "rotated"}, true},
		{"clear", PushRelayCredential{RelayURL: DefaultPushRelayURL, ReregistrationRequired: true}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &atomicRelaySettings{lockedRelaySettings: lockedRelaySettings{values: relayCredentialValues(old)}}
			sender := newPushSender(nil, nil, nil, NewSettings(store))
			sender.client = &http.Client{Transport: relayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path != relayRenewPath {
					t.Fatalf("unexpected relay request %s", req.URL.Path)
				}
				// A different settings writer commits before the old response arrives.
				if err := NewSettings(store).UpdatePushRelayCredential(ctx, tc.winner); err != nil {
					t.Fatal(err)
				}
				return relayResponse(200, credentialJSON("A", "late", now.Add(30*24*time.Hour))), nil
			})}
			var got PushRelayCredential
			var err error
			if tc.reactive {
				got, err = sender.recoverRelayCredential(ctx, ctx, old, relayCodeTokenExpired)
			} else {
				got, err = sender.prepareRelayCredential(ctx, ctx)
			}
			if credentialFromValues(store.values) != tc.winner {
				t.Fatal("late renewal overwrote the newer relay settings")
			}
			if tc.winner.Parked() {
				if !errors.Is(err, ErrRelayReregistrationRequired) {
					t.Fatalf("cleared relay still usable: %v", err)
				}
			} else if err != nil || got != tc.winner {
				t.Fatalf("sender did not adopt the current credential: %v", err)
			}
		})
	}
}

func TestPushSenderMigratesOnlyLegacyRelayKeys(t *testing.T) {
	store := &lockedRelaySettings{values: map[string]string{
		SettingPushRelayURL:    DefaultPushRelayURL,
		SettingPushRelayAPIKey: "rk_legacy_database_key",
	}}
	registrations := 0
	sender := newPushSender(nil, nil, nil, NewSettings(store))
	sender.client = &http.Client{Transport: relayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != relayRegisterPath || req.Header.Get("Authorization") != "" {
			t.Fatalf("legacy migration request = %s auth=%q", req.URL.Path, req.Header.Get("Authorization"))
		}
		registrations++
		return relayResponse(http.StatusOK, credentialJSON("deployment-migrated", "modern.capability", time.Now().Add(30*24*time.Hour))), nil
	})}
	credential, err := sender.prepareRelayCredential(context.Background(), context.Background())
	if err != nil || credential.APIKey != "modern.capability" || registrations != 1 {
		t.Fatalf("credential = %+v, registrations = %d, err = %v", credential, registrations, err)
	}

	// A modern capability is never replaced merely because it is modern.
	credential, err = sender.prepareRelayCredential(context.Background(), context.Background())
	if err != nil || credential.APIKey != "modern.capability" || registrations != 1 {
		t.Fatalf("second prepare = %+v, registrations = %d, err = %v", credential, registrations, err)
	}
}

func TestPushSenderHealsCredentialParkedByOlderServer(t *testing.T) {
	// Older servers kept a rejected capability stored and set the marker.
	store := &atomicRelaySettings{lockedRelaySettings: lockedRelaySettings{values: map[string]string{
		SettingPushRelayURL:          DefaultPushRelayURL,
		SettingPushRelayDeploymentID: "deployment-rejected",
		SettingPushRelayAPIKey:       "rejected.capability",
		SettingPushRelayReregister:   "true",
	}}}
	registrations := 0
	sender := newPushSender(nil, nil, nil, NewSettings(store))
	sender.client = &http.Client{Transport: relayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != relayRegisterPath {
			t.Fatalf("relay path = %s, want register", req.URL.Path)
		}
		registrations++
		return relayResponse(http.StatusOK, credentialJSON("deployment-fresh", "fresh.capability", time.Now().Add(30*24*time.Hour))), nil
	})}

	credential, err := sender.prepareRelayCredential(context.Background(), context.Background())
	if err != nil || credential.APIKey != "fresh.capability" || registrations != 1 {
		t.Fatalf("credential = %+v, registrations = %d, err = %v", credential, registrations, err)
	}
	if store.values[SettingPushRelayReregister] != "false" || store.values[SettingPushRelayDeploymentID] != "deployment-fresh" {
		t.Fatalf("stored state = %#v", store.values)
	}
}

func TestReplaceRejectedRelayCredentialYieldsToConcurrentWriters(t *testing.T) {
	for _, tc := range []struct {
		name    string
		landed  map[string]string
		wantKey string
	}{
		{name: "another replica replaced it", landed: map[string]string{SettingPushRelayAPIKey: "winner.capability"}, wantKey: "winner.capability"},
		{name: "administrator cleared it", landed: map[string]string{SettingPushRelayAPIKey: "", SettingPushRelayReregister: "true"}, wantKey: ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := &atomicRelaySettings{lockedRelaySettings: lockedRelaySettings{values: map[string]string{
				SettingPushRelayAPIKey: "rejected.capability",
			}}}
			store.beforeWrite = func(values map[string]string) {
				for key, value := range tc.landed {
					values[key] = value
				}
			}
			client := &http.Client{Transport: relayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
				return relayResponse(http.StatusOK, credentialJSON("deployment-loser", "loser.capability", time.Now().Add(24*time.Hour))), nil
			})}

			result, replaced, err := replaceRejectedRelayCredential(context.Background(), NewSettings(store), client, DefaultPushRelayURL, "rejected.capability")
			if err != nil || replaced || result.Credential.APIKey != tc.wantKey {
				t.Fatalf("replaced = %v, credential = %+v, err = %v", replaced, result.Credential, err)
			}
			if got := store.values[SettingPushRelayAPIKey]; got != tc.wantKey {
				t.Fatalf("stored key = %q, want %q", got, tc.wantKey)
			}
		})
	}
}

func TestNormalizePushRelayURLRequiresAllowlistedOrigin(t *testing.T) {
	staging := "https://relay-staging.example.test"
	if got, err := NormalizePushRelayURL(staging, staging); err != nil || got != staging {
		t.Fatalf("staging override = %q, %v", got, err)
	}
	if _, err := NormalizePushRelayURL("https://attacker.example", staging); err == nil {
		t.Fatal("arbitrary relay origin accepted")
	}
}

// atomicRelaySettings is a settings store with UpdateAtomic, so
// RegisterRelayCredentialIfAbsent takes its compare-and-set path.
type atomicRelaySettings struct {
	lockedRelaySettings
	// beforeWrite runs inside UpdateAtomic before the snapshot is read, to
	// simulate another writer landing during the relay round trip.
	beforeWrite func(values map[string]string)
}

func (s *atomicRelaySettings) UpdateAtomic(_ context.Context, update func(current map[string]string) (map[string]string, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.beforeWrite != nil {
		s.beforeWrite(s.values)
	}
	writes, err := update(s.values)
	if err != nil {
		return err
	}
	for key, value := range writes {
		s.values[key] = value
	}
	return nil
}

func TestRegisterRelayCredentialIfAbsentYieldsToConcurrentWinner(t *testing.T) {
	store := &atomicRelaySettings{lockedRelaySettings: lockedRelaySettings{values: map[string]string{}}}
	store.beforeWrite = func(values map[string]string) {
		values[SettingPushRelayURL] = "https://other.relay.test"
		values[SettingPushRelayDeploymentID] = "deployment-winner"
		values[SettingPushRelayAPIKey] = "winner.capability"
	}
	client := &http.Client{Transport: relayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return relayResponse(http.StatusOK, credentialJSON("deployment-loser", "loser.capability", time.Now().Add(24*time.Hour))), nil
	})}

	result, registered, err := RegisterRelayCredentialIfAbsent(context.Background(), NewSettings(store), client, DefaultPushRelayURL, false)
	if err != nil || registered {
		t.Fatalf("registered = %v, err = %v", registered, err)
	}
	if result.Credential.APIKey != "winner.capability" || result.Credential.RelayURL != "https://other.relay.test" {
		t.Fatalf("returned credential = %+v, want the stored winner", result.Credential)
	}
	if got := store.values[SettingPushRelayAPIKey]; got != "winner.capability" {
		t.Fatalf("stored key = %q, loser overwrote the winner", got)
	}
}

func TestRegisterRelayCredentialIfAbsentYieldsToConcurrentClear(t *testing.T) {
	store := &atomicRelaySettings{lockedRelaySettings: lockedRelaySettings{values: map[string]string{}}}
	store.beforeWrite = func(values map[string]string) {
		values[SettingPushRelayAPIKey] = ""
		values[SettingPushRelayReregister] = "true"
	}
	client := &http.Client{Transport: relayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return relayResponse(http.StatusOK, credentialJSON("deployment-late", "late.capability", time.Now().Add(24*time.Hour))), nil
	})}

	result, registered, err := RegisterRelayCredentialIfAbsent(context.Background(), NewSettings(store), client, DefaultPushRelayURL, false)
	if err != nil || registered {
		t.Fatalf("registered = %v, err = %v", registered, err)
	}
	if !result.Credential.ReregistrationRequired || result.Credential.APIKey != "" {
		t.Fatalf("returned credential = %+v, want the cleared state", result.Credential)
	}
	if got := store.values[SettingPushRelayAPIKey]; got != "" {
		t.Fatalf("stored key = %q, in-flight registration overwrote the clear", got)
	}
}

func TestConditionalRelayWritesRequireAtomicSettings(t *testing.T) {
	store := &lockedRelaySettings{values: map[string]string{SettingPushRelayAPIKey: "rejected.capability"}}
	settings := NewSettings(store)
	client := &http.Client{Transport: relayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return relayResponse(http.StatusOK, credentialJSON("deployment-fresh", "fresh.capability", time.Now().Add(24*time.Hour))), nil
	})}

	current := PushRelayCredential{RelayURL: DefaultPushRelayURL, DeploymentID: "deployment-fresh", APIKey: "rejected.capability"}
	if _, err := RenewRelayCredential(context.Background(), settings, client, current); !errors.Is(err, errRelaySettingsNotAtomic) {
		t.Fatalf("renew err = %v", err)
	}
	if _, _, err := replaceRejectedRelayCredential(context.Background(), settings, client, DefaultPushRelayURL, "rejected.capability"); !errors.Is(err, errRelaySettingsNotAtomic) {
		t.Fatalf("replace err = %v", err)
	}
	if _, _, err := parkRelayCredential(context.Background(), settings, PushRelayCredential{APIKey: "rejected.capability"}); !errors.Is(err, errRelaySettingsNotAtomic) {
		t.Fatalf("park err = %v", err)
	}
	if got := store.values[SettingPushRelayAPIKey]; got != "rejected.capability" {
		t.Fatalf("stored key = %q, a non-atomic store was written", got)
	}
}
