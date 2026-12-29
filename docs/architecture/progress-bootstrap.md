# Progress bootstrap storage

`internal/progresssync` stores immutable full-replacement progress snapshots in
PostgreSQL. The typed API and production service expose full replacement and bounded cleanup.
They do not change a selected backend or native sync behavior.
SQLite and incremental delta delivery are outside this implementation. See
[the wire contract](../progress-api.md).

A snapshot belongs to an account, resolved household profile, installation,
generation, effective-access digest, and fixed page size. Its entries project the
existing progress values in seconds, including explicit false completion state.
History-hidden entries and entries outside the supplied visibility policy are
excluded. Empty results are valid full replacements. A future client must stage
all pages, replace only the matching account/profile's server-derived cache, and
preserve its offline event queue. Merging completion with logical OR cannot apply
a full replacement correctly.

## Transactions and authority

Admission runs in repeatable read. It writes the account's generation-state row
before reading progress, serializing admission across nodes. An older
repeatable-read waiter retries serialization failures, ensuring that concurrent
admissions cannot exceed the account quota. Ordinary progress writers can
continue; they do not alter an already captured snapshot.

An account's generation is created by its first capabilities request or
admission, and nothing changes it today. Page reads hold a shared generation-row lock until commit, so a new
generation could not commit midway through a successful page read. Reads of an old
generation require a reset.

Construction requires a visibility callback; there is no permissive default. It
must authorize the account/profile and calculate a nonempty digest of effective
access using the supplied transaction, including any policy that changes which
progress entries are allowed. It checks empty snapshots too. Each page rechecks
the digest and every returned item. A changed digest or lost item visibility
requires replacement admission; it never silently edits a saved page.

The production service uses the owning access policy, resolves the profile, and
rechecks current request and PIN authority before and after the storage call. A repeatable-read database view alone does not prove that a
request's session or PIN authority remained valid outside that transaction.
`Position` is a domain continuation structure, not an authenticated public token.
The transport signs its entire identity, installation, generation,
access digest, snapshot, page size and position with operation/mode binding.
A legacy numeric `since` value is not accepted as a snapshot continuation.

The installation accessor reuses `diagnostics.server_instance_id` and requires
atomic initialization support. It does not rename a setting or reuse the
Jellyfin compatibility identifier.

## Admission and retention

A UUID request ID identifies one admission intent per account/profile. Repeating
it returns the same first page without extending expiry; changing its page size
is a conflict. A new request ID starts a new snapshot, subject to the two-active-
snapshots-per-account limit. The retained expired metadata prevents an old retry
from silently creating a different snapshot during the replay-retention window.
After that window, the intent can be admitted anew.

Admission has a 30-second context deadline and rolls back completely on failure.
The limits are 100,000 visible entries, 64 MiB of normalized retained JSON payload,
and a page size of 1–200. Byte accounting measures PostgreSQL's actual JSONB text
serialization after insertion, including JSON field names and normalized values;
it is not a Go structure estimate or a claim about compressed disk allocation.
Batches contain at most 200 candidate entries. These limits are safety bounds,
not a latency or throughput promise.

Snapshots expire after 15 minutes. Authorized page rechecks also expire a
snapshot early when a captured item loses visibility, including removed titles.
Captured payloads stay immutable, and racing readers both receive a reset. Early
expiry releases the active slot, allowing replacement with a fresh request ID.
Reads enforce expiry independently of cleanup. `Cleanup` removes expired
payloads and retains admission metadata for another 24 hours; it is idempotent
across nodes. The application runs bounded startup and minute cleanup passes.
The repository does not start background workers itself.

## Validation and remaining integration

The PostgreSQL suite applies the real new migration to isolated synthetic schemas
and uses two independent pools. It exercises same-intent replay, competing
admissions, immutable update/delete behavior, account/profile and installation
binding, access changes, generation locks and rollback, expiration cleanup,
cancellation rollback, and actual row/serialized-byte cap crossings.

The remaining activation gate is coordinated Apple and Android replacement staging
with offline-queue preservation. Capability discovery does not advertise it as
implemented.

## Production service composition

The service accepts only the selected account's explicit PostgreSQL snapshot
source. Its pool and account ID must match the central authority database and
request; notification decorators forward both values. SQLite remains unsupported.
A generic PostgreSQL-looking wrapper or unrelated feature marker is insufficient.

Account, group, profile, canonical preferences and catalog visibility use their
owning query helpers on the snapshot transaction. The existing PDP and PIN rules
evaluate those facts; custom policy is never replaced with a local approximation.
The strict preference path propagates read failures rather than applying degraded
visibility defaults. A final fresh transaction rechecks generation, authority and
returned-item visibility, with mandatory current-credential/PIN callbacks around
the operation.
After the final authority check, the service rechecks that the snapshot is still
active before returning any page, including terminal pages.
The transport supplies that callback from authenticated request state; a nil
callback is rejected.

Application lifecycle wiring starts RunCleanup with its cancellable context.
It runs at startup and once per minute, bounds each pass to 30 seconds, and does
not change provider selection. Cleanup errors must be logged without raw database
error text, account IDs or source values.
