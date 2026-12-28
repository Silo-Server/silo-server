package notifications

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// pushLeaseHarness is one registered Apple device with a claimed attempt for
// one delivery, and a sender whose relay answers through relay.
type pushLeaseHarness struct {
	pool    *pgxpool.Pool
	repo    *PushDeviceRepository
	sender  *pushSender
	device  *PushDevice
	prefix  string
	account int
	relay   func(*http.Request) (*http.Response, error)
}

func newPushLeaseHarness(t *testing.T) *pushLeaseHarness {
	t.Helper()
	dsn := os.Getenv("SILO_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("SILO_TEST_DATABASE_URL is not set")
	}
	ctx := context.Background()
	pool, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect test database: %v", err)
	}
	t.Cleanup(pool.Close)
	h := &pushLeaseHarness{pool: pool, repo: NewPushDeviceRepository(pool), prefix: fmt.Sprintf("pushlease-%d", time.Now().UnixNano())}
	account, _ := seedPushScopeAccounts(t, pool, h.prefix)
	t.Cleanup(func() {
		_, _ = pool.Exec(context.Background(), `DELETE FROM notification_deliveries WHERE user_id = $1`, account)
	})
	cipher := testPushCipher(t)
	h.device, err = h.repo.UpsertApple(ctx, ApplePushDeviceRegistration{
		UserID: account, ProfileID: "default", DeviceID: h.prefix + "-phone", APNsToken: strings.Repeat("a", 64),
		APNsEnvironment: APNsEnvironmentSandbox, APNsTopic: ApplePushTopicSilo, PushMode: PushModePrivatePush,
	}, cipher)
	if err != nil {
		t.Fatalf("register device: %v", err)
	}
	h.account = account
	settings := NewSettings(mapSettingReader{SettingPushRelayURL: DefaultPushRelayURL, SettingPushRelayAPIKey: "relay-key"})
	h.sender = newPushSender(h.repo, NewDeliveryRepository(pool), cipher, settings)
	h.sender.client = &http.Client{Transport: relayRoundTripFunc(func(req *http.Request) (*http.Response, error) {
		return h.relay(req)
	})}
	return h
}

// claim queues a pending attempt for a delivery of its own, named id, and
// claims it.
func (h *pushLeaseHarness) claim(t *testing.T, id string) PushDeliveryAttempt {
	t.Helper()
	ctx := context.Background()
	if _, err := h.pool.Exec(ctx, `INSERT INTO notification_deliveries (id, user_id, profile_id, type, reason_flags)
		VALUES ($1, $2, 'default', 'webhook.auto_disabled', '{}')`, id, h.account); err != nil {
		t.Fatalf("seed delivery: %v", err)
	}
	if _, err := h.pool.Exec(ctx, `INSERT INTO push_delivery_attempts (id, notification_delivery_id, push_device_id, trigger_type, provider, platform, attempt_number, outcome)
		VALUES ($1, $1, $2, 'delivery', 'silo_relay', $3, 0, 'pending')`, id, h.device.ID, h.device.Platform); err != nil {
		t.Fatalf("queue attempt: %v", err)
	}
	claimed, err := h.repo.ClaimPendingPushForDelivery(ctx, id)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("claim = %v, %v; want the queued attempt", claimed, err)
	}
	return claimed[0]
}

func (h *pushLeaseHarness) attempt(t *testing.T, id string) (outcome string, attemptNumber int, nextRetry *time.Time) {
	t.Helper()
	if err := h.pool.QueryRow(context.Background(),
		`SELECT outcome, attempt_number, next_retry_at FROM push_delivery_attempts WHERE id = $1`, id).Scan(&outcome, &attemptNumber, &nextRetry); err != nil {
		t.Fatal(err)
	}
	return outcome, attemptNumber, nextRetry
}

// A worker deep into a long claimed batch leaves an attempt it can no longer
// finish inside the lease for the retry sweep, instead of sending it while
// another node may reclaim and send it too (#4593).
func TestPushSkipsSendWithoutEnoughLeaseDB(t *testing.T) {
	h := newPushLeaseHarness(t)
	var sends atomic.Int32
	h.relay = func(*http.Request) (*http.Response, error) {
		sends.Add(1)
		return relayResponse(http.StatusOK, `{"request_id":"relay-request","status":"accepted"}`), nil
	}
	stale := h.claim(t, h.prefix+"-stale")
	stale.claimedAt = stale.claimedAt.Add(-(webhookClaimLease - pushSendBudget + time.Second))
	h.sender.processAttempt(context.Background(), stale)
	if outcome, _, _ := h.attempt(t, stale.ID); sends.Load() != 0 || outcome != PushOutcomeRetrying {
		t.Fatalf("sends = %d, outcome %q; want no send and the claim left to expire", sends.Load(), outcome)
	}

	// With its lease fresh, an attempt is sent and recorded delivered.
	fresh := h.claim(t, h.prefix+"-fresh")
	h.sender.processAttempt(context.Background(), fresh)
	if outcome, _, _ := h.attempt(t, fresh.ID); sends.Load() != 1 || outcome != PushOutcomeDelivered {
		t.Fatalf("sends = %d, outcome %q; want one delivered send", sends.Load(), outcome)
	}
}

// A send that outlives its lease is reclaimed by the retry sweep. Only the
// worker holding the current claim records the outcome, so the stale send's
// result neither overwrites the new claim nor marks the device as failing
// (#4593).
func TestPushLateFinishAfterReclaimLeavesTheNewClaimDB(t *testing.T) {
	h := newPushLeaseHarness(t)
	var reclaimed []PushDeliveryAttempt
	var stale PushDeliveryAttempt
	h.relay = func(r *http.Request) (*http.Response, error) {
		if reclaimed == nil {
			if _, err := h.pool.Exec(r.Context(), `UPDATE push_delivery_attempts SET next_retry_at = now() - interval '1 second' WHERE id = $1`, stale.ID); err != nil {
				t.Error(err)
			}
			var err error
			if reclaimed, err = h.repo.ClaimDuePushAttempts(r.Context(), 10); err != nil || len(reclaimed) != 1 {
				t.Errorf("reclaim = %v, %v; want the expired attempt", reclaimed, err)
			}
		}
		return relayResponse(http.StatusServiceUnavailable, `{"error":"relay_unavailable"}`), nil
	}
	stale = h.claim(t, h.prefix+"-stale")
	if updated := h.sender.processAttempt(context.Background(), stale); updated != nil {
		t.Fatalf("the stale send recorded %+v; want nothing, the attempt was reclaimed", updated)
	}
	if len(reclaimed) != 1 {
		t.FailNow()
	}
	outcome, attemptNumber, nextRetry := h.attempt(t, stale.ID)
	if outcome != PushOutcomeRetrying || attemptNumber != 0 || nextRetry == nil || !nextRetry.Equal(*reclaimed[0].NextRetryAt) {
		t.Fatalf("after the stale send: outcome %q, attempt %d, next retry %v; want the reclaimed claim untouched (%v)",
			outcome, attemptNumber, nextRetry, reclaimed[0].NextRetryAt)
	}
	var failureCode *string
	if err := h.pool.QueryRow(context.Background(), `SELECT last_failure_code FROM push_devices WHERE id = $1`, h.device.ID).Scan(&failureCode); err != nil {
		t.Fatal(err)
	}
	if failureCode != nil {
		t.Fatalf("device last_failure_code = %q after a send whose claim was reclaimed, want none", *failureCode)
	}
}

// The old deployment may have accepted the first POST. A retry is safe only
// while the original ledger can still decide it.
func TestPushRetryKeepsRelayOwnerDB(t *testing.T) {
	for _, tc := range []string{"same", "replacement", "rejected replay", "disabled replay", "expires after claim", "legacy", "refreshed", "changed token"} {
		t.Run(tc, func(t *testing.T) {
			ctx := context.Background()
			h := newPushLeaseHarness(t)
			relay := &rejectingRelay{t: t, accepted: "fresh.capability", rejectCode: "unauthorized"}
			if tc == "disabled replay" {
				relay.rejectCode = relayCodeDeploymentDisabled
			}
			rejected := tc == "rejected replay" || tc == "disabled replay"
			sender, store := newRejectedCredentialSender(t, relay)
			h.sender.settings = sender.settings
			calls := 0
			h.relay = func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == relayRegisterPath {
					return relay.roundTrip(req)
				}
				calls++
				if calls == 1 {
					return nil, errors.New("lost response")
				}
				if rejected {
					return relay.roundTrip(req)
				}
				return relayResponse(200, "{}"), nil
			}
			claim := h.claim(t, h.prefix+"-lost")
			if row := h.sender.processAttempt(ctx, claim); row == nil || row.Outcome != PushOutcomeRetrying || calls != 1 {
				t.Fatalf("first send = %+v calls %d", row, calls)
			}
			if tc == "replacement" {
				store.values[SettingPushRelayDeploymentID] = "replacement"
				h.sender.settings = NewSettings(store)
			}
			if tc == "refreshed" || tc == "changed token" {
				token := strings.Repeat("a", 64)
				if tc == "changed token" {
					token = strings.Repeat("b", 64)
				}
				_, err := h.repo.UpsertApple(ctx, ApplePushDeviceRegistration{
					UserID: h.account, ProfileID: "default", DeviceID: h.prefix + "-phone", APNsToken: token,
					APNsEnvironment: APNsEnvironmentSandbox, APNsTopic: ApplePushTopicSilo, PushMode: PushModePrivatePush,
				}, h.sender.cipher)
				if err != nil {
					t.Fatal(err)
				}
			}
			// A newer delivery recorded a failure on the current registration.
			failureAt := h.seedDeviceFailure(t)
			retry := h.reclaimLostPush(t, claim.ID, tc)
			result := h.sender.processAttempt(ctx, retry)
			wantDelivery := tc == "same" || tc == "refreshed"
			h.checkRetryDeviceHistory(t, failureAt, tc == "same")
			if wantDelivery {
				if result == nil || result.Outcome != PushOutcomeDelivered || calls != 2 {
					t.Fatalf("same ledger result %+v calls %d", result, calls)
				}
				return
			}
			want := 1
			if rejected {
				want = 2
			}
			if calls != want || result == nil || result.Outcome != PushOutcomeFailed || result.UpstreamReason == nil || *result.UpstreamReason != "delivery_unknown" {
				t.Fatalf("result %+v calls %d want unknown after %d", result, calls, want)
			}
		})
	}
}

func (h *pushLeaseHarness) reclaimLostPush(t *testing.T, id, scenario string) PushDeliveryAttempt {
	t.Helper()
	ctx := t.Context()
	update := "next_retry_at=now()-interval '1 second'"
	if scenario == "legacy" {
		update += ", attempt_number=0, relay_owner=NULL, relay_started_at=NULL"
	}
	if _, err := h.pool.Exec(ctx, "UPDATE push_delivery_attempts SET "+update+" WHERE id=$1", id); err != nil {
		t.Fatal(err)
	}
	rows, err := h.repo.ClaimDuePushAttempts(ctx, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("reclaim %v: %v", rows, err)
	}
	if scenario == "expires after claim" {
		// The preflight check passed. The reservation must still reject a late send.
		if _, err := h.pool.Exec(ctx, `UPDATE push_delivery_attempts SET relay_started_at=now()-interval '24 hours' WHERE id=$1`, id); err != nil {
			t.Fatal(err)
		}
	}
	return rows[0]
}

func (h *pushLeaseHarness) seedDeviceFailure(t *testing.T) time.Time {
	t.Helper()
	var failureAt time.Time
	if err := h.pool.QueryRow(t.Context(), `UPDATE push_devices SET last_failure_code='newer', last_failure_at=now()
		WHERE id=$1 RETURNING last_failure_at`, h.device.ID).Scan(&failureAt); err != nil {
		t.Fatal(err)
	}
	return failureAt
}

func (h *pushLeaseHarness) checkRetryDeviceHistory(t *testing.T, failureAt time.Time, delivered bool) {
	t.Helper()
	var code *string
	var failedAt *time.Time
	if err := h.pool.QueryRow(t.Context(), `SELECT last_failure_code, last_failure_at FROM push_devices WHERE id=$1`, h.device.ID).Scan(&code, &failedAt); err != nil {
		t.Fatal(err)
	}
	if delivered {
		if code != nil || failedAt != nil {
			t.Fatal("accepted retry left a stale failure on the matching registration")
		}
		return
	}
	if code == nil || *code != "newer" || failedAt == nil || !failedAt.Equal(failureAt) {
		t.Fatal("replay changed the failure history of the current registration")
	}
}

// A gateway or limiter can answer the last replay before the relay looks
// up the first POST. Only a ledger response can settle that submission.
func TestPushFinalReplayEvidenceDB(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		body       string
		wantReason string
	}{
		{"ingress limited", 429, `{"error":{"code":"ingress_rate_limited","message":"request rate exceeded","request_id":"refused"}}`, "delivery_unknown"},
		{"gateway timeout", 504, "Gateway Timeout", "delivery_unknown"},
		{"still dispatching", 425, `{"error":{"code":"idempotency_in_progress"}}`, "delivery_unknown"},
		{"provider limited", 429, `{"error":{"code":"upstream_rate_limited"}}`, "upstream_rate_limited"},
		{"payload mismatch", 422, `{"error":{"code":"idempotency_key_reuse"}}`, "delivery_unknown"},
		{"provider rejected", 422, `{"error":{"code":"apns_rejected","provider_reason":"ExpiredToken"}}`, "apns_rejected"},
		{"accepted", 200, `{"status":"accepted","request_id":"original"}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := newPushLeaseHarness(t)
			claim := h.claim(t, h.prefix+"-last-replay")
			calls := 0
			h.relay = func(*http.Request) (*http.Response, error) {
				calls++
				if calls == 1 {
					return nil, errors.New("lost first response")
				}
				return relayResponse(tc.status, tc.body), nil
			}
			if first := h.sender.processAttempt(ctx, claim); first == nil || first.Outcome != PushOutcomeRetrying {
				t.Fatalf("lost first response: %+v", first)
			}
			if _, err := h.pool.Exec(ctx, `UPDATE push_delivery_attempts SET attempt_number=$2 WHERE id=$1`, claim.ID, pushMaxAttempts-1); err != nil {
				t.Fatal(err)
			}
			failureAt := h.seedDeviceFailure(t)
			row := h.sender.processAttempt(ctx, h.reclaimLostPush(t, claim.ID, ""))
			if calls != 2 || row == nil || row.NextRetryAt != nil {
				t.Fatalf("final replay: %d POSTs, row %+v", calls, row)
			}
			if tc.wantReason == "" {
				if row.Outcome != PushOutcomeDelivered || row.RelayRequestID == nil || *row.RelayRequestID != "original" {
					t.Fatalf("lost ledger acceptance: %+v", row)
				}
				h.checkRetryDeviceHistory(t, failureAt, true)
				return
			}
			if row.Outcome != PushOutcomeFailed || row.UpstreamReason == nil || *row.UpstreamReason != tc.wantReason {
				t.Errorf("expected terminal %s, got %+v", tc.wantReason, row)
			}
			if tc.name == "ingress limited" {
				h.checkRelayErrorCode(t, claim.ID, "ingress_rate_limited")
				if row.UpstreamStatus == nil || *row.UpstreamStatus != 429 || row.RelayRequestID == nil || *row.RelayRequestID != "refused" {
					t.Error("lost the refusal status or request ID")
				}
				if row.FailureMessage == nil || !strings.Contains(*row.FailureMessage, "ingress_rate_limited") || !strings.Contains(*row.FailureMessage, "request rate exceeded") {
					t.Error("lost the refusal code or message")
				}
			}
			if tc.wantReason == "apns_rejected" {
				device, _, err := h.repo.getPushDeviceByID(ctx, h.device.ID)
				if err != nil || device == nil || device.Enabled {
					t.Fatalf("provider rejection did not retire the matching registration: %v", err)
				}
				return
			}
			h.checkRetryDeviceHistory(t, failureAt, false)
		})
	}
}

func (h *pushLeaseHarness) checkRelayErrorCode(t *testing.T, id, code string) {
	t.Helper()
	var stored *string
	if err := h.pool.QueryRow(t.Context(), `SELECT relay_error_code FROM push_delivery_attempts WHERE id=$1`, id).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored == nil || *stored != code {
		t.Errorf("attempt lost the relay error code %q", code)
	}
}

// A phone registered again under another profile, or another account's profile
// of the same ID, no longer gets the old owner's queued push.
func TestPushReassignedBeforeReplayDB(t *testing.T) {
	h := newPushLeaseHarness(t)
	h.relay = func(*http.Request) (*http.Response, error) {
		t.Error("the old owner's push was sent")
		return relayResponse(http.StatusOK, "{}"), nil
	}
	_, other := seedPushScopeAccounts(t, h.pool, h.prefix+"-other")
	for name, owner := range map[string]struct {
		account int
		profile string
	}{
		"profile": {h.account, "sibling"},
		"account": {other, "default"},
	} {
		attempt := h.claim(t, h.prefix+"-"+name)
		if _, err := h.pool.Exec(t.Context(), `UPDATE push_devices SET user_id=$2, profile_id=$3 WHERE id=$1`, h.device.ID, owner.account, owner.profile); err != nil {
			t.Fatal(err)
		}
		row := h.sender.processAttempt(t.Context(), attempt)
		if row == nil || row.Outcome != PushOutcomeFailed || row.UpstreamReason == nil || *row.UpstreamReason != "device_reassigned" {
			t.Fatalf("%s: %+v, want the push failed as device_reassigned", name, row)
		}
	}
}
