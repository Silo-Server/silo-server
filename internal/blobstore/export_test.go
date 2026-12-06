package blobstore

import (
	"context"
	"sync/atomic"

	"github.com/Silo-Server/silo-server/internal/s3client"
)

// The database tests of the response override check live in the external test
// package, because the real settings repository imports packages that import
// blobstore. These exports let them drive the worker one step at a time.

// ResponseOverrideWorker is the check worker the external database tests drive.
type ResponseOverrideWorker = responseOverride

// NewResponseOverrideWorker returns a worker whose check reports result
// ("pass", "fail", or "" for an inconclusive check) without touching storage,
// and a counter of how many times that check ran.
func NewResponseOverrideWorker(client *s3client.Client, settings ResponseOverrideSettings, result string) (*ResponseOverrideWorker, *atomic.Int32) {
	calls := new(atomic.Int32)
	o := newResponseOverride(client, settings, nil)
	o.check = func(context.Context) checkResult {
		calls.Add(1)
		return checkResult{outcome: result}
	}
	return o, calls
}

// ReadRecorded reads the row and returns this worker's entry, or "".
func (o *responseOverride) ReadRecorded(ctx context.Context) (string, error) {
	return o.readRecorded(ctx)
}

// Check runs the worker's check and returns its outcome.
func (o *responseOverride) Check(ctx context.Context) string { return o.check(ctx).outcome }

// Settle publishes outcome (the first entry for the fingerprint wins) and sets
// the flag to the entry the row holds.
func (o *responseOverride) Settle(ctx context.Context, outcome string) error {
	return o.settle(ctx, outcome)
}

// Attempt runs one pass of the worker's loop and reports whether it finished.
func (o *responseOverride) Attempt(ctx context.Context) bool { return o.attempt(ctx) }

// Fingerprint is the settings fingerprint the worker's entry is filed under.
func (o *responseOverride) Fingerprint() string { return o.fingerprint }
