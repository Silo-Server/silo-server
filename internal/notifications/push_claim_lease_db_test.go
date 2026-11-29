package notifications

import (
	"context"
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
		VALUES ($1, $1, $2, 'delivery', 'silo_relay', 'apple', 0, 'pending')`, id, h.device.ID); err != nil {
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

// Every relay request a send makes, credential recovery and capability
// retries included, runs under a deadline that ends inside the claim's lease
// with time left to record the result (#4593 review).
func TestPushSendRunsInsideTheClaimLeaseDB(t *testing.T) {
	h := newPushLeaseHarness(t)
	var deadline time.Time
	h.relay = func(r *http.Request) (*http.Response, error) {
		deadline, _ = r.Context().Deadline()
		return relayResponse(http.StatusOK, `{"request_id":"relay-request","status":"accepted"}`), nil
	}
	attempt := h.claim(t, h.prefix+"-deadline")
	h.sender.processAttempt(context.Background(), attempt)
	if deadline.IsZero() {
		t.Fatal("relay request had no deadline")
	}
	if latest := attempt.claimedAt.Add(webhookClaimLease - pushFinalizeMargin); deadline.After(latest.Add(time.Second)) {
		t.Fatalf("relay request deadline %s, want no later than %s (the lease less the finalize margin)", deadline, latest)
	}
}

// wake queues a profile set wake that reaches the harness's device, and
// returns its attempt as the wake hands it to the sender: in flight
// (retrying, no next_retry_at), unclaimed by any sweep, and claimed by the
// wake itself.
func (h *pushLeaseHarness) wake(t *testing.T) PushDeliveryAttempt {
	t.Helper()
	t.Cleanup(func() {
		_, _ = h.pool.Exec(context.Background(), `DELETE FROM push_profile_set_wakes WHERE user_id = $1`, h.account)
	})
	sendNow, err := h.repo.EnqueueProfileSetWake(context.Background(), h.account, []string{PushPlatformApple}, nil, nil)
	if err != nil || len(sendNow) != 1 {
		t.Fatalf("wake = %v, %v; want one attempt for the harness's device", sendNow, err)
	}
	return sendNow[0]
}

// A profile set wake's row is never claimed by a sweep; the wake that wrote
// it sends it under its own claim. Regression: the claim lease skipped every
// wake (no claim time) and the claim fence refused its NULL next_retry_at,
// so no wake reached a phone and none was recorded.
func TestPushWakeIsSentAndRecordedUnderItsOwnClaimDB(t *testing.T) {
	h := newPushLeaseHarness(t)
	var sends atomic.Int32
	h.relay = func(*http.Request) (*http.Response, error) {
		sends.Add(1)
		return relayResponse(http.StatusOK, `{"request_id":"relay-request","status":"accepted"}`), nil
	}
	attempt := h.wake(t)
	updated := h.sender.processAttempt(context.Background(), attempt)
	if sends.Load() != 1 || updated == nil || updated.Outcome != PushOutcomeDelivered {
		t.Fatalf("sends = %d, recorded %+v; want one send recorded delivered", sends.Load(), updated)
	}
	var success *time.Time
	if err := h.pool.QueryRow(context.Background(), `SELECT last_success_at FROM push_devices WHERE id = $1`, h.device.ID).Scan(&success); err != nil {
		t.Fatal(err)
	}
	if success == nil {
		t.Fatal("device last_success_at is unset after a delivered wake")
	}
}

// A wake send that finishes after retention already failed its row records
// nothing: matching a wake's NULL next_retry_at leaves the outcome guard in
// force. Regression: a late result overwriting the retired row, or marking
// the device as failing.
func TestPushWakeFinalizeAfterRetentionIsRefusedDB(t *testing.T) {
	h := newPushLeaseHarness(t)
	attempt := h.wake(t)
	ctx := context.Background()
	if _, err := h.pool.Exec(ctx, `UPDATE push_delivery_attempts SET created_at = created_at - $2::interval WHERE id = $1`,
		attempt.ID, profileSetWakeStale+time.Minute); err != nil {
		t.Fatal(err)
	}
	if _, err := h.repo.RetireProfileSetWakes(ctx); err != nil {
		t.Fatal(err)
	}
	failure := &pushDeviceFailure{deviceID: h.device.ID, code: "late_send"}
	updated, err := h.repo.FinalizePushAttempt(ctx, attempt, PushOutcomeFailed, 1, "", nil, "late", "late", nil, failure)
	if err != nil || updated != nil {
		t.Fatalf("late finalize = %+v, %v; want nothing recorded", updated, err)
	}
	var failureCode *string
	outcome, attemptNumber, _ := h.attempt(t, attempt.ID)
	if err := h.pool.QueryRow(ctx, `SELECT last_failure_code FROM push_devices WHERE id = $1`, h.device.ID).Scan(&failureCode); err != nil {
		t.Fatal(err)
	}
	if outcome != PushOutcomeFailed || attemptNumber != 0 || failureCode != nil {
		t.Fatalf("after the late finalize: outcome %q, attempt %d, device failure %v; want the retired row and device untouched",
			outcome, attemptNumber, failureCode)
	}
}

// A claimed attempt still records only under its own lease: a finalize
// naming another next_retry_at, NULL included, is refused. Regression: the
// fence that lets a wake's NULL match also letting a NULL or stale claim
// overwrite a reclaimed attempt.
func TestPushClaimedFinalizeNeedsItsOwnLeaseDB(t *testing.T) {
	h := newPushLeaseHarness(t)
	claimed := h.claim(t, h.prefix+"-fence")
	later := claimed.NextRetryAt.Add(time.Second)
	ctx := context.Background()
	for name, other := range map[string]*time.Time{"null": nil, "another lease": &later} {
		stale := claimed
		stale.NextRetryAt = other
		if updated, err := h.repo.FinalizePushAttempt(ctx, stale, PushOutcomeDelivered, 1, "", nil, "", "", nil, nil); err != nil || updated != nil {
			t.Fatalf("%s: finalize = %+v, %v; want refused", name, updated, err)
		}
		if outcome, attemptNumber, _ := h.attempt(t, claimed.ID); outcome != PushOutcomeRetrying || attemptNumber != 0 {
			t.Fatalf("%s: outcome %q, attempt %d; want the claim untouched", name, outcome, attemptNumber)
		}
	}
	if updated, err := h.repo.FinalizePushAttempt(ctx, claimed, PushOutcomeDelivered, 1, "", nil, "", "", nil, nil); err != nil || updated == nil {
		t.Fatalf("finalize under the claim = %+v, %v; want it recorded", updated, err)
	}
}
