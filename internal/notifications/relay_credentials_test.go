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
			credential, err := sender.prepareRelayCredential(context.Background())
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
