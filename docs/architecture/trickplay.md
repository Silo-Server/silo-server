# Trickplay

Trickplay previews are the thumbnails a player shows while the viewer hovers
over or drags the seek bar. Silo generates them per media file, for the video
libraries whose `trickplay_enabled` setting is on (off by default), as JPEG
sprite sheets of thumbnails, or imports them from a sidecar another tool wrote
beside the video (see [Sidecars](#sidecars)), and publishes a manifest that
says how to cut them. `internal/trickplay` owns the queue, the manifests, and the storage
lifecycle; `internal/mediasample` decodes and tiles the frames (see
[media sampling](media-sampling.md#sheets)).

## Library setting

A library opts in through `trickplay_enabled` on the v2 library resources
(`createLibrary`, `updateLibrary`); `trickplay_supported` reports whether the
server can generate them (an assets store is configured), and
`GET /api/v2/libraries/capabilities` reports `trickplay: true`.
`trickplay_generate` (on by default, capability `trickplay_sidecars`) makes
previews with FFmpeg for files without a usable sidecar; off, the library only
imports sidecars and keeps the FFmpeg previews it already has. Changing
either, the library's type, or whether it is enabled runs a reconcile pass
right away on the server that handled the change; turning previews off,
disabling the library, or changing it to a non-video type deletes the
library's previews.

## The row

`media_file_trickplay` holds one row per media file of an opted-in library.
The row is both the file's place in the work queue and its published
manifest.

| State | Meaning |
|---|---|
| `pending` | Waiting for `available_at`, then for a server to claim it. |
| `running` | Leased by `lease_owner` until `lease_expires_at`. |
| `ready` | The last generation published. |
| `pending`, `available_at` = infinity | Parked: its library only imports sidecars and none is usable (`sidecar_status`). A scan seeing its sidecars change, the file changing, or the library generating again requeues it. |
| `unusable` | The file cannot yield sheets: four permanent-cause failures in a row (`no_stream`, `invalid_data`); it waits until the file changes. Rows marked `unusable` before `damaged_failures` existed got there on one such failure; the migration leaves them, and only the usual requeues (a changed file, a newer algorithm, an administrator's regenerate) bring them back. |

A row in any state may also carry a published manifest (`revision` and the
sheet geometry): a regeneration keeps serving the previous sheets until its
own publish.

## Claiming and leases

Every server works the queue; the work per file is independent, so nothing
serializes it across servers.

- A claim takes the due `pending` row of the newest file (the highest
  `media_file_id`) with `FOR UPDATE SKIP LOCKED`, after any rows an
  administrator queued for regeneration, so new files get previews before
  a backlog and a retry that has come due does not wait behind it. It
  leases the row with a fresh attempt token stored
  in `lease_owner`. It records the file's size, hash, and duration at that
  moment (`source_*`).
- The worker renews its lease while it runs. A lease that runs out, because
  its server died or stalled, is reclaimed by the next reconcile on any
  server: the row returns to `pending` as a failure and backs off.
- Uploads go under a revision chosen just before the first upload
  (`work_revision`). Revisions are random positive 63-bit numbers, never
  sequence values: they name storage prefixes served as immutable, so they
  must not repeat after a database restore.
- Publishing and finishing are fenced on the lease: they lock the row and act
  only while that attempt token still holds it in `running`. Heartbeats and
  uploads require the same token, so reclaiming a job on the same API server
  cannot authorize an earlier attempt. A worker that lost its lease changes
  nothing.
- A failure backs off 15 minutes, 1 hour, 6 hours, 1 day, then a week. A
  permanent cause counts and backs off the same way, because storage that
  serves bad bytes during an outage looks like a damaged file to ffmpeg.
  `damaged_failures` counts permanent causes among the row's latest
  failures; the fourth in a row marks the row `unusable`. Any other
  failure, an expired lease, a changed file (size, hash, or duration, as
  the stale check compares them), a publish, or a requeue (regenerate,
  recipe or tone-map change) starts the count again. A cause that is the
  server's own (a shutdown, no transcode node to run on) returns the row
  without counting a failure.

`recipe_version` is the newest queue version (`AlgorithmVersion`) that has
touched a row. A server claims, requeues, and invalidates only rows at or
below its own version, so servers on different versions during a rolling
upgrade never undo each other's work: version 2 servers import sidecars,
which version 1 servers would replace with FFmpeg sheets. How sheets are made
is versioned separately, in the recipe string (`sheetsVersion`), so raising
the queue version regenerates nothing. The one exception is the HDR
conversion check (reconcile step 5), which servers at the same version but
with a different classification can repeat, at most once per walk of the
queue.

## Reconcile

A reconcile pass, on any server, brings the queue in line with the catalog,
each step bounded to 5,000 rows. Full batches continue immediately. A pass
yields the cluster lock after four batches and schedules a continuation,
so a large library drains without waiting for the next scheduled task:

1. Reclaims expired leases, as above.
2. Adds the probed video files (with a duration and a video stream) of
   opted-in libraries that have no row.
3. Deletes the rows of libraries that opted out, are disabled, or no longer
   have a video type; their sheets are queued for deletion.
4. Requeues finished and parked rows whose sheets no longer fit: made by an
   older algorithm, with other settings (`published_recipe`; FFmpeg sheets a
   library that stopped generating keeps are left alone), in another store,
   or from a different file; whose sidecars a scan saw change
   (`observed_sidecar_fp` differs from `evaluated_sidecar_fp`), which also
   wakes a row backing off after failures; or parked in a library that
   generates again. An `unusable` or parked row is requeued
   when its file changes. A requeue forgets `sidecar_status`, so the next
   attempt reads the sidecar again.
5. Checks the HDR conversion of the finished rows among the next 5,000 queue
   rows, in file order from a cursor kept in the database
   (`trickplay_tone_map_cursor`), so the whole queue is covered over successive
   passes on whichever servers run them, at a bounded cost per pass. Rows
   checked do not continue a pass; only a full batch of requeues does.
   `tone_map_source` records the conversion the published sheets were made with
   (`toneMapKey`: `none`, `best_effort`, or the `tonemap.SourceKind`). It does
   not say whether a Profile 8.1 RPU was applied, so sheets made from the base
   layer are kept. A row
   whose file's catalog facts now call for another one is requeued: a rescan or
   backfill rewrote its color facts without changing the file, such as an HDR10
   file first recorded as limited range and later as full range. Requeuing,
   here and in step 4, clears `tone_map_source`, so sheets a server that does
   not record it republishes are adopted rather than requeued again. A row
   without one (published before the column existed) takes the conversion its
   facts call for, except `pq_full_range`, which arrived after sheets were
   first published: those are made again. A server whose classification of the
   same facts differs from another's requeues an affected file at most once per
   walk of the queue while both run.

## Generation

Every API server runs a `trickplay.Service`. It claims files while it has a
free worker slot (`playback.trickplay_workers`, default 1, applied live),
and runs each file at idle CPU and I/O priority:

- The recipe comes from the settings in force at claim time:
  `playback.preview_image_width` (default 300, shared with chapter
  thumbnails, which a new width also remakes) and `playback.trickplay_interval_seconds` (default 10, at least
  5). A width up to 320 gets a 10x8 grid; wider thumbnails get fewer tiles
  so a sheet stays at most 3200 pixels wide. Eight rows also keep the tallest
  decoded tiles within the sheet height limit. JPEG quality is fixed at 80.
- A tile's height follows the display aspect ratio read from the execution
  probe, including a 90-degree display matrix, rounded to an even number.
  The manifest records the extractor's actual tile height; chunks with
  different heights fail without publishing.
- Thumbnail k is sampled at the middle of its interval,
  `k*interval + interval/2`, the last one a second inside the file, so it
  shows what plays in `[k*interval, (k+1)*interval)`.
- The first `mediasample` Sheets request covers one sheet to learn actual
  display geometry. Later requests cover at most 16 sheets and 32 million
  pixels, keeping high-entropy JPEG responses within the bounded node limit; a longer file
  takes several runs, which bounds each run's memory: a run holds every tile
  it decodes until its repairs are done. Each run seeks to the
  keyframe before each sample rather than reading the whole file
  (`Samples`); see [media sampling](media-sampling.md#sheets). AVI files,
  whose index seeks poorly, are read in one pass (`ReadThrough`), and
  containers without a keyframe index (MPEG-TS) always are.
- A run uses two threads. For a software list run over an indexed Matroska
  file, they go to two ffmpeg readers that split its samples (`Request.Readers`;
  see [parallel readers](media-sampling.md#parallel-readers)). A node that
  predates the option ignores it and uses one.
- A list run's missing and repeated cells are read again before the sheets
  are encoded ([repairs](media-sampling.md#repairs)): samples a container
  without keyframe flags (VC-1 in Matroska) or an HEVC picture-order
  collision left without a frame, and samples a GOP longer than the interval
  gave the previous sample's keyframe. `SheetFrames.Refined` counts them.
- HDR and Dolby Vision sources are tone mapped (`tonemap.NeedsToneMap`) in
  software after scaling, on GPU attempts too, so software tone mapping is
  always allowed. The request names the base signal `tonemap.ResolveSource`
  classifies the file's catalog facts as (`ToneMap.Source`), and every
  attempt converts it with the chain playback converts it with in software:
  a Dolby Vision base (Profile 5, compatibility id 0) only through
  `tonemapx`, which applies its RPU, HLG with the HLG transfer. A file the
  facts cannot classify keeps the best-effort chains, except a legacy row
  whose catalog names Dolby Vision Profile 5, which takes the Dolby Vision
  signal: no chain without its RPU can show that base.
- Hardware decode follows `playback.hw_accel` and `playback.hw_device`
  (QSV, VAAPI, VideoToolbox, and NVENC's CUDA decoder), with a software
  attempt after a hardware failure, except when the hardware attempt on this
  server found no video stream (`no_stream`). A GPU that cannot decode the codec fails
  its attempt as `unsupported`, logged at debug rather than as the
  accelerator's first failure. An FFmpeg crash is logged as a
  warning on the server or node that ran it, in a repair and in software too,
  unless the attempt was canceled or timed out by then.
  Attempt timeouts grow with the samples: two minutes plus half a
  second a sample on hardware, two seconds a sample in software. A
  reference-picture read gets the chunk's playing time on top (see
  [media sampling](media-sampling.md#sheets)), and a request to a node
  waits that long too.
- A file selected for local extraction that this server cannot read
  (an offline mount) is given back for an hour without counting a failure;
  `invalid_data` and `no_stream` are permanent causes, which back off until
  the fourth in a row marks it unusable; any other failure counts and backs off.
- ffmpeg runs are recorded under the `trickplay` subprocess workload.

The Queue Seek Previews task runs a reconcile pass at startup and every 15
minutes, on one server at a time. A server also reconciles as soon as it
reads a new width or interval (it rereads the settings every minute), so a
settings change does not wait for the next pass.

Chapter thumbnails without the current width enter their existing worker
queue at startup and after a width change. Missing first images stay pending
while extraction runs, and workers recheck the live width after saving, so
a settings change during extraction keeps a follow-up queued.
A coordinator reads pages of 25 files by
ID and waits when the normal queue already holds 25 requests. It checks
queued and running replacements every minute. When all remaining images are
cooling down, it defers catalog scans until the earliest retry deadline;
both file and chapter deadlines apply. During that wait and after completion,
it polls only the eligible library IDs in `media_folders`;
a changed width or library set starts another backfill. This picks up a newly
enabled library or chapter-thumbnail opt-in without rescanning every file's
chapters while settings are stable.
Each chapter worker takes a database advisory lock for its file before
reading chapters and holds it through extraction, upload, and save. Its
session comes from the query pool, with a shared limit of one quarter of
its connection budget (at least one and at most four). Workers wait for
session capacity without opening a connection, retaining queued requests
for files that do not have chapters yet. Cancellation stops that wait. A one-connection query pool uses one capped separate lock session
so extraction can still query settings and library state. Chapter
locks explicitly unlock and return healthy borrowed sessions to the pool,
restoring their diagnostic application name. Broken sessions and the capped
separate session are closed. Chapter state commits use the lock session; a worker whose connection dies cannot
save after another replica takes over. Encoded image hashes make output
keys immutable: different bytes use different chapter-index directories, so
an upload that finishes after lock loss cannot overwrite the replacement.
Legacy numeric chapter-index paths remain readable.
Normal requests on another replica skip that file while the lock is held.
Playback priority requests retain their target in the local queue and retry
after a one-second delay, letting workers serve other files in the meantime.
A newer target replaces the retained target. The next admitted request
rereads chapter state. The coordinator retries any replacements left
pending. Images replaced at another width stay stored for at least 48 hours and
until every issued URL expires. The chapter URL resolver records actual
expiry in the deletion queue before returning a URL. It holds file row
locks against chapter updates and deletion, verifies the exact image is
still referenced, and withholds stale URLs. File deletion carries the latest
child image deadline to the parent prefix, including displaced widths.
Protection survives replica setting differences and server restarts. Reusing
a width postpones its queued deletion before writing and keeps any longer
issued expiry; the upsert waits for an active collector to finish.

### Transcode nodes

`playback.trickplay_execution` moves the decoding to transcode nodes:
`local` (the default) decodes on the API server, `prefer_transcode_nodes`
uses a node when one can take the run and decodes locally otherwise, and
`transcode_nodes_only` gives the file back to the queue for a minute,
without counting a failure, when no node can take the run. When a node ran
the file and no node made its sheets, the failure counts and backs off as it
would locally. The API server keeps the claim,
the lease, and the uploads; a node only decodes and tiles
(`POST /trickplay/extract`, see
[worker protocol](worker-http-protocol.md)).

- A node is eligible while it is enabled, healthy, its stored capability
  report is current (the hash its last health check named matches it, once a
  check has run), and that report advertises the
  `trickplay_extract_v2` transport feature, so nodes that would ignore the
  tone-map source signal (`trickplay_extract_v1` alone) are never sent
  work. Nodes keep advertising v1 for older API servers. The API server reserves capacity through the node planner shared
  with playback and downloads and chooses among nodes by available capacity
  and load. Those provisional reservations belong to one API process; a node's
  reported load accounts for work accepted from other replicas.
- A node takes up to `playback.trickplay_node_capacity` runs at once
  (default 1, at most 64, applied live, counted across every API server that
  sends it work) and refuses the next at once with `node_busy` rather than
  queueing it. Each run counts in the node's reported active jobs, so it
  takes one of the node's `max_jobs` slots from playback while it runs. `node_busy`, `node_unavailable`, a
  refused request, or a connection that drops moves the run to the next
  node. A node whose ffmpeg cannot open an input its source grant approved
  (such as a file its user may not read) answers `input_unreadable`, which
  does not count against the file: it moves on like `node_unavailable`.
  `unsupported` (the node's ffmpeg lacks a filter, decoder, or device the run
  needs) also moves on and, in `transcode_nodes_only` mode, counts against the file, as when this server's
  own ffmpeg lacks it, unless another node that may have it was busy or at
  its job cap. Another
  transient sampling failure also tries another node, followed by local
  extraction in `prefer_transcode_nodes` mode. In `transcode_nodes_only` mode
  it counts against the file when no node makes the sheets. Only a
  `permanent` sampling failure ends the attempt as a permanent cause, as it
  would locally.
- Remote extraction opens the file through a
  [source grant](transcode-nodes.md#source-grants). Minting the grant stats the
  file on the API server, so the API server's media mount must be readable;
  when it is not, the node counts as unavailable.
- The request carries a hardware attempt and a software attempt; a node
  whose accelerator cannot decode drops the hardware attempt.

## Sidecars

[Media Preview Generator](https://github.com/stevezau/media_preview_generator)
and Jellyfin or Emby themselves can write previews beside a video. Silo reads
two layouts, with the video's file name minus its extension as `<stem>`:

- A Jellyfin "saved with media" folder, `<stem>.trickplay/<width> -
  <columns>x<rows>/<n>.jpg`: full-grid sheets, black after the last
  thumbnail. The resolution folder whose width is closest to the recipe's
  and whose sheets fit 3200 pixels is copied as it is, once every sheet
  decodes as a JPEG of the folder's grid. A tile's width is the
  sheet's width over its columns, so portrait video, which writers scale to
  narrower tiles, keeps its own. The layout records no interval, so it is the
  journal's when it names one (below), else `playback.trickplay_interval_seconds`.
  Without a frame count, Silo allows one sheet more or fewer than expected.
  It estimates the frame count from the last visible tile and allows up to two
  extra frames. For more than 15 expected frames, at least two thirds must be
  visible. This tolerates dark endings, but a small interval mismatch can still
  put previews at the wrong times. Silo and the writer should use the same
  interval (both default to 10 seconds).
- An Emby/Roku BIF file, `<stem>.bif`, `<stem>-<width>.bif`, or
  `<stem>-<width>-<interval>.bif`. Its index gives the interval (timestamps
  in units of the header's multiplier, which Media Preview Generator sets to
  the interval with timestamps 0, 1, 2...; other writers leave it 0, meaning
  1000 ms, and count seconds) and the frame count, which must fit the
  duration to within 5%. Its frames are drawn onto sheets of Silo's grid for
  their size and encoded at quality 80. The longest matching video stem wins.
  If both `Clip.mkv` and `Clip-2.mkv` exist, `Clip-2.bif` belongs to `Clip-2.mkv`.

A `.trickplay` folder is tried first, then BIF files by how close their names'
width and interval are to the recipe's, four sidecars at most. An optional JSON journal beside the
sidecar (`<resolution folder>/0.jpg.meta` or `<bif>.meta`), as Media Preview
Generator writes it, schema 1, names the source file by
`source_fingerprint` (`[dev, ino, size, mtime_ns, ctime_ns]`, of which only
the size and modification time are compared, to within a second) or by
`source_size` and `source_mtime`. A journal naming another version of the
video makes the sidecar stale; a missing or unrecognized journal, or one this
server may not read, proves nothing, and an error reading one that is there
retries the job. A writer may add `interval_seconds` and `frame_count`, which a
Jellyfin folder otherwise lacks; the frame count must fit the duration to
within 5%, as a BIF's must.

Reading goes through an `os.Root` on the video's folder, opening files
non-blocking and only as regular files with size caps, and folders only once
a stat shows a folder (a FIFO named like one would block the open), and
uploads exactly the bytes it validated. A Jellyfin folder's sheets, stored as they are, may
take no more than their pixels as raw RGB, so padded or hard-linked sheets
cannot fill the store, and the sheets one job stores across every sidecar it
tries 1 GiB in all, BIF sheets included, which Silo encodes from frames that
may take far less; a job stops trying sidecars once it reaches that. An
import also decodes no more than 4 Gi pixels of sheets or frames. Imported sheets publish under `published_recipe`
`sidecar_trickplay:<recipe>` or `sidecar_bif:<recipe>`, so a settings change
reads them again.

- A job lists the video's folder first. With a usable sidecar it imports it.
  Otherwise it records what it saw (`evaluated_sidecar_fp`, `sidecar_status`)
  and FFmpeg makes the sheets, or, in a library that only imports, parks the
  row, keeping published FFmpeg sheets of the file as it is now and queuing
  any others for deletion. A sidecar refused partway gives up the revision it
  started uploading. A sidecar already refused and unchanged since is not read
  again until a requeue or a regenerate forgets the verdict; a reconcile pass
  requeues one refused under other preview settings (`sidecar_recipe`), such
  as a `.trickplay` folder made at an interval Silo has since been set to.
- A sidecar that vanished or changed while it was read returns the row for a
  minute. A sidecar this server may not read, such as one another media
  server wrote under its own user, is invalid, as is a file where a folder
  belongs or a dangling link. An I/O error counts as a failure. A server that
  cannot list the folder, or reads the file through a relay, hands the file back for an hour
  when a scan saw a sidecar there or the library only imports, and otherwise
  generates as before.
- Video library scans record the `.trickplay` folders and `.bif` files of the
  directories they read (`scanner.TrickplaySidecarListing`), from listings
  the walk already makes. After the scan, `Service.CheckSidecars` fingerprints
  the sidecars of each queued file in those directories (names, sizes, and
  modification times to the second of each BIF, folder, sheet, and journal;
  no device or inode numbers, which differ between mounts) into
  `observed_sidecar_fp`, and a reconcile pass
  requeues rows whose fingerprint differs from the one their last attempt
  read, including one backing off after failures. A sidecar written while a
  job runs is therefore picked up after it finishes.
- Real-time monitoring and autoscan resolve a change to a `.bif` file, a
  `.trickplay` folder, or anything inside one to a scan of the video's folder
  (`scanner.TrickplaySidecarOwner`, used by `internal/scantrigger` beside the
  rule that widens a `Subs/` folder), so a sidecar that appears or disappears
  is checked within seconds. As for other sidecars, a change directly under a
  flat library's root waits for the next library scan.
- A library that only imports is skipped by the HDR conversion check
  (reconcile step 5): it keeps whatever sheets it has and cannot make new ones.

## Serving

A manifest is served only while all of these hold:

- its library still has `trickplay_enabled` on;
- the row has a published `revision`;
- `store_identity` is the assets store's current identity;
- the file is the one the sheets were made from: the same size, the same
  hash when both sides have one (a hash may be computed later or not at
  all), and a duration within two seconds (probes round differently).

Sheets are stored at `trickplay/<media_files.id>/<revision>/<index>.<revision>.jpg`
in the assets store. The revision repeats in the file name so that
`artworkkey.Revision` reads it: the artwork route then serves sheets as
immutable, and signed sheet URLs stay stable for the 72-hour window. The
local route and S3 objects send the public 30-day `Cache-Control`
(`artworkkey.CacheMonth`) for a sheet whose two revisions match.

## Reading previews

Players read previews through the native API:

- `getWatchState` marks each version `trickplay_available`, from one batched
  query over the item's files (`catalog.TrickplayAvailability`); batch detail
  reads share a lookup over all files on the page. A failed
  lookup leaves every version without previews rather than failing the
  detail.
- `GET /api/v2/watch/{id}/trickplay?file_id=` returns one file's manifest:
  the interval in milliseconds, the thumbnail size, the grid, the thumbnail
  count, one signed URL per sheet, and when those URLs expire. It serves only
  a file among the versions the watch detail lists for the caller, so it
  applies the same access rules. Every sheet is signed or the manifest is
  withheld: clients cut thumbnails by index and cannot skip a sheet.
  Standard S3 delivery uses direct presigned URLs, and local storage uses
  signed `/api/v2/artwork/...` URLs. S3 with a separate public or
  token-authenticated read endpoint uses the endpoint's URLs only for a
  revision whose `delivery_scope` matches the current endpoint
  configuration, and the signed server route for any other. The server route
  reads the storage API, so endpoint lag cannot hide newly published sheets.
  Issued URLs protect the revision through their latest expiry; clients read
  the manifest again after `expires_at`.
- With such an endpoint, a generation fetches its last uploaded sheet through
  it before publishing and records the scope when it answers; an endpoint
  shows a generation's writes in about the order they were made, so one
  ranged GET per revision stands for every sheet. A
  revision that misses, one published before the endpoint was configured, or
  one recorded under another scope is checked again by each server's
  background pass (`internal/trickplay/delivery.go`), every 15 minutes: it
  claims revisions not checked in that time, a batch at a time, and stops at
  a probe error or a batch that confirms nothing, so a broken endpoint is not
  probed for the whole backlog. Scope is compared when the manifest is read,
  so during a rolling restart a server reads a revision another configuration
  confirmed as unconfirmed and signs the server route; servers on the two
  configurations may record their own scope over each other's until every
  server runs the new one.
- Playback capabilities advertise `trickplay_v1`.

Thumbnail i shows `[i*interval_ms, (i+1)*interval_ms)`; it sits on sheet
`i / (tile_columns*tile_rows)`, at column `i % tile_columns` and row
`(i % (tile_columns*tile_rows)) / tile_columns` of that sheet.

## Administration

Administrators see and steer generation through three acting-admin
operations (`internal/trickplay/admin.go`):

- `getAdminItemTrickplay` reports each of an item's media files (a series
  covers every episode file): its state, `off` when the library does not
  generate previews, whether players are served previews now, the failure
  count and last error, the published sheets' size, where they came from
  (`source`: `generated`, `sidecar_trickplay`, or `sidecar_bif`), and why the
  file has no sidecar previews (`sidecar_status`: `awaiting_sidecar`,
  `sidecar_stale`, or `sidecar_invalid`). Failures stay visible here rather
  than only in logs.
- `regenerateAdminItemTrickplay` requeues the item's rows ahead of the
  backlog and clears their backoff and sidecar verdict, including `unusable`
  and parked rows. A row being
  generated is left to finish, and published sheets keep serving until the
  new ones publish. It checks the current library setting and answers 409
  `capability_disabled` when none of the files belongs to an opted-in
  library. Eligible files not yet reconciled are queued by the same request. A replay after the work
  finishes makes the previews again, so it is non-retryable.
- `listAdminTrickplayLibraries` counts each enabled, opted-in video library's
  generation states, with `trickplay_generate` and the pending files parked
  until a usable sidecar arrives (`awaiting_sidecar`). Files marked
  missing are excluded from generation counts; they count again if they return.
  Present tracked files that become ineligible count as `unusable`. Ineligible files never
  added to the queue are excluded. Retained published sheets, including those
  for missing files, still contribute to storage bytes.

## Deletion

Sheets are deleted per revision through `blob_gc_queue` (see
[blob storage](blob-storage.md)):

- Publishing queues the revision it displaces; finishing without publishing,
  and reclaiming an expired lease, queue the revision the work had started
  uploading. Both happen in the transaction that changes the row.
- A trigger queues the revisions of every deleted row, whether reconcile
  removed it (step 3 of [Reconcile](#reconcile)) or its media file was deleted
  (the cascade).
- Displaced and abandoned revisions wait at least 48 hours. Before serving
  a manifest, the reader protects its exact published revision until the
  latest expiry of all signed sheets. Publication and deletion carry that
  recorded expiry into the queue, so already issued URLs keep working
  across regeneration, opt-out, deletion, and resolver setting changes. A
  revision replaced while signing is withheld.
- The collector deletes a revision only while no row publishes it and no
  running generation uploads under it; the orphan sweep catches revisions
  nothing queued.

The orphan sweep persists each namespace's continuation cursor under the
store identity, so a bounded run resumes rather than repeating the first
pages. A prefix split across runs carries its newest object time and stays
unqueued until the full prefix has been listed. Errors or an anomaly keep
the prior checkpoint; finishing a namespace clears its cursor, and changing
stores starts a new walk.

Chapter replacement queues displaced image keys in the same database transaction
as the chapter update, preserving any later issued URL expiry. This covers a
worker exit before its idempotent retirement scheduling and chapter clears.
