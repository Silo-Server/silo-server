# Blob storage

`internal/blobstore.Store` is the backend-neutral store for the blobs Silo owns.
The store owns its filesystem root or S3 bucket; callers use their own logical
keys.

Every blob Silo owns goes through it: artwork, branding assets, intro/credit
markers, chapter thumbnails, trickplay sprite sheets, downloaded subtitles,
diagnostic bundles, job artifacts, and profile avatars.

## The two stores

`blobstore.Open` returns a `Stores` pair:

- **Assets** — artwork, branding assets, intro/credit markers, chapter
  thumbnails, trickplay sprite sheets, and downloaded subtitles. Carries the
  recorded storage identity.
- **Operational** — diagnostic bundles, job artifacts, profile avatars, and
  backups at the default destination ([backups.md](backups.md)). Every API
  server must share it: any server can list, download, or delete a backup
  another server wrote. A dedicated backup bucket (`backup.destination=s3`)
  is not a blob store: `internal/backup` opens it from `backup.s3.*` with
  `s3client`, apart from both stores.

These are separate because the public bucket can serve browsers directly under
token auth and the private one never does. A configured private bucket owns the
operational store whatever the backend is: avatars have always lived there, and
moving artwork to disk must not strand the `profile-avatars/` keys an install
already uploaded. Only a local backend with no private bucket puts both in one
root, where the key prefixes each caller already uses keep the namespaces apart:

| Prefix | Owner |
|---|---|
| `<provider>/<kind>/<id>/<imageType>/…` | artwork (`internal/artworkkey`) |
| `branding/…` | branding assets |
| `collection-images/…` | collection artwork |
| `library-posters/…` | library posters |
| `overlay-images/…` | card overlay badge images, one `<sha256>.webp` per image the `overlay_images` table lists |
| `chapter-images/…` | chapter thumbnails: one `{file_id}/{chapter_index}/w{width}.webp` per chapter at `playback.preview_image_width`, the key `thumbnail_path` holds |
| `markers/…` | intro and credit markers |
| `trickplay/…` | trickplay sprite sheets |
| `subtitles/…` | downloaded subtitles |
| `subtitles/embedded/…` | kept embedded subtitle tracks (`internal/keptsub`): `{file_id}/{stream_index}-{sha256}.{mks,mp4}`, in the operational store (see below) |
| `diagnostics/…` | diagnostic bundles |
| `catalog-seeds/…` | admin job artifacts |
| `profile-avatars/…` | profile avatars |
| `backups/…` | server backups and full-restore journals ([backups.md](backups.md)) |

Kept embedded subtitle tracks come from users' media and are never delivered to
browsers, so they are kept in the operational store, never in a bucket whose
objects can be read outside the server's own authorization. With no operational
store (an S3 backend with no private bucket), they use the assets bucket only
while its reads are presigned (`public_url_auth` `presigned`). Under `public` or
`cloudflare_token` delivery nothing is kept, and tracks are read through their
index or demuxed instead. The blob collector and sweep reach them in whichever
store holds them (`blobgc.Namespace.Store`).

On a local backend every namespace shares one root, so the signed artwork
route (`/api/v2/artwork/…`) and the artwork signer refuse keys under
`backups/`, `diagnostics/`, and `catalog-seeds/`
(`blobstore.UnservedNamespaces`): their own routes serve them to whoever may
read them, and no stored path, however it was written, can turn one into an
artwork link.

Artwork keys start with a metadata provider segment, so they do not collide with
the reserved prefixes. That is convention rather than enforcement:
`PluginProvider.Slug()` returns a plugin's capability ID unvalidated, so a
metadata plugin whose ID is one of those names would write into that namespace.
The same hazard already existed when artwork and subtitles shared the public
bucket.

Nothing walks a store root unbounded. The artwork sweep names its prefixes
explicitly and refuses an empty one, because `parseArtworkObjectKey` accepts any
`a.b.c` filename and would read a bundle name as a revisioned variant. Within
those prefixes it keeps an object only while a column listed in
`artworkSweepSurfaces()` (`internal/metadata/artwork_reconcile.go`) references
it, as the revision GC does, so a new column or table that holds cached artwork
must be listed there. If its source can be a provider URL, it must also be in
the provider-artwork backfill and repair queries (`imageCacheDiscoverySourceQuery`
and `enqueueArtworkRepair` in `internal/metadata/image_cache_job_repo.go`):
reconcile resets a missing copy to that URL and relies on them to cache it
again.
Diagnostics orphan cleanup deletes only keys shaped exactly like a bundle,
`diagnostics/<user id>/<report id>.tar.gz`, so artwork from a provider slugged
`diagnostics` is never swept.

Images generated from a media file (chapter thumbnails, under
`chapter-images/<media_files.id>/`) are deleted with their file
(`internal/blobgc`). Kept embedded subtitle tracks go the same way: a trigger
on `embedded_subtitle_tracks` queues a stream's exact key whenever its row
goes, by replacement, by a rescan that finds the file changed, or by the
cascade from the file's deletion, and the sweep lists them by file
(`keptsub.StreamBlobNamespace`, `keptsub.FileBlobNamespace`). A trigger on `media_files` deletes, whichever path
deletes the row, queues the file's prefix in `blob_gc_queue` a day out; a
check constraint admits the supported file, image, and trickplay prefixes. The Clean
Removed Media Images task deletes due groups whose namespace reports them
unreferenced. Directory groups use prefix deletion and listing; individual
chapter-image keys use exact deletion and `Stat`. The queue entry is removed
only after storage confirms absence, since an S3 batch delete can fail per
key without failing the call. The weekly Sweep
Orphaned Media Images task lists each namespace and queues prefixes whose
row is gone and whose newest object is over a day old; it queues nothing
when more than half the prefixes it sees look orphaned, the signature of a
broken liveness check rather than of real orphans. `media_files` ids are
never reused, so a file prefix is dead for good once its row is gone.

Cleanup queries use the connection already held for the operation: the
collector's row-locking transaction or the sweep's advisory-lock session.
Namespace liveness checks use that same connection, so neither operation
requires a second connection when the database pool is limited to one.

`playback.preview_image_width` replaces chapter images while their file lives.
New keys include the encoded WebP's SHA-256:
`chapter-images/<id>/<chapter>-<sha256>/w<width>.webp`; legacy numeric
chapter directories remain valid. Uploads postpone an existing queue entry
before writing, wait for an active collector, and preserve later deadlines.
A database trigger queues displaced keys in the same transaction as the
chapter update, at least 48 hours after replacement. The service also schedules
retirement idempotently. URL resolution records each exact key's actual expiry
before returning it, and retirement never shortens that protection. File deletion
carries the latest child deadline into the file-prefix entry.

The queue constraint admits both single-image key forms as well as file and
trickplay revision prefixes. The collector deletes a chapter image only when
no chapter of its file references it (`chapterthumbs.ImageBlobNamespace`). The
sweep lists by file: an image's storage time does not show when it was replaced.

Only the Assets store is wrapped to record the storage identity. When Operational
shares it, a first write through any caller records it. A private S3 bucket stays
outside that wrapper so its identity cannot become the catalog's assets location.
At startup, `blobstore.Open` records the configured private bucket under
`storage.operational_identity`, even when it is empty or was written by an older
release. A different configured private location fails startup. This row locks
the private settings independently of the assets identity; an administrator
changes the location through a managed transition.

## Backends

`artwork.storage_backend` accepts `auto`, `local`, or `s3`. `auto` selects S3
when the public bucket is configured and local storage otherwise. The local
root defaults to `/var/lib/silo/artwork`; containers must persist that directory.
Local objects are written `0644` and directories `0755`, including diagnostic
bundles and job artifacts when they share the root, so the data directory's
ownership and mount options are what keep them private. Owner-only modes and a
separate operational root are deferred to follow-up storage work.
S3 is recommended when multiple hosts serve the same catalog.

The setting keys keep their original artwork-era names. They select the backend
for every blob in the Assets store, not just artwork, and renaming them would
cost a migration and an upgrade hazard for no operator benefit. They do not
govern the operational store when a private bucket is configured, which owns
itself. An S3 backend with no private bucket leaves Operational nil, which is how
diagnostics and job artifacts detect that they have nowhere to write.

## The bucket-shaped API

Diagnostics, admin jobs, and catalog seed were written against S3 and pass the
bucket an object was written to, so a bucket change does not orphan it. They
keep receiving `*s3client.Client` directly on an S3 backend, unchanged. A local
backend supplies `blobstore.BucketAPI`, which accepts and ignores the bucket
argument, reports `"local"` as its bucket name, and normalizes not-found to each
caller's sentinel.

The bucket name has to be non-empty because readers treat an empty one as
"storage unavailable". `"local"` is recorded into `admin_jobs.artifact_bucket`
and `client_diagnostic_reports.blob_bucket` and handed back on read, where it is
ignored.

## Presigning and download URLs

Only S3 can mint a URL that authorizes itself off this server. `BucketAPI`
answers `ErrNoPresign`, and `SupportsPresign` lets a caller ask before offering
a feature that would always fail. Three consequences:

- **Diagnostic bundles** already streamed through the API host on `/api/v2`. No
  change was needed.
- **Job artifacts** gained `GET /api/v2/admin/jobs/{id}/artifact`. It is
  authorized by a signed capability, not a session: the presigned URL it
  replaces authorized itself, and the web UI opens `download_url` in a new tab
  with no `Authorization` header. The capability is minted by
  `artworkurl.NewJobArtifactSigner` under its own domain, so an artwork URL
  cannot be replayed against it and a capability for one job does not open
  another's artifact. Every rejection answers 404, so the route never reveals
  whether a job exists.
- **Seven-day public links** cannot exist without presigning. The API answers
  `409` and the job projection carries `public_link_supported` so the UI hides
  the action instead of offering one that always fails.

`GET /api/v2/admin/jobs/capabilities` reports both answers before a client
fetches a job, since each depends on the configured backend rather than the
release.

Once the capability on an artifact URL verifies, the caller has proven it was
given that URL, so only a genuinely absent job or artifact answers 404 from
there; unreachable storage answers 503 rather than reporting a download as
permanently gone.

Only API and integrated processes open blob storage. Worker processes do not
probe it or compare the catalog's recorded backend with their local settings.
Startup probes the selected backend with a five-second timeout. Temporary storage
failures allow the process to start with degraded readiness; invalid paths and
backend mismatches remain startup errors. Readiness repeats the probe at most
once every 30 seconds, independently of a caller disconnecting. A local probe
writes, syncs, and removes a temporary file.

## Store contract

`Put` atomically overwrites an object. `Get` and `Stat` return object size,
modification time, and a quoted ETag. Missing objects return `ErrNotFound`.
`Delete` counts absent keys as deleted, and prefix deletion removes a subtree.
Listings use lexical keys and a cursor equal to the last returned key. Local
pagination skips completed subtrees and stops after a page plus one object;
each visited directory's entries are read and sorted in memory.

`CreateExclusive` writes an object only when none exists at its key and
otherwise returns `ErrExists` without writing; a concurrent writer of the
same key is never replaced. Local storage hard-links the synced temporary
file into place (`link(2)` fails on an existing name, where a rename would
replace it). S3 sends one `PutObject` with `If-None-Match: *`, answered 412
(or 409 for a conflicting concurrent conditional write) when the key exists.
A backend that rejects the header (501, or a 400 naming it) returns
`ErrExclusiveUnsupported` without writing, with a warning in the log, and so
does a store without an atomic create: a check followed by a write could
replace an object published between the two, so there is no such fallback.
Selective restore writes every blob this way and fails the item on
`ErrExclusiveUnsupported`; ordinary writes are unaffected.

`blobstore.S3.PutStreamParts` streams an object in multipart parts of a chosen size,
for objects whose size would need more parts than S3 allows at the default
size; backups to the private bucket size them from the previous backup.

`Matches` lets the image cache skip rewriting an immutable object whose bytes
are already stored. It is only an optimization, so on S3 a `HeadObject` 403
reports no match instead of an error and the object is rewritten. A HEAD
response has no body, so the 403 cannot say whether the key is missing (AWS S3
answers 403 for a missing key when the credential lacks `s3:ListBucket`) or the
credential is denied. The `PutObject` that follows reports a real denial with
the backend's error code. Other reads (`Stat`, `ObjectExists`) still return a
403 as an error.

Keys are relative, non-empty, and at most 1024 bytes. Empty segments, dot
segments, backslashes, and control characters are rejected. Local storage
refuses symlinks and non-regular files below its root. MIME types come from key
extensions. The `.tmp-` and `.probe-` filename prefixes are reserved. Listings
reclaim abandoned temporary files older than 24 hours; readiness also cleans
temporary files in the root. Cleanup preserves files locked by active writers.

## Storage identity

Every store reports an `Identity()`: `local|<absolute root>` or
`s3|<endpoint>|<bucket>|<key prefix>`. It names where objects live and nothing
about how they are read, so changing a public read endpoint never counts as a
move. The first successful write records it as `artwork.storage_identity` in
`server_settings`, and startup refuses a store with a different identity. Only
the scheme and host of an S3 endpoint are case-insensitive; an endpoint path
and the key prefix keep their case. Releases before the identity row
lowercased the whole endpoint, so startup accepts a recorded S3 identity whose
endpoint equals the configured one lowercased, with the bucket and key prefix
matching exactly, and rewrites the row in the exact form.
A local root is resolved through symlinks in its parent directories, so the
same directory can resolve to another path after a link is added, such as the
omnibus image's `/var/lib/silo` link to `/config/silo`. When the recorded root
and the configured one resolve to the same path (`SameLocalRoot`), the
store keeps reporting the recorded identity and the row is left as it is:
trickplay manifests, delivery scopes, and sweep checkpoints are keyed by it,
and an image that reaches the directory by the recorded path must still open
it. The reconcile task and storage transitions compare a local identity they
derive from settings the same way, so naming the active directory by its other
path is not a move. The root's own name is never followed: a store refuses a
root that is itself a link, so a recorded root replaced by a link to another
directory is a different location and still needs the managed transition.
The reconcile task certifies the same row after a manual sweep, and the storage
sweep scopes its cursor to it. Once recorded, the admin settings API rejects
any write that would resolve to a different identity with `409 conflict`: a
different backend, `artwork.local_path` for a
local store, or the public endpoint, bucket, or key prefix for an S3 store. The
saved settings can already name another location than the recorded one, when a
location was saved without a restart and the running store then made the first
write. A write that leaves those settings as they are still saves, and a write
that changes them is accepted only when it names the recorded location, so the
pending change can be put back before a restart. When
only `storage.operational_identity` is recorded, the private location locks and
the assets location stays free until the first write through Assets. The
private bucket is locked on either backend, because it owns the operational
store whatever the backend is; adding one to a local install would strand what
its root already holds. Its endpoint and key prefix are locked while a bucket is
configured, and the prefix compares as the store normalizes it, so `ops/` and
`ops` name the same location. An `auto` backend that resolved to local also
cannot gain a public bucket, because that would flip the resolution on restart;
an explicit `local` backend can. `GET /admin/server/status` reports
`artwork_storage.locked`, and `/api/v2` adds `artwork_storage.private_locked`
for the operational location. Endpoint scheme and host and bucket names compare
case-insensitively, and prefixes ignore slashes, so an edit that only restyles
a value saves directly. For a locked location, the admin settings page opens a
managed transition when the backend, local path, public S3 location, or private
S3 location changes. The setup wizard keeps locked location fields read-only.
Independently of the lock, an explicit `s3` backend without a public bucket is
rejected as invalid, since the store could not open on restart.

## Managed transitions

Administrators change a recorded local or S3 location through the managed
storage-transition API. `start_fresh` does not read the source;
`preserve_uploads` copies personal artwork uploads, card overlay images, and
downloaded subtitles when the assets location changes, and profile avatars when
the operational location changes. When the assets location changes, provider
artwork returns to its saved provider URL under `start_fresh` and
`preserve_uploads`. Cached NFO/sidecar
artwork is not copied by either policy; refresh metadata for affected libraries
after restart and artwork reconciliation. Backfill Metadata Images does not
process local sidecar sources. `migrate_all` copies all data from each source
location that changes. PostgreSQL catalog metadata is retained and the old
storage is never deleted automatically. No policy copies anything under
`backups/` (`blobstore.BackupNamespace`) in any pass: local backups are
unencrypted dumps that must never reach a bucket, and a bucket's backups
belong to it. They stay where they are ([backups.md](backups.md#destinations)).

Admission serializes stage selection and job creation across API nodes. A lost
job-creation response retains the stage until a separate read confirms that no
job was admitted. Recovery cleanup clears only its own transition ID, so a late
finalizer cannot erase a newer transition.

Every API or integrated process takes a shared PostgreSQL advisory lock before
opening blob storage and keeps that session until process exit. Start briefly
checks exclusive ownership; the job takes it again before copying and holds it
through commit and exit. A node that joins while the job is queued makes the
job fail before copying. A node that arrives during a copy waits until the old
process exits, then loads the committed settings. If the owner exits before
commit, its session lock is released and a single restarted node can retry the
job. The admission session is detached from the connection pool so pool cleanup
cannot release it while old workers are still running.

An unexpected loss of that PostgreSQL session, such as a database restart or
failover, releases its advisory lock before the process may notice. Silo probes
the session every second. A node that holds only the shared lock rejoins on a
new session with a non-blocking shared acquire, so an ordinary database restart
does not stop it. While the database cannot be reached, its blob writes are
paused and reads keep serving. The node stops instead of rejoining when any
node holds the exclusive lock at that moment, or when the recorded storage
identities no longer name the stores it opened, which means a transition
committed and restarted while it was out. It then restarts onto the committed
settings. The rejoin check reads those identities under the settings mutation
lock, and the owner confirms its admission session inside the commit's
transaction, so a node cannot rejoin between a lost owner session and the
commit. A node that owned the transition stops as well, because its exclusive
lock went with the session. Writes may still occur between the loss and its
detection. This bound is operational, not an
atomic cross-node write fence; verify the source and target before retrying
after an admission-session failure.

Copy policies run an unfenced bulk pass followed by a full delta pass while
public and private source mutations are fenced. The delta pass re-enumerates
from the beginning. PostgreSQL checkpoint rows record each bulk-pass listing
fingerprint and its execution ID, then mark rows seen by the fenced pass. Receipt
writes are batched once per listed page and also flush after 256 MiB or ten
seconds. Every error and cancellation path makes a final bounded write with a
detached context, so verified work survives even when the job context has been
canceled. An incomplete fenced listing never runs orphan cleanup. The transition
does not retain a key-sized set in application memory or issue a database round
trip per object. During the fenced pass of the same execution, Silo can compare
reliable listed size, ETag, and modification-time values against those rows,
avoiding a second object read when all three are unchanged. Bulk passes never
take this shortcut. Local filesystem listings are deliberately excluded
from this shortcut because their synthetic ETag cannot distinguish every
same-size in-place rewrite. New or changed objects, stores without reliable
listing metadata, and every cross-process resume receive full source-and-target
digest verification. Orphan cleanup selects checkpoint rows not marked seen in
the fenced run in bounded pages, deletes each target object first, and only then
deletes its checkpoint row. It never deletes unrelated target objects or source
objects. Tests without a database retain an equivalent in-memory implementation.
The fences remain held after the settings commit until the process restarts,
and release on every pre-commit failure or cancellation. Copy policies reject
overlapping source and target namespaces, including targets that overlap the
opposite source role. Every policy rejects overlapping public and private S3
targets. Sentinel probes catch endpoint aliases that string identity comparison
cannot recognize. Before copying or committing, the queued job writes, reads
back, and deletes a small object at each changed destination. A failed probe or
cleanup stops the transition.

A transition handles two locations independently: the assets store and the
operational store. The operational location is the private bucket when one is
configured, the local root on a local backend without one, and nothing on an S3
backend without one, matching `blobstore.Open`. The assets copy never carries
`diagnostics/`, `catalog-seeds/`, or `profile-avatars/`; those follow the
operational copy, which runs only when the operational location changes.
`preserve_uploads` copies avatars there; `migrate_all` also copies diagnostic
bundles and job artifacts. Both copy policies copy downloaded subtitles with the
assets, in every direction.

Diagnostic and job-artifact rows record their bucket, and a local root records
`"local"`. After a `migrate_all` restart, boot recovery repoints rows naming the
old operational bucket to the new one, so rows move between local disk and
private S3 in either direction. Rows naming `"local"` are repointed under every
policy: an S3 reader would otherwise presign or delete against a real bucket
of that name. Their objects were not copied, so they read as missing. Rows
naming any other bucket are left alone.

Disabling S3 makes local disk the only location: a transition from an S3
backend to a local one also clears the private bucket, so the operational store
becomes the local root. The selected policy determines which source objects are
copied there. A local install keeps its private bucket unless the transition
changes it, and adding or removing a private bucket on a local install is a
private-only transition. Profile avatars never enter public S3, so copy policies
require private S3 when the source has operational storage and the target is S3.
Legacy shared operational buckets are split by ownership: `diagnostics` and
`catalog-seeds` move only with the operational copy under `migrate_all`. If one
source namespace is nested inside the other, the enclosing copy excludes that
subtree. Source overlap detection also probes endpoint aliases before the bulk
copy and before writes are fenced; both copy passes reuse that result. A failed
probe or sentinel cleanup stops the transition before copying or committing
settings. The final pass fences only the stores the transition copies from, so a
store whose data stays put keeps accepting writes. A local root is both the
assets and the operational store, and its writes wait on a single fence, which
the transition takes once.

Start applies the settings API's per-key rules to the request, so a transition
cannot commit an unknown backend or a relative local path. It rejects a target
whose normalized store identities equal the active ones before creating a job,
and it computes the preflight from those same identities. Clearing the private
bucket clears the rest of the private location with it. The commit writes the
location keys the copy verified; every other storage setting keeps its current
value, so a credential rotated while the copy ran is not reverted. When the
private location changes, the commit also rewrites `storage.operational_identity`
to the new bucket, or clears it when private storage is removed.

Each listed page of 250 keys copies through a pool of eight workers; receipts,
counters, and progress update under one lock, and the page's receipts flush
before its cursor advances. Job progress is reported at most every two seconds
rather than per object. Objects up to 8 MiB are read whole and written with
`Put`, which records the `silo-sha256` checksum S3 compares for the image
cache's reuse check; larger objects stream. In the fenced pass, an object this
run already copied or verified is accepted once its source digest still
matches, without reading the target again: only the transition writes there.

The settings commit records a restart-pending stage before the runner requests
restart. Catalog artwork reconciliation never runs against an uncommitted
target. Boot recovery is bounded: it verifies that the committed target is
active, relocates private artifact references, and repairs an interrupted job
receipt. After the HTTP listener starts, one API node takes a PostgreSQL
advisory lock and runs the managed catalog reconcile in the background with the
same durable checkpoint envelope as the manual reconcile task. Transient
failures retry in process with capped exponential backoff. Each attempt first
checks whether staged reconciliation exists, avoiding lock contention while
idle, then rereads the stage after acquiring the lock. Only the lock owner writes
running or retry state, and a waiting node can take over after the owner exits. A
committed-target identity mismatch is instead recorded as blocked and is not
retried. Unreadable staged state is omitted from configuration snapshots while
explicit recovery reads continue to report the error; unreadable active
credentials still fail configuration loading. An unreadable or undecodable staged
setting does not prevent the server from starting: boot logs the error, the health
API reports recovery as blocked, and new transitions remain disabled until the
setting is repaired. Throttled
progress, the last error, and `running`,
`waiting_retry`, or `blocked` recovery state are stored with the staged
transition and exposed through the admin source-health API. The manual reconcile
task takes the same lock and fails fast if a managed public reconcile is pending,
preventing concurrent catalog mutation or checkpoint writers. Branding
references are checked after the catalog sweep, so a branding failure does not repeat completed
catalog work. A fully verified `migrate_all` skips the catalog sweep but still
checks the small branding set. Recovery state is cleared only after all required
post-restart work finishes. A private-only change skips both public catalog and
branding reconciliation.

Artwork and S3 clients are process-lifetime dependencies: the configuration
watcher updates its live configuration snapshot but does not rebuild these
clients. Committing a transition therefore cannot introduce an unfenced client
in the old process. If the host has no restart callback or refuses the restart,
the runner leaves the source fences held, records that a manual restart is
required on the job, and the admin UI surfaces that instruction.

## Readiness

`/ready` fails only when PostgreSQL is unreachable or the process is shutting
down (see [api-shutdown.md](api-shutdown.md)). A failed artwork or S3
probe answers 200 with `"status":"degraded"` and the same per-dependency
booleans the error shape carries, so a storage outage is visible without
removing the node from service: the API keeps answering,
artwork routes return 503 on their own, and readiness follows storage recovery
without a restart. Artwork probes are cached for 30 seconds. This changes the
retained `/api/v1/ready` contract, which previously answered 503 on an S3
`HeadBucket` failure; the contract document records the new behavior.

## Delivery

Local URLs use an HMAC derived from the JWT secret and the fixed domain
`silo-artwork-url-v1`. The signature covers `artwork-v1`, the logical key, and
the expiry. Invalid or expired capabilities return 404 so the route does not
reveal whether a key exists.

For artwork, the path is the identity and the query is the authorization.
Clients and CDNs cache images by full URL, so a new URL for unchanged bytes
costs a download the client already has. `internal/artworkkey` owns the values
and the rules that pick them for a key: the Window (72 hours), the Grace (the
default of `s3.metadata_presign_expiry`, 6 hours), the Short bucket (15
minutes), and the two long `Cache-Control` values.

A key whose bytes never change at that name (a content revision in its file
name, or a chapter or marker thumbnail directory named by its digest) keeps one
URL for the Window on every replica, valid until the Grace after the Window
ends. A freshly signed link works for between the Grace and Window + Grace
(3 days 6 hours) after hand-out, and a copied link for at most Window + Grace;
lowering the setting shortens the Grace, not the Window. The stored-art
resolver remembers a link for at most 5 minutes, so just after a Window
boundary it can hand out the previous Window's link for up to about 5 minutes;
such a link has up to 5 minutes less than the Grace left. A library poster
(`library-posters/`) is replaced in place at one key, so on S3 and token links
every read signs a fresh URL (a read at least one second later gets a new one,
since signing times have one-second precision) and the local route keeps the
Short bucket and revalidates with the ETag. Every other key (a legacy avatar or
catalog file, a legacy chapter key) is stable within a Short bucket at the
default lifetime and valid for at least the Grace and at most one bucket
longer. A capability requested for less than the default, such as an avatar or
a pushed chapter thumbnail, takes no Window and keeps its extra lifetime within
its own TTL: a local link works between its TTL and one bucket past it, an S3
link for exactly its TTL, a token link for the token lifetime.

**Replaced art outlives its links.** Artwork a row stops naming waits in the
revision collector for `artworkkey.ReplacedRetention` (78 hours: the Window plus
the default Grace) before the collector may delete it, so a link issued before
the replacement keeps working until it expires. This holds at the default Grace;
a Grace above 6 hours, or a token lifetime above 3 days 6 hours, issues links
that outlive the retention. Database triggers queue the
displaced path when a catalog row or a collection's poster or backdrop changes,
and when a collage row is deleted; a collection trigger queues a path only when
it lies in that collection's own image directory, so a path the row borrowed
from another surface is never queued. An uploaded collection image reserves its
exact object keys with the collector before the first object is written
(`catalog.ArtworkReservations`): an upload that dies before the row names the
revision is collected after the retention, and a reservation for a path a
collector worker is processing is refused, which answers the upload 503
`unavailable` with `Retry-After: 30`. Deleting a collection removes its uploaded
poster and backdrop at once and leaves its collages to the collector.

**Origin headers and URL lifetimes are separate.** A link's lifetime decides how
long a client may fetch it, and `exp` limits cold reads at the origin only. The
response's `Cache-Control` decides how long a client or shared cache may keep
the bytes:

- Month, `public, max-age=2592000, immutable`: catalog art, including `local/`
  and `nfo/` copies, and new admin collection uploads.
- Week, `private, max-age=604800, immutable`: versioned avatars, chapter and
  marker thumbnails, seek-preview sheets and new personal collection uploads.
  Week responses never go to a shared cache.
- No long header for any other key (collages, legacy collection uploads, legacy
  avatars and catalog files, legacy chapter keys, library posters).
  `artworkkey.CacheControl` returns `""` for a key in a private namespace that
  is not exactly a Week shape, so a malformed key under `profile-avatars/` or
  `user-collection-images/` never gets the public value.

The S3 adapter writes the value as object metadata on every upload
(`Put`, `PutStream`, `PutStreamParts` and `CreateExclusive`) and writes none for
a key under an unserved namespace (`backups/`, `diagnostics/`,
`catalog-seeds/`). Re-caching still skips identical bytes, so objects stored
before this header existed keep none; a header-less object bounds only how long
a URL is reused, not what a client revalidates. The local artwork route sends
the same value for a classified key, on 200 and on 304, and otherwise keeps
`private, max-age=<remaining>, immutable` for a revisioned key and
`private, no-cache` for the rest. Offline-download artwork sends the Week value.
Branding assets send the Month value on an exact content-version request, and
overlay images, whose keys name their content digest, send it on every request.

S3 installations use direct presigned or public URLs. A versioned key's
presigned URL at the default lifetime is signed at the start of its Window and
expires Window + Grace later (`X-Amz-Expires` 280,800 s at the default), so
every replica mints the same URL. That relies on every replica signing with the
same static access key, the only credential mode the S3 client uses; rotating
session credentials would change the URL at each rotation and end it when the
credential expires. A Grace near the SigV4 seven-day limit shortens the Window
rather than the Grace: above 96 hours the Window is shorter than 72 hours. The
Cloudflare WAF rule fixes a token's lifetime from its timestamp, so token
timestamps are truncated to the larger of the token lifetime minus the Grace and
a quarter of the token lifetime, capped at the Window. At the default token
lifetime of 3 hours that is 45 minutes; at 6 hours it is 1 hour 30
minutes; at 8 hours, 2 hours; and at 3 days 6 hours (280,800 s), the full 72
hours. A token lifetime under 8 hours leaves a link with less than the 6-hour
Grace. Other presigned and token URLs for a key in the Short class are stable
within the bucket, library posters are issued fresh on every resolve, and
public URLs never change.

**Signed response override.** A SigV4 presigned link may carry
`response-cache-control`, and the storage then answers with that value as the
response's `Cache-Control` (AWS documents it for 200 responses). It gives the
header to objects stored before the header existed, which carry none. It
applies to the assets store only, and only when its client signs with SigV4
(`UsesExternalDelivery()` is false): a public or token link carries no SigV4
signature, which the parameter needs, and a local install's route already sends
the header. `S3.DirectURL` knows only the key, so every key that has a class
gets the parameter, with the value `artworkkey.CacheControl` returns, and
unserved keys never do. That covers old objects, new objects (where it repeats
the stored header) and any header an operator set on Silo's artwork objects,
which it replaces. A 206 carries no promise, and a 304 keeps the stored headers.

A replica signs the parameter only after a check passed for its storage. The
check runs at a replica's start when the row below has no entry for its
storage, in a background worker that starts after the store opens; start-up and
readiness never wait for it. It writes a fixed fixture under
`.silo-artwork-override-check/` (a storage transition's copy pass leaves that
prefix out), signs one plain link and two override links (the Month and the
Week value) through the production signer, fetches each with no credentials and
no redirect under one 30-second deadline, and deletes the fixture. The result
is `pass` when each override link returns the fixture with exactly its value
and no other `Cache-Control`. It is `fail` when a link returns the fixture with
a missing or different header, the storage refuses the parameter with a 4xx
other than 408 or 429, or the plain link already carries a `Cache-Control`.
Anything else is inconclusive (a timeout, a network error, a redirect, 408,
429, 5xx, a body that is not the fixture, a fixture that could not be written,
or a settings error): nothing is recorded, the override stays off, and the
worker reads the row again and retries an hour later. Each outcome writes one
log line and never the link. A `fail` or an inconclusive result from this
replica's own check carries a reason category, and the status code when there is
one; a recorded or adopted entry and a `pass` carry no reason.

The result lives in the machine-managed row `artwork.response_override_check`,
hidden from the admin settings API like `artwork.storage_identity`. Its value
is a JSON object that maps a settings fingerprint to `pass` or `fail`, with no
time. The fingerprint is a SHA-256 over the endpoint, bucket and key prefix (as
`S3Identity` normalizes them), the region, the path style, the access key ID
and a probe version that changes with the tested values or the pass rule; it
leaves out the secret key. A replica that finds an entry for its fingerprint
adopts it and never checks. Replicas publish through the key-locked settings
update and the first entry for a fingerprint stays, so replicas that checked at
the same time sign the same links, and an entry for other settings is never
touched. Settings that change (a saved S3 setting takes effect at the next
restart, as does a storage transition) have a new fingerprint and are checked
at that start.

A recorded result lasts until an operator clears it; nothing re-checks on a
timer. If the storage's behavior changes under the same settings, a stale
`pass` breaks cold reads of every direct link that carries the override when
the storage now refuses it, and a stale `fail` keeps the gain off. To recover,
delete the `artwork.response_override_check` row, then restart every replica
that serves direct artwork links: a running replica keeps its decision in
memory, and a retrying worker only ever publishes a fresh check. Links already
handed out with the override keep failing until clients receive new ones or
the links expire, up to 3 days 6 hours.

Every backend consults the publication manifest for a rung a ladder change
added: existing revisions lack the new widest rung until the ladder backfill
regenerates them, so a request for it gets a smaller rung the revision
published, and artwork without a manifest is limited to its type's medium rung.
Every other key resolves as held, without a lookup. Catalog reads never probe
storage or delivery.

Silo is the only writer to the assets store, and its collectors delete a
revision only after it is retired, so a published key stays in storage.
Nothing rechecks published artwork on a timer: on a request-billed bucket,
re-confirming every immutable object each week became the largest source of
read requests. On local storage, a published key that is nevertheless missing
is repaired when the server reads it: the signed artwork route and offline
downloads read the store, answer 404, and enqueue repair. On S3, clients read
objects without passing through the server. Objects removed there outside
Silo, such as after bucket loss or a restore onto a bucket the collectors have
since cleaned, are recovered by running `reconcile_artwork_cache` by hand. Its
verify sweep checks each row's stored key and every other size the revision
published. Provider artwork missing either is reset to its source for the
backfill to cache again. Other artwork is cleared only when its stored key is
gone; when only another size is missing, the intact original is kept and
reported, since clearing an upload loses it and a refresh does not restore a
locked sidecar or generated image.
Seek-preview sheets are the one asset that confirms delivery through an
external read endpoint before clients read them there (see
[trickplay](trickplay.md)).

Local URLs are root-relative, which is enough for clients of the API listener
and for the Jellyfin and Audiobookshelf compatibility listeners, which mount
the same signed artwork route so their cover redirects resolve on their own
port. Consumers outside the server, such as Discord embeds, anchor them to
`server.public_url` and send no image when it is unset. Offline download
artwork is served by the server itself, so it reads a signed local URL's key
from the assets store instead of requesting the route over HTTP.

Local storage publishes an object by writing to a temporary file, syncing it,
renaming it into place, and syncing the containing directory, so a crash after
`Put` returns cannot leave the catalog referencing a key the store does not
show.

Intro and credits markers that an external process places under
`markers/<file hash>.json` are read through the same store. The scanner reads
them for new and changed files only. It lists the prefix at most once a minute
per node and skips the per-file read while the prefix is empty, so a
producer's first markers apply to files scanned after the next check. A LIST
that fails or runs longer than five seconds counts as non-empty, and the
scanner reads markers for every file until the next check.

Profile avatars live in the operational store, so private S3 keeps existing
uploads and their presigned delivery even when artwork is local, and a local
backend serves them from the shared root with signed delivery. A public artwork
bucket alone does not enable avatar uploads: an S3 deployment without a private
bucket has no operational store, and uploads stay unavailable. Avatar URL
generation does not probe storage.

An avatar upload stores `original.<revision>.webp` and `w256.<revision>.webp`
under `profile-avatars/<user>/<profile>/`, where the revision is the hex SHA-256
of the encoded bytes. A new upload never overwrites the avatar a client is
loading, and the same image uploaded again lands on the same keys. The profile
names the versioned original and clients display the `w256` variant of the same
revision. A versioned avatar's link takes the Window like any revisioned key.
A replacement upload deletes nothing: earlier versions stay in the prefix until
the profile switches to a preset, the avatar is cleared, or the profile is
deleted; each of those removes the whole prefix. An avatar uploaded before
versioning keeps its `original.webp` and `w256.webp` keys and its short-lived
links until a new upload replaces it.
