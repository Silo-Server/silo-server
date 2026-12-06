package blobstore

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/s3client"
)

// ResponseOverrideSettingKey is the machine-managed server_settings row that
// records, per storage fingerprint, whether the storage honored the signed
// response override (`pass`) or not (`fail`). It holds no time and no secret.
const ResponseOverrideSettingKey = "artwork.response_override_check"

// ResponseOverrideProbeNamespace is the key prefix of the check's fixture
// objects. A storage transition's copy pass leaves it out.
const ResponseOverrideProbeNamespace = ".silo-artwork-override-check/"

const (
	// responseOverrideProbeVersion changes whenever the tested values or the
	// pass rule change, so a recorded result for the old rule is never reused.
	responseOverrideProbeVersion = 1

	responseOverrideCheckTimeout   = 30 * time.Second
	responseOverrideCleanupTimeout = 10 * time.Second
	responseOverrideReadTimeout    = 10 * time.Second
	responseOverridePublishTimeout = 30 * time.Second
	responseOverrideRetryInterval  = time.Hour
	// responseOverrideLinkLifetime is how long the check's links stay valid;
	// they are fetched within responseOverrideCheckTimeout.
	responseOverrideLinkLifetime = 5 * time.Minute

	overridePass = "pass"
	overrideFail = "fail"

	// reasonStatus is the log category of an answer with an unexpected status.
	reasonStatus = "status"
)

// responseOverrideFixture is the fixed 64-byte body the check stores and reads
// back. The fetch cap is its length plus one byte.
var responseOverrideFixture = []byte("silo-override-check-v1:0123456789abcdef0123456789abcdef012345678")

// ResponseOverrideSettings is the settings dependency of the check: a read and
// the key-locked update the recorded result is published with.
// *serversettings.ServerSettingsRepo and *serversettings.EncryptedSettingsRepo
// satisfy it.
type ResponseOverrideSettings interface {
	Get(ctx context.Context, key string) (string, error)
	UpdateValueAtomic(ctx context.Context, key string, update func(string) (string, error)) error
}

// OverrideClock is how the worker waits between attempts. A nil clock is the
// system clock.
type OverrideClock interface {
	After(d time.Duration) <-chan time.Time
}

type systemClock struct{}

func (systemClock) After(d time.Duration) <-chan time.Time { return time.After(d) }

// checkResult is the outcome of one check: overridePass, overrideFail, or ""
// when the evidence is inconclusive. reason is a category, never error text,
// because error text may quote a signed link.
type checkResult struct {
	outcome string
	reason  string
	status  int
}

// responseOverride decides, for one assets client, whether the storage honors
// response-cache-control, records the answer, and sets the client's flag.
type responseOverride struct {
	client      *s3client.Client
	settings    ResponseOverrideSettings
	clock       OverrideClock
	fingerprint string

	// check runs one storage check. It is a field so tests of the retry loop
	// and of publication run without a storage.
	check        func(context.Context) checkResult
	checkTimeout time.Duration
}

func newResponseOverride(client *s3client.Client, settings ResponseOverrideSettings, clock OverrideClock) *responseOverride {
	if clock == nil {
		clock = systemClock{}
	}
	o := &responseOverride{
		client:       client,
		settings:     settings,
		clock:        clock,
		fingerprint:  responseOverrideFingerprint(client),
		checkTimeout: responseOverrideCheckTimeout,
	}
	o.check = o.runCheck
	return o
}

// StartResponseOverride turns the signed response override off and, when there
// is a settings dependency, starts one background worker on ctx that reads the
// recorded result for this storage, runs the check when there is none, and
// publishes it. It returns at once: start-up and readiness never wait on the
// check. With no client or no settings dependency the override stays off.
func StartResponseOverride(ctx context.Context, client *s3client.Client, settings ResponseOverrideSettings, clock OverrideClock) {
	if client == nil {
		return
	}
	client.SetResponseOverride(false)
	if settings == nil {
		return
	}
	go newResponseOverride(client, settings, clock).run(ctx)
}

// run attempts until one finishes or ctx ends, an hour apart.
func (o *responseOverride) run(ctx context.Context) {
	for !o.attempt(ctx) {
		select {
		case <-ctx.Done():
			return
		case <-o.clock.After(responseOverrideRetryInterval):
		}
	}
}

// attempt reads the recorded result and, when there is none, checks and
// publishes. It reports whether the worker is finished: the flag follows a
// recorded entry. A failed read or publication and an inconclusive check leave
// the flag off and report false.
func (o *responseOverride) attempt(ctx context.Context) bool {
	entry, err := o.readRecorded(ctx)
	if err != nil {
		o.logUnfinished(ctx, "settings_read", 0)
		return false
	}
	if entry != "" {
		o.adopt(ctx, entry, "recorded")
		return true
	}
	result := o.check(ctx)
	if result.outcome == "" {
		o.logUnfinished(ctx, result.reason, result.status)
		return false
	}
	if err := o.settle(ctx, result.outcome, resultAttrs(result.reason, result.status)...); err != nil {
		o.logUnfinished(ctx, "settings_write", 0)
		return false
	}
	return true
}

// readRecorded returns this fingerprint's recorded entry, or "" when the row
// has none or cannot be parsed.
func (o *responseOverride) readRecorded(ctx context.Context) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, responseOverrideReadTimeout)
	defer cancel()
	value, err := o.settings.Get(ctx, ResponseOverrideSettingKey)
	if err != nil {
		return "", fmt.Errorf("read %s: %w", ResponseOverrideSettingKey, err)
	}
	return validOverrideEntry(parseOverrideRecord(value)[o.fingerprint]), nil
}

// settle publishes outcome unless the row already has an entry for this
// fingerprint, then sets the flag to the entry the row holds. The first
// published result wins and every replica adopts it. The callback never
// replaces another fingerprint's entry and makes no storage call. detail is the
// reason attributes of this replica's own check; the log line carries them only
// when this replica's result is the one published.
func (o *responseOverride) settle(ctx context.Context, outcome string, detail ...any) error {
	ctx, cancel := context.WithTimeout(ctx, responseOverridePublishTimeout)
	defer cancel()
	var left string
	var added bool
	err := o.settings.UpdateValueAtomic(ctx, ResponseOverrideSettingKey, func(current string) (string, error) {
		record := parseOverrideRecord(current)
		left = validOverrideEntry(record[o.fingerprint])
		added = left == ""
		if added {
			left = outcome
			record[o.fingerprint] = outcome
		}
		encoded, err := json.Marshal(record)
		if err != nil {
			return "", fmt.Errorf("encode %s: %w", ResponseOverrideSettingKey, err)
		}
		return string(encoded), nil
	})
	if err != nil {
		return fmt.Errorf("publish %s: %w", ResponseOverrideSettingKey, err)
	}
	// An entry the row already held is adopted, even when its outcome equals
	// this replica's own.
	source := "published"
	if !added {
		source, detail = "adopted", nil
	}
	o.adopt(ctx, left, source, detail...)
	return nil
}

// adopt sets the flag to entry and logs the outcome once. detail adds the
// reason attributes of a result this replica's own check produced.
func (o *responseOverride) adopt(ctx context.Context, entry, source string, detail ...any) {
	o.client.SetResponseOverride(entry == overridePass)
	level := slog.LevelInfo
	if entry != overridePass {
		level = slog.LevelWarn
	}
	attrs := append([]any{"outcome", entry, "source", source}, detail...)
	slog.Log(ctx, level, "artwork response override check", attrs...)
}

// logUnfinished logs an attempt that decided nothing, unless ctx ended it.
func (o *responseOverride) logUnfinished(ctx context.Context, reason string, status int) {
	if ctx.Err() != nil {
		return
	}
	attrs := append([]any{"outcome", "inconclusive"}, resultAttrs(reason, status)...)
	slog.Log(ctx, slog.LevelWarn, "artwork response override check", attrs...)
}

// resultAttrs are the log attributes of a check's reason category and, when
// non-zero, its status code. A pass has no reason and adds none.
func resultAttrs(reason string, status int) []any {
	var attrs []any
	if reason != "" {
		attrs = append(attrs, "reason", reason)
	}
	if status != 0 {
		attrs = append(attrs, "status", status)
	}
	return attrs
}

// parseOverrideRecord decodes the row: a JSON object that maps a fingerprint to
// `pass` or `fail`. A value that does not parse counts as empty.
func parseOverrideRecord(value string) map[string]string {
	record := map[string]string{}
	if strings.TrimSpace(value) == "" {
		return record
	}
	var parsed map[string]string
	if err := json.Unmarshal([]byte(value), &parsed); err != nil || parsed == nil {
		return record
	}
	return parsed
}

// validOverrideEntry returns entry when it is a result the check records, and
// "" for anything else, which counts as no entry.
func validOverrideEntry(entry string) string {
	if entry == overridePass || entry == overrideFail {
		return entry
	}
	return ""
}

func responseOverrideFingerprint(client *s3client.Client) string {
	return responseOverrideFingerprintFor(client, responseOverrideProbeVersion)
}

// responseOverrideFingerprintFor is SHA-256 over a length-prefixed encoding of
// separate fields, so no value can run into its neighbor: the endpoint, bucket
// and key prefix as S3Identity normalizes them (the prefix exactly as the
// client holds it, never normalized again), the region, the path style, the
// access key ID and the probe version. The secret key is not included:
// rotating it does not change how the storage treats the parameter.
func responseOverrideFingerprintFor(client *s3client.Client, probeVersion int) string {
	identity := client.SigningIdentity()
	fields := []string{
		normalizeEndpoint(client.Endpoint()),
		strings.ToLower(strings.TrimSpace(client.Bucket())),
		client.KeyPrefix(),
		identity.Region,
		strconv.FormatBool(identity.PathStyle),
		identity.AccessKeyID,
		strconv.Itoa(probeVersion),
	}
	hash := sha256.New()
	for _, field := range fields {
		_, _ = fmt.Fprintf(hash, "%d:%s", len(field), field)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// runCheck writes the fixture, mints one plain link and two override links
// (the Month and the Week value) through the production SigV4 path, fetches
// each with no credentials and no redirect, and classifies the answers.
// Everything but the fixture's cleanup runs under one deadline.
func (o *responseOverride) runCheck(ctx context.Context) checkResult {
	ctx, cancel := context.WithTimeout(ctx, o.checkTimeout)
	defer cancel()
	bucket := o.client.Bucket()
	key := ResponseOverrideProbeNamespace + uuid.NewString()
	defer o.removeFixture(ctx, bucket, key)

	if err := o.client.PutObject(ctx, bucket, key, responseOverrideFixture); err != nil {
		return checkResult{reason: "fixture_write"}
	}

	now := time.Now()
	mint := func(opts s3client.PresignOptions) (string, error) {
		link, _, err := o.client.PresignGetURLAtWith(ctx, bucket, key, now, responseOverrideLinkLifetime, 0, opts)
		return link, err
	}
	plain, err := mint(s3client.PresignOptions{})
	if err != nil {
		return checkResult{reason: "presign"}
	}
	if result := o.classifyPlain(ctx, plain); result != nil {
		return *result
	}
	for _, value := range []string{artworkkey.CacheMonth, artworkkey.CacheWeek} {
		link, err := mint(s3client.PresignOptions{ResponseCacheControl: value, Probe: true})
		if err != nil {
			return checkResult{reason: "presign"}
		}
		if result := o.classifyOverride(ctx, link, value); result != nil {
			return *result
		}
	}
	return checkResult{outcome: overridePass}
}

// removeFixture deletes the fixture on its own bound, whatever happened to the
// check's context. A failure is logged and never changes the result.
func (o *responseOverride) removeFixture(ctx context.Context, bucket, key string) {
	cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), responseOverrideCleanupTimeout)
	defer cancel()
	if err := o.client.DeleteObject(cleanupCtx, bucket, key); err != nil {
		slog.WarnContext(ctx, "artwork response override check could not remove its fixture", "code", s3client.ErrorCode(err))
	}
}

// fetch reads one link. A transport error is inconclusive.
func (o *responseOverride) fetch(ctx context.Context, link string) (s3client.DeliveryResponse, *checkResult) {
	response, err := o.client.FetchDelivery(ctx, link, int64(len(responseOverrideFixture))+1)
	if err != nil {
		reason := "network"
		if errors.Is(err, s3client.ErrDeliveryTimeout) {
			reason = "timeout"
		}
		return s3client.DeliveryResponse{}, &checkResult{reason: reason}
	}
	return response, nil
}

// classifyPlain returns nil when the plain link answers the fixture with no
// Cache-Control of its own, and the check's result otherwise.
func (o *responseOverride) classifyPlain(ctx context.Context, link string) *checkResult {
	response, result := o.fetch(ctx, link)
	if result != nil {
		return result
	}
	if response.Status >= 300 && response.Status < 400 {
		return &checkResult{reason: "redirect", status: response.Status}
	}
	if response.Status != http.StatusOK {
		return &checkResult{reason: reasonStatus, status: response.Status}
	}
	if !bytes.Equal(response.Body, responseOverrideFixture) {
		return &checkResult{reason: "body"}
	}
	if len(response.Header.Values("Cache-Control")) > 0 {
		// The storage already sends a header of its own on every read, so the
		// parameter cannot be told from it.
		return &checkResult{outcome: overrideFail, reason: "header"}
	}
	return nil
}

// classifyOverride returns nil when the override link answers the fixture with
// exactly want as its Cache-Control, and the check's result otherwise.
func (o *responseOverride) classifyOverride(ctx context.Context, link, want string) *checkResult {
	response, result := o.fetch(ctx, link)
	if result != nil {
		return result
	}
	switch {
	case response.Status >= 300 && response.Status < 400:
		return &checkResult{reason: "redirect", status: response.Status}
	case response.Status == http.StatusRequestTimeout || response.Status == http.StatusTooManyRequests || response.Status >= 500:
		return &checkResult{reason: reasonStatus, status: response.Status}
	case response.Status >= 400:
		// The parameter is the only difference from the plain link, so the
		// storage refused it.
		return &checkResult{outcome: overrideFail, reason: reasonStatus, status: response.Status}
	case response.Status != http.StatusOK:
		return &checkResult{reason: reasonStatus, status: response.Status}
	}
	if !bytes.Equal(response.Body, responseOverrideFixture) {
		return &checkResult{reason: "body"}
	}
	if !overrideHeaderMatches(response.Header.Values("Cache-Control"), want) {
		return &checkResult{outcome: overrideFail, reason: "header"}
	}
	return nil
}

// overrideHeaderMatches reports whether the response carries exactly one
// Cache-Control and it is want.
func overrideHeaderMatches(values []string, want string) bool {
	return len(values) == 1 && values[0] == want
}
