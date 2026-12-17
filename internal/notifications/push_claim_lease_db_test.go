package notifications

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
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

// The lease can expire before the retry sweep replaces the claim. Its
// timestamp still matches, but a late rejection must not retire the device.
func TestPushExpiredClaimCannotFinalizeDB(t *testing.T) {
	ctx := t.Context()
	h := newPushLeaseHarness(t)
	claim := h.claim(t, h.prefix+"-expired")
	if err := h.pool.QueryRow(ctx, `UPDATE push_delivery_attempts
		SET next_retry_at = clock_timestamp() - interval '1 second'
		WHERE id = $1 RETURNING next_retry_at`, claim.ID).Scan(&claim.NextRetryAt); err != nil {
		t.Fatal(err)
	}
	resp := relayResponse(422, `{"error":{"code":"apns_rejected","provider_reason":"ExpiredToken"}}`)
	defer func() { _ = resp.Body.Close() }()
	rejection := relaySendFailure(resp, h.device)
	updated, err := h.repo.FinalizePushAttempt(ctx, claim, PushOutcomeFailed, rejection, nil)
	if err != nil || updated != nil {
		t.Errorf("expired claim recorded a result: updated=%t, err=%v", updated != nil, err)
	}
	device, _, err := h.repo.getPushDeviceByID(ctx, h.device.ID)
	if err != nil || device == nil || !device.Enabled || device.LastFailureCode != nil {
		t.Errorf("expired claim changed the registration: %v", err)
	}
	rows, err := h.repo.ClaimDuePushAttempts(ctx, 1)
	if err != nil || len(rows) != 1 || rows[0].ID != claim.ID || rows[0].AttemptNumber != claim.AttemptNumber {
		t.Fatalf("expired attempt no longer eligible for reclaim: %v, %v", rows, err)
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
	failure := &pushDeviceResult{device: h.device, code: "late_send"}
	updated, err := h.repo.FinalizePushAttempt(ctx, attempt, PushOutcomeFailed, pushSendResult{UpstreamReason: "late", Message: "late", deviceResult: failure}, nil)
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
		if updated, err := h.repo.FinalizePushAttempt(ctx, stale, PushOutcomeDelivered, pushSendResult{OK: true}, nil); err != nil || updated != nil {
			t.Fatalf("%s: finalize = %+v, %v; want refused", name, updated, err)
		}
		if outcome, attemptNumber, _ := h.attempt(t, claimed.ID); outcome != PushOutcomeRetrying || attemptNumber != 0 {
			t.Fatalf("%s: outcome %q, attempt %d; want the claim untouched", name, outcome, attemptNumber)
		}
	}
	if updated, err := h.repo.FinalizePushAttempt(ctx, claimed, PushOutcomeDelivered, pushSendResult{OK: true}, nil); err != nil || updated == nil {
		t.Fatalf("finalize under the claim = %+v, %v; want it recorded", updated, err)
	}
}

// A retryable relay response may arrive with only the finalization margin
// left. Model a busy pool that can grant one connection during that time.
func TestPushRetryRecordsWithOneConnectionDB(t *testing.T) {
	ctx := t.Context()
	h := newPushLeaseHarness(t)
	claim := h.claim(t, h.prefix+"-busy")
	var replied atomic.Bool
	var acquisitions atomic.Int32
	config := h.pool.Config()
	config.PrepareConn = func(context.Context, *pgx.Conn) (bool, error) {
		if replied.Load() && acquisitions.Add(1) > 1 {
			return true, context.DeadlineExceeded
		}
		return true, nil
	}
	pool, err := pgxpool.NewWithConfig(ctx, config)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()
	h.sender.devices = NewPushDeviceRepository(pool)
	h.relay = func(*http.Request) (*http.Response, error) {
		replied.Store(true)
		resp := relayResponse(429, `{"error":{"code":"upstream_rate_limited","request_id":"busy"}}`)
		resp.Header.Set("Retry-After", "180")
		return resp, nil
	}
	row := h.sender.processAttempt(ctx, claim)
	if row == nil || row.Outcome != PushOutcomeRetrying || row.AttemptNumber != 1 || row.NextRetryAt == nil ||
		row.NextRetryAt.Before(row.AttemptedAt.Add(180*time.Second)) || row.RelayRequestID == nil || *row.RelayRequestID != "busy" {
		t.Fatalf("could not record the refusal and retry with one connection: %+v", row)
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

// Device lookup precedes credential preparation and the server ID lookup.
// Register again in that gap to exercise the check at the relay reservation.
func TestPushDestinationDuringIdentityLookupDB(t *testing.T) {
	for _, tc := range []struct {
		name     string
		replay   bool
		newToken string
		want     string
	}{
		{"changed before first submission", false, "b", "device_changed"},
		{"changed before replay", true, "b", "delivery_unknown"},
		{"same token before replay", true, "a", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := newPushLeaseHarness(t)
			claim := h.claim(t, h.prefix+"-destination")
			posts := 0
			h.relay = func(*http.Request) (*http.Response, error) {
				posts++
				if tc.replay && posts == 1 {
					return nil, errors.New("lost reply")
				}
				return relayResponse(200, "{}"), nil
			}
			h.sender.serverID = func(context.Context) (string, error) { return "server", nil }
			if tc.replay {
				h.sender.processAttempt(ctx, claim)
				claim = h.reclaimLostPush(t, claim.ID, "")
			}
			before := posts
			var failureAt time.Time
			h.sender.serverID = func(ctx context.Context) (string, error) {
				_, err := h.repo.UpsertApple(ctx, ApplePushDeviceRegistration{
					UserID: h.account, ProfileID: "default", DeviceID: h.device.DeviceID, APNsToken: strings.Repeat(tc.newToken, 64),
					APNsEnvironment: APNsEnvironmentSandbox, APNsTopic: ApplePushTopicSilo, PushMode: PushModePrivatePush,
				}, h.sender.cipher)
				if err != nil {
					t.Fatal(err)
				}
				failureAt = h.seedDeviceFailure(t)
				return "server", nil
			}
			row := h.sender.processAttempt(ctx, claim)
			if tc.want == "" {
				if row == nil || row.Outcome != PushOutcomeDelivered || posts != before+1 {
					t.Fatalf("same token replay: %+v, POSTs %d", row, posts-before)
				}
			} else if row == nil || row.Outcome != PushOutcomeFailed || row.UpstreamReason == nil || *row.UpstreamReason != tc.want || posts != before {
				t.Fatalf("expected %s and no stale POST, got %+v and %d POSTs", tc.want, row, posts-before)
			}
			h.checkRetryDeviceHistory(t, failureAt, false)
		})
	}
}

// A cached provider reply describes the registration used by the first POST.
// Refreshing a token can leave both the device ID and the destination unchanged.
func TestPushCachedFCMRejectionDB(t *testing.T) {
	ctx := t.Context()
	h := newPushLeaseHarness(t)
	register := func() *PushDevice {
		t.Helper()
		device, err := registerLegacyMobile(t, h.repo, PushPlatformAndroid, h.account, "default", h.prefix+"-android", PushModePrivatePush)
		if err != nil {
			t.Fatal(err)
		}
		return device
	}
	h.device = register()
	claim := h.claim(t, h.prefix+"-cached")
	calls := 0
	h.relay = func(r *http.Request) (*http.Response, error) {
		if r.URL.Path != relayFcmSendPath || r.Header.Get("Idempotency-Key") != claim.ID {
			t.Fatal("expected the same FCM attempt")
		}
		calls++
		if calls == 1 {
			return nil, errors.New("lost rejection")
		}
		return relayResponse(422, `{"error":{"code":"fcm_rejected","provider_reason":"UNREGISTERED","device_action":"retire"}}`), nil
	}
	if first := h.sender.processAttempt(ctx, claim); first == nil || first.Outcome != PushOutcomeRetrying {
		t.Fatalf("lost response: %+v", first)
	}
	if refreshed := register(); refreshed.ID != h.device.ID || refreshed.LastSeenAt.Equal(*h.device.LastSeenAt) {
		t.Fatal("expected a refreshed registration on the same device")
	}
	failureAt := h.seedDeviceFailure(t)
	result := h.sender.processAttempt(ctx, h.reclaimLostPush(t, claim.ID, ""))
	if calls != 2 || result == nil || result.Outcome != PushOutcomeFailed || result.UpstreamReason == nil || *result.UpstreamReason != "fcm_rejected" {
		t.Fatalf("cached rejection: %+v after %d POSTs", result, calls)
	}
	device, _, err := h.repo.getPushDeviceByID(ctx, h.device.ID)
	if err != nil || device == nil || !device.Enabled {
		t.Errorf("cached rejection retired the refreshed registration: %v", err)
	}
	h.checkRetryDeviceHistory(t, failureAt, false)
}

func TestPushReassignedBeforeReplayDB(t *testing.T) {
	ctx := t.Context()
	h := newPushLeaseHarness(t)
	claim := h.claim(t, h.prefix+"-reassigned")
	calls := 0
	h.relay = func(*http.Request) (*http.Response, error) {
		calls++
		return nil, errors.New("lost response")
	}
	if first := h.sender.processAttempt(ctx, claim); first == nil || first.Outcome != PushOutcomeRetrying {
		t.Fatalf("lost response: %+v", first)
	}
	fresh := h.claim(t, h.prefix+"-unsent")
	if _, err := h.pool.Exec(ctx, `UPDATE push_devices SET profile_id='sibling' WHERE id=$1`, h.device.ID); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		attempt PushDeliveryAttempt
		reason  string
	}{
		{fresh, "device_reassigned"},
		{h.reclaimLostPush(t, claim.ID, ""), "delivery_unknown"},
	} {
		row := h.sender.processAttempt(ctx, tc.attempt)
		if calls != 1 || row == nil || row.Outcome != PushOutcomeFailed || row.UpstreamReason == nil || *row.UpstreamReason != tc.reason {
			t.Fatalf("expected %s without another POST, got %+v after %d POSTs", tc.reason, row, calls)
		}
	}
}

func TestPushRetirementMatchesRegistrationDB(t *testing.T) {
	for _, tc := range []string{"expired", "replaced", "success"} {
		t.Run(tc, func(t *testing.T) {
			h := newPushLeaseHarness(t)
			h.relay = func(r *http.Request) (*http.Response, error) {
				if tc != "expired" {
					if _, err := h.pool.Exec(r.Context(), "UPDATE push_devices SET last_seen_at=clock_timestamp(), last_failure_code='new' WHERE id=$1", h.device.ID); err != nil {
						t.Fatal(err)
					}
				}
				if tc == "success" {
					return relayResponse(200, "{}"), nil
				}
				return relayResponse(422, `{"error":{"code":"apns_rejected","message":"changed prose","provider_reason":"ExpiredToken","device_action":"retire"}}`), nil
			}
			h.sender.processAttempt(context.Background(), h.claim(t, h.prefix+"-device"))
			var enabled bool
			var code *string
			if err := h.pool.QueryRow(context.Background(), "SELECT enabled, last_failure_code FROM push_devices WHERE id=$1", h.device.ID).Scan(&enabled, &code); err != nil {
				t.Fatal(err)
			}
			if enabled != (tc != "expired") || (enabled && (code == nil || *code != "new")) {
				t.Fatalf("enabled %t, code %v", enabled, code)
			}
		})
	}
}

func TestPushRetryAfterRejectedFirstSubmissionDB(t *testing.T) {
	h := newPushLeaseHarness(t)
	ctx := context.Background()
	relay := &rejectingRelay{t: t, accepted: "fresh.capability", rejectCode: "unauthorized"}
	sender, store := newRejectedCredentialSender(t, relay)
	h.sender.settings = sender.settings
	h.sender.lastRelayReplacement = h.sender.now() // Simulate the replacement cooldown.
	h.relay = relay.roundTrip
	claim := h.claim(t, h.prefix+"-rejected")
	if row := h.sender.processAttempt(ctx, claim); row == nil || row.Outcome != PushOutcomeRetrying {
		t.Fatalf("first attempt %+v", row)
	}
	store.values[SettingPushRelayDeploymentID] = "deployment-fresh"
	store.values[SettingPushRelayAPIKey] = relay.accepted
	h.sender.settings = NewSettings(store)
	if _, err := h.pool.Exec(ctx, "UPDATE push_delivery_attempts SET next_retry_at=now()-interval '1 second' WHERE id=$1", claim.ID); err != nil {
		t.Fatal(err)
	}
	rows, err := h.repo.ClaimDuePushAttempts(ctx, 1)
	if err != nil || len(rows) != 1 {
		t.Fatalf("reclaimed %v: %v", rows, err)
	}
	if row := h.sender.processAttempt(ctx, rows[0]); row == nil || row.Outcome != PushOutcomeDelivered || len(relay.sendAuth) != 2 {
		t.Fatalf("retry %+v sends %d", row, len(relay.sendAuth))
	}
}

func TestPushAdoptsAdminReplacementOnFirstRejectionDB(t *testing.T) {
	h := newPushLeaseHarness(t)
	relay := &rejectingRelay{t: t, accepted: "admin.capability", rejectCode: relayCodeDeploymentDisabled}
	sender, store := newRejectedCredentialSender(t, relay)
	h.sender.settings = sender.settings
	store.beforeWrite = func(values map[string]string) {
		values[SettingPushRelayDeploymentID] = "deployment-admin"
		values[SettingPushRelayAPIKey] = relay.accepted
	}
	h.relay = relay.roundTrip
	claim := h.claim(t, h.prefix+"-replaced")
	row := h.sender.processAttempt(context.Background(), claim)
	if row == nil || row.Outcome != PushOutcomeDelivered || len(relay.sendAuth) != 2 || relay.registrations != 0 {
		t.Fatalf("result %+v, sends %d, automatic registrations %d", row, len(relay.sendAuth), relay.registrations)
	}
}

// Clearing the credential prevents the next POST. It cannot settle a POST
// that may already have reached the relay before the worker lost its lease.
func TestPushReclaimWithoutRelayCredentialDB(t *testing.T) {
	const unavailable = "relay_credential_unavailable"
	bound, unbound := "bound", ""
	for _, tc := range []struct {
		name        string
		owner       *string
		age         string
		completed   int
		wantOutcome string
		wantReason  string
	}{
		{"legacy", nil, "", 0, PushOutcomeFailed, "delivery_unknown"},
		{"expired", &bound, "24 hours", 1, PushOutcomeFailed, "delivery_unknown"},
		{"recoverable", &bound, "1 minute", 1, PushOutcomeRetrying, unavailable},
		{"exhausted", &bound, "1 minute", pushMaxAttempts - 1, PushOutcomeFailed, "delivery_unknown"},
		{"never sent", &unbound, "", pushMaxAttempts - 1, PushOutcomeFailed, unavailable},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := newPushLeaseHarness(t)
			h.sender.settings = NewSettings(mapSettingReader{SettingPushRelayReregister: "true"})
			h.relay = func(*http.Request) (*http.Response, error) {
				t.Fatal("unexpected relay call after clearing the credential")
				return nil, nil
			}
			claim := h.claim(t, h.prefix+"-cleared")
			if _, err := h.pool.Exec(ctx, `UPDATE push_delivery_attempts
				SET relay_owner=$2, relay_started_at=now()-NULLIF($3, '')::interval,
				    attempt_number=$4, next_retry_at=now()-interval '1 second'
				WHERE id=$1`, claim.ID, tc.owner, tc.age, tc.completed); err != nil {
				t.Fatal(err)
			}
			rows, err := h.repo.ClaimDuePushAttempts(ctx, 1)
			if err != nil || len(rows) != 1 {
				t.Fatalf("reclaim = %v, %v", rows, err)
			}
			row := h.sender.processAttempt(ctx, rows[0])
			if row == nil || row.UpstreamReason == nil {
				t.Fatal("missing durable attempt result")
			}
			if row.Outcome != tc.wantOutcome || *row.UpstreamReason != tc.wantReason {
				t.Fatalf("got %s with %s, want %s with %s", row.Outcome, *row.UpstreamReason, tc.wantOutcome, tc.wantReason)
			}
		})
	}
}

// Credential failures can leave just one try for the first delivery POST.
func TestPushLostFirstReplyOnLastAttemptDB(t *testing.T) {
	ctx := t.Context()
	h := newPushLeaseHarness(t)
	ready := h.sender.settings
	h.sender.settings = NewSettings(mapSettingReader{SettingPushRelayReregister: "true"})
	claim := h.claim(t, h.prefix+"-last")
	for range pushMaxAttempts - 1 {
		row := h.sender.processAttempt(ctx, claim)
		if row == nil || row.Outcome != PushOutcomeRetrying || row.UpstreamReason == nil || *row.UpstreamReason != "relay_credential_unavailable" {
			t.Fatalf("expected a retry before dispatch, got %+v", row)
		}
		claim = h.reclaimLostPush(t, claim.ID, "")
	}

	h.sender.settings = ready
	posts := 0
	h.relay = func(req *http.Request) (*http.Response, error) {
		if req.URL.Path != relayAppleSendPath || req.Header.Get("Idempotency-Key") != claim.ID {
			t.Fatal("unexpected relay request")
		}
		posts++
		return nil, errors.New("lost reply after acceptance")
	}
	row := h.sender.processAttempt(ctx, claim)
	if posts != 1 || row == nil || row.Outcome != PushOutcomeFailed || row.NextRetryAt != nil || row.UpstreamReason == nil {
		t.Fatalf("expected one final POST, got %d and %+v", posts, row)
	}
	if *row.UpstreamReason != "delivery_unknown" {
		t.Fatalf("lost first reply recorded as %s, want delivery_unknown", *row.UpstreamReason)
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
		{"provider unavailable", 503, `{"error":{"code":"upstream_unavailable"}}`, "upstream_unavailable"},
		{"provider auth", 502, `{"error":{"code":"upstream_auth_error"}}`, "upstream_auth_error"},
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

// An unfamiliar 429 can hide a previous acceptance just as an ingress
// limit can. Its code must survive even when the message fills the column.
func TestPushExpiredAdmissionRefusalDB(t *testing.T) {
	for _, code := range []string{"ingress_rate_limited", "other_proxy_limit"} {
		t.Run(code, func(t *testing.T) {
			checkExpiredAdmissionRefusal(t, code)
		})
	}
}

func checkExpiredAdmissionRefusal(t *testing.T, code string) {
	t.Helper()
	ctx := t.Context()
	h := newPushLeaseHarness(t)
	claim := h.claim(t, h.prefix+"-ingress")
	detail := strings.Repeat("x", 252) + "tail"
	posts := 0
	h.relay = func(*http.Request) (*http.Response, error) {
		posts++
		if posts == 1 {
			return nil, errors.New("lost response")
		}
		return relayResponse(429, `{"error":{"code":"`+code+`","request_id":"refused","message":"`+detail+`"}}`), nil
	}
	h.sender.processAttempt(ctx, claim)
	saved := h.sender.processAttempt(ctx, h.reclaimLostPush(t, claim.ID, ""))
	if saved == nil || saved.Outcome != PushOutcomeRetrying || saved.UpstreamReason == nil || *saved.UpstreamReason != code ||
		saved.FailureMessage == nil || *saved.FailureMessage != detail {
		t.Fatalf("missing refusal during backoff: %+v", saved)
	}
	if _, err := h.pool.Exec(ctx, `UPDATE push_delivery_attempts SET relay_started_at=now()-interval '24 hours' WHERE id=$1`, claim.ID); err != nil {
		t.Fatal(err)
	}
	failureAt := h.seedDeviceFailure(t)
	row := h.sender.processAttempt(ctx, h.reclaimLostPush(t, claim.ID, ""))
	if posts != 2 || row == nil || row.Outcome != PushOutcomeFailed || row.NextRetryAt != nil ||
		row.UpstreamReason == nil || *row.UpstreamReason != "delivery_unknown" {
		t.Fatalf("expected unknown without another POST: %+v, POSTs %d", row, posts)
	}
	if row.UpstreamStatus == nil || *row.UpstreamStatus != 429 || row.RelayRequestID == nil || *row.RelayRequestID != "refused" ||
		row.FailureMessage == nil || *row.FailureMessage != detail {
		t.Error("local expiry changed the stored refusal")
	}
	h.checkRelayErrorCode(t, claim.ID, code)
	h.checkRetryDeviceHistory(t, failureAt, false)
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

// A provider refusal settles all earlier submissions. A later worker can
// keep that answer only if its own request never reached dispatch.
func TestPushProviderRefusalAcrossClaimsDB(t *testing.T) {
	for _, tc := range []struct {
		name   string
		reason string
		posts  int
	}{
		{"expired", "upstream_unavailable", 1},
		{"limited", "upstream_unavailable", pushMaxAttempts},
		{"identity unavailable", "upstream_unavailable", pushMaxAttempts},
		{"lost", "delivery_unknown", pushMaxAttempts},
		{"interrupted", "delivery_unknown", pushMaxAttempts + 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := newPushLeaseHarness(t)
			claim := h.claim(t, h.prefix+"-refusal")
			posts := 0
			if tc.name == "identity unavailable" {
				h.sender.serverID = func(context.Context) (string, error) {
					if posts != 0 {
						return "", errors.New("identity unavailable")
					}
					return "server", nil
				}
			}
			detail := strings.Repeat("x", 252) + "tail"
			h.relay = func(*http.Request) (*http.Response, error) {
				posts++
				if posts == 1 {
					return relayResponse(503, `{"error":{"code":"upstream_unavailable","message":"`+detail+`","request_id":"provider"}}`), nil
				}
				if tc.name == "identity unavailable" {
					return relayResponse(422, `{"error":{"code":"idempotency_key_reuse"}}`), nil
				}
				if posts == 2 && tc.name == "lost" {
					return nil, errors.New("lost reply")
				}
				return relayResponse(429, `{"error":{"code":"ingress_rate_limited","message":"slow down","request_id":"ingress"}}`), nil
			}
			if first := h.sender.processAttempt(ctx, claim); first == nil || first.Outcome != PushOutcomeRetrying {
				t.Fatalf("expected provider backoff: %+v", first)
			}
			if tc.name == "expired" {
				if _, err := h.pool.Exec(ctx, `UPDATE push_delivery_attempts SET relay_started_at=now()-interval '24 hours' WHERE id=$1`, claim.ID); err != nil {
					t.Fatal(err)
				}
			}
			if tc.name == "interrupted" {
				// Stop after a second POST but before the worker saves any result.
				retry := h.reclaimLostPush(t, claim.ID, "")
				if got := h.sender.send(ctx, retry, h.device, strings.Repeat("a", 64)); got.HTTPStatus != 429 || posts != 2 {
					t.Fatal("second submission did not reach the relay")
				}
			}
			failureAt := h.seedDeviceFailure(t)
			var row *PushDeliveryAttempt
			for range pushMaxAttempts - 1 {
				row = h.sender.processAttempt(ctx, h.reclaimLostPush(t, claim.ID, ""))
				if row == nil || row.Outcome != PushOutcomeRetrying {
					break
				}
			}
			if row == nil || row.Outcome != PushOutcomeFailed || row.UpstreamReason == nil || row.NextRetryAt != nil {
				t.Fatalf("expected terminal attempt, got %+v", row)
			}
			h.checkRetryDeviceHistory(t, failureAt, false)
			if *row.UpstreamReason != tc.reason || posts != tc.posts {
				t.Fatalf("got %s after %d POSTs, want %s after %d", *row.UpstreamReason, posts, tc.reason, tc.posts)
			}
			if tc.reason == "upstream_unavailable" {
				checkStoredProviderRefusal(t, row, detail)
			}
		})
	}
}

func checkStoredProviderRefusal(t *testing.T, row *PushDeliveryAttempt, detail string) {
	t.Helper()
	if row.UpstreamStatus == nil || *row.UpstreamStatus != 503 || row.RelayRequestID == nil || *row.RelayRequestID != "provider" {
		t.Error("lost the provider status or request ID")
	}
	if row.FailureMessage == nil || *row.FailureMessage != detail {
		t.Error("lost the provider message")
	}
}

// A sender ahead of PostgreSQL must not strand a retry that fits. A sender
// behind it must not retry early or wait past the original key's lifetime.
func TestPushRetryFitsOriginalWindowDB(t *testing.T) {
	for _, tc := range []struct {
		name      string
		skew      time.Duration
		elapsed   time.Duration
		wantRetry bool
	}{
		{"ahead", 24 * time.Hour, time.Hour, true},
		{"behind", -24 * time.Hour, time.Hour, true},
		{"two long waits", -24 * time.Hour, 12 * time.Hour, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := newPushLeaseHarness(t)
			claim := h.claim(t, h.prefix+"-wait")
			wait := tc.elapsed
			h.relay = func(*http.Request) (*http.Response, error) {
				resp := relayResponse(429, `{"error":{"code":"upstream_rate_limited"}}`)
				resp.Header.Set("Retry-After", strconv.Itoa(int(wait/time.Second)))
				return resp, nil
			}
			first := h.sender.processAttempt(ctx, claim)
			if first == nil || first.Outcome != PushOutcomeRetrying || first.NextRetryAt == nil {
				t.Fatalf("expected the first retry, got %+v", first)
			}
			var before time.Time
			if err := h.pool.QueryRow(ctx, `UPDATE push_delivery_attempts
				SET relay_started_at = relay_started_at - $2::interval
				WHERE id=$1 RETURNING clock_timestamp()`, claim.ID, tc.elapsed).Scan(&before); err != nil {
				t.Fatal(err)
			}
			wait = 12 * time.Hour
			h.sender.now = func() time.Time { return before.Add(tc.skew) }
			last := h.sender.processAttempt(ctx, h.reclaimLostPush(t, claim.ID, ""))
			if last == nil || last.UpstreamReason == nil || *last.UpstreamReason != "upstream_rate_limited" {
				t.Fatalf("lost provider refusal: %+v", last)
			}
			if !tc.wantRetry {
				if last.Outcome != PushOutcomeFailed || last.NextRetryAt != nil {
					t.Errorf("scheduled a retry past the original deadline: %v", last.NextRetryAt)
				}
				return
			}
			var after time.Time
			if err := h.pool.QueryRow(ctx, "SELECT clock_timestamp()").Scan(&after); err != nil {
				t.Fatal(err)
			}
			if last.Outcome != PushOutcomeRetrying || last.NextRetryAt == nil ||
				last.NextRetryAt.Before(before.Add(wait)) || last.NextRetryAt.After(after.Add(wait)) {
				t.Fatalf("expected a 12 hour wait on the database clock, got %s at %v", last.Outcome, last.NextRetryAt)
			}
		})
	}
}

// Absolute dates let the relay request a retry exactly at the stored
// cutoff. At that point an ingress refusal cannot settle a lost POST.
func TestPushRetryDateAtReplayDeadlineDB(t *testing.T) {
	ctx := t.Context()
	h := newPushLeaseHarness(t)
	claim := h.claim(t, h.prefix+"-date")
	var date time.Time
	h.relay = func(*http.Request) (*http.Response, error) {
		if date.IsZero() {
			return nil, errors.New("lost response")
		}
		resp := relayResponse(429, `{"error":{"code":"ingress_rate_limited","request_id":"refused"}}`)
		resp.Header.Set("Retry-After", date.Format(http.TimeFormat))
		return resp, nil
	}
	if first := h.sender.processAttempt(ctx, claim); first == nil || first.Outcome != PushOutcomeRetrying {
		t.Fatalf("lost response: %+v", first)
	}
	var start time.Time
	if err := h.pool.QueryRow(ctx, `UPDATE push_delivery_attempts
		SET relay_started_at = date_trunc('second', clock_timestamp()) - interval '22 hours'
		WHERE id=$1 RETURNING relay_started_at`, claim.ID).Scan(&start); err != nil {
		t.Fatal(err)
	}
	deadline := start.UTC().Add(23*time.Hour + 55*time.Minute)
	date = deadline.Add(-time.Second)
	row := h.sender.processAttempt(ctx, h.reclaimLostPush(t, claim.ID, ""))
	if row == nil || row.Outcome != PushOutcomeRetrying || row.NextRetryAt == nil || !row.NextRetryAt.Equal(date) {
		t.Fatalf("expected retry just before expiry, got %+v", row)
	}
	date = deadline
	row = h.sender.processAttempt(ctx, h.reclaimLostPush(t, claim.ID, ""))
	if row == nil || row.Outcome != PushOutcomeFailed || row.NextRetryAt != nil || row.UpstreamReason == nil ||
		*row.UpstreamReason != "delivery_unknown" || row.RelayRequestID == nil || *row.RelayRequestID != "refused" {
		t.Fatalf("expected unresolved delivery at expiry, got %+v", row)
	}
}

// A limiter in front of the relay ledger can rule out dispatch of this POST,
// but it says nothing about a previous POST whose response was lost.
func TestPushRetryAfterRelayLimitDB(t *testing.T) {
	for _, tc := range []struct {
		name      string
		code      string
		lostFirst bool
		release   bool
	}{
		{"ingress", "ingress_rate_limited", false, true},
		{"deployment", "deployment_rate_limited", false, true},
		{"device", "device_rate_limited", false, true},
		{"provider", "upstream_rate_limited", false, false},
		{"unrecognized", "rate_limited", false, false},
		{"replay", "ingress_rate_limited", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			h := newPushLeaseHarness(t)
			claim := h.claim(t, h.prefix+"-limited")
			replacementPosts := 0
			loseReply := tc.lostFirst
			h.relay = func(req *http.Request) (*http.Response, error) {
				if req.Header.Get("Idempotency-Key") != claim.ID {
					t.Fatal("retry changed the delivery key")
				}
				if loseReply {
					loseReply = false
					return nil, errors.New("lost response")
				}
				if req.Header.Get("Authorization") == "Bearer replacement" {
					replacementPosts++
					return relayResponse(200, `{"status":"accepted"}`), nil
				}
				resp := relayResponse(429, `{"error":{"code":"`+tc.code+`","request_id":"limited"}}`)
				resp.Header.Set("Retry-After", "180")
				return resp, nil
			}
			if tc.lostFirst {
				h.sender.processAttempt(ctx, claim)
				claim = h.reclaimLostPush(t, claim.ID, "")
			}
			before := time.Now()
			row := h.sender.processAttempt(ctx, claim)
			if row == nil || row.Outcome != PushOutcomeRetrying || row.NextRetryAt == nil || row.NextRetryAt.Before(before.Add(179*time.Second)) {
				t.Fatalf("expected scheduled retry respecting Retry-After, got %+v", row)
			}
			var released bool
			if err := h.pool.QueryRow(ctx, `SELECT relay_owner='' AND relay_started_at IS NULL AND relay_device_seen_at IS NULL
				FROM push_delivery_attempts WHERE id=$1`, claim.ID).Scan(&released); err != nil {
				t.Fatal(err)
			}
			if released != tc.release {
				t.Errorf("released reservation = %t, want %t", released, tc.release)
			}
			h.sender.settings = NewSettings(mapSettingReader{SettingPushRelayDeploymentID: "new", SettingPushRelayAPIKey: "replacement"})
			retry := h.sender.processAttempt(ctx, h.reclaimLostPush(t, claim.ID, ""))
			if tc.release {
				if retry == nil || retry.Outcome != PushOutcomeDelivered || replacementPosts != 1 {
					t.Fatalf("unadmitted push stranded: %+v, replacement POSTs %d", retry, replacementPosts)
				}
				return
			}
			want := "delivery_unknown"
			if tc.code == "upstream_rate_limited" {
				want = tc.code
			}
			if replacementPosts != 0 || retry == nil || retry.Outcome != PushOutcomeFailed || retry.UpstreamReason == nil || *retry.UpstreamReason != want {
				t.Fatalf("want %s without a replacement POST, got %+v, POSTs %d", want, retry, replacementPosts)
			}
			if retry.RelayRequestID == nil || *retry.RelayRequestID != "limited" || retry.UpstreamStatus == nil || *retry.UpstreamStatus != 429 {
				t.Fatal("local stop lost the last refusal")
			}
		})
	}
}
