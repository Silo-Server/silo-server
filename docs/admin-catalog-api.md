# Catalog administration API

Catalog source discovery uses acting-administrator authorization. These endpoints
expose server paths and storage keys intentionally for catalog administration.
Ordinary profiles cannot use them.

| Endpoint | Result |
| --- | --- |
| `GET /api/v2/admin/catalog/import-sources` | One storage page, filtered to catalog seed bundles |
| `GET /api/v2/admin/catalog/local-import-sources` | Local catalog seed files, ordered by path |
| `GET /api/v2/admin/filesystem/browse` | Subdirectories with resolved `path` and `parent` |

All three accept `limit` (1–200, default 50) and an opaque `cursor`. Results have
`items` and `page`, including `has_more` and an optional `next_cursor`. Cursors are
bound to the operation and caller; filesystem cursors also bind the requested path
and name prefix. Changing those filters starts a new listing.

Storage discovery makes one bounded S3 listing request per API request. A page can
contain no matching bundles and still have `has_more: true`; clients must retain
its continuation cursor. Storage order follows the provider's listing order,
not modification time. Local listings use ascending path order. The web offers
explicit continuation controls and does not drain every page in the background.

Filesystem browsing accepts `path` (an absolute path, defaulting to the filesystem
root) and optional `name_prefix` (case-insensitive). Prefix filtering happens
before pagination so autocomplete can find folders outside the first unfiltered
page. Directory symlinks are followed; broken links and ordinary files are omitted.
Local seed discovery accepts regular `.json.gz` files and links to those files.

Local directory enumeration reads fixed-size batches and retains only a bounded
page of candidates. It still scans the directory to establish ordering. Results
reflect the responding server's filesystem and are not a snapshot across pages;
concurrent additions and removals may change later pages. A missing configured
local seed directory returns an empty listing; a missing explicitly browsed
directory returns not found.

## Catalog item lookup

`POST /api/v2/admin/catalog/items/lookup` (`lookupAdminCatalogItems`) resolves
up to 200 internal or external references (`content_id`, `imdb_id`, `tvdb_id`,
or `tmdb_id` with `type` `movie` or `series`) in request order, optionally
scoped to `library_id`. Each title appears once, at its first match. If several
references identify the same title, the result positions can differ from the
request positions. Unresolved or ambiguous references are returned in
`unmatched` correlated by zero-based request `index`. `include_people` and
`include_file_paths` follow the same rules as `listAdminCatalogItems`
(`include_file_paths` requires a login session, an unscoped key, or
`admin:catalog:paths`). Admitted to `admin:monitor:read` and
`admin:catalog:paths`, and advertised by `item_lookup` and
`item_lookup_max_items` on `GET /api/v2/admin/catalog/capabilities`.

## Catalog item listing

`GET /api/v2/admin/catalog/items` (`listAdminCatalogItems`) lets an administrator,
or a tool holding an administrator's key, mirror the video catalog. Unlike the
discovery operations above it returns no storage keys, and file paths only on
request (see `include_file_paths` below).

It lists movies, series and episodes that have a membership row in an enabled
library. Books, podcasts and their episodes are left out, as are items that only
a disabled library holds and episodes the metadata provider knows but no library
has. Items come in ascending `content_id` order (byte order), movies, series and
episodes interleaved, with `limit` 1–200 (default 50) and an opaque `cursor`.

| Filter | Effect |
| --- | --- |
| `library_id` | Items present in that library |
| `type` | `movie`, `series` or `episode` |
| `added_after` | Items whose `added_at` is at or after the instant |
| `content_ids` | Only these items; repeat the parameter, at most 200 |

The cursor is bound to the caller, `limit`, and every filter; a changed filter
starts a new listing. `content_ids` is a set, so repeating or reordering ids
keeps the cursor. Ids that are not present movies, series or episodes are left
out without an error, which is how a caller learns an item left the catalog.
Each page is read in one snapshot with at most two statements, whatever it
holds, or three with `include_people`; `include_file_paths` adds none. Later pages read the live catalog, so an
item added behind the cursor appears on the next full pass, not this one.

Each item carries `content_id`, `type`, `title`, `year`, the provider ids, and
`library_ids`: every enabled library it is present in, whatever `library_id`
filters. A movie or series also has `status`, its metadata match state. An
episode has `series_id`, `series_title`, `season_number` and `episode_number`;
its `year` is its air-date year.

`poster_url` is the card-size poster of a movie or series, or of an episode's
series, and is absent only when there is none. It is always a path on this
server, never a metadata provider's or the artwork store's URL, so a tool that
may contact only this server can load it: cached art comes through a signed
`/api/v2/artwork/...` path and art not cached yet through a signed
`getItemPoster` link (see "Admin poster URLs" in [images-api.md](images-api.md)).
The URL expires: read it again from a later page rather than storing it.

A movie or series also carries its stored metadata, so a tool can match rules
across a library without reading each item as a profile: `genres`,
`content_rating`, `studios`, `networks` (a series' broadcasters), and the four
stored ratings `rating_imdb`, `rating_tmdb` (both 0–10), `rating_rt_critic` and
`rating_rt_audience` (percentages), and its dates as `YYYY-MM-DD`:
`release_date` (a series may store its first air date here too), and on a
series `first_air_date` and `last_air_date`, the latter as the metadata provider
reports it. These are the stored values, not translated
into any profile's language and not narrowed by any profile's access. Like the
metadata editor, the listing serves every stored rating, whether or not title
pages show that source (see "Ratings on title pages" in
[catalog-api.md](catalog-api.md)). Each field is absent when empty or unknown.
Episodes carry none of them, only their own `air_date`; read the rest from the
series row named by `series_id`. A season's last air date is the latest
`air_date` among the episode rows with that `season_number`.

`include_people=true` also returns `cast` (actors and guest stars, in credit
order) and `crew` (every other credit, with its `job`) on movies and series, in
the item detail's credit shape without photos: `photo_url` and
`photo_thumbhash` are always absent. Like every filter, it is bound into the
cursor. Credits make a page larger: a 200-item page with typical metadata
holds several thousand credits, about a megabyte of JSON. A person's credits
are read live, so renaming or merging a person changes every item they are
credited on without a `catalog.item.changed` event; a mirror that keeps credits
picks that up on its next full pass.

`added_at` is when Silo first saw the item. Without `library_id` it is the
earliest first-seen time across the item's enabled libraries. With `library_id`
it is the item's first-seen time in that library, and `added_after` compares that
value. A membership lasts while the item has a present file there; when its
files go missing and return (a replaced release, a mount outage) while the
missing file rows are still kept, the original time is restored. `added_at` is
not a change cursor: metadata edits, refreshes and file replacements do not move
it, so a mirror cannot find changed items by polling it.

`versions` lists every present file of the item in an enabled library, ordered by
`file_id`, extras excluded. A series has none of its own (`[]`); each episode
lists its files, and a file spanning several episodes is listed under its first.
A multi-part movie lists each part as its own version. Each version has
`file_id` and `library_id` (opaque strings), `resolution`, `codec_video`,
`dynamic_range` (`sdr`, `hdr10`, `hdr10_plus`, `hlg`, `dolby_vision`, or
`hdr_unknown` for a file flagged HDR without track details), `codec_audio`,
`audio_channels`, `atmos`, `container`, `bitrate_kbps`, `file_size` in bytes, and
`edition`, the display label. Video fields describe the file's primary video
track. Audio fields all describe one track, the one playback picks when the
viewer has no language preference (the file's default track, else its first);
a file-level value
fills a field that track lacks. Fields the scanner has not probed are absent.

`include_file_paths=true` also returns each version's `file_path`, so a tool
can match files without reading every item. It is the path the scanning server
stores, in that server's filesystem; a tool on another host maps it through the
library's `paths`. Bytes of a file name that are not valid UTF-8 are stored as
private-use code points, so a byte-exact comparison fails on those names. A
login session, an unscoped administrator key, or a key holding
`admin:catalog:paths` may send it; any other scoped key, such as one holding
only `admin:monitor:read`, receives `403 permission_denied`, never a page
without paths. Like every filter, it is bound into the cursor. A changed path
raises `files_changed`.

To keep a mirror current between full passes, subscribe to the `catalog` channel
of the v2 events socket. An API key with the `admin:monitor:read` scope can mint
its ticket (see [realtime-api.md](realtime-api.md#api-key-handshake)), as can an
administrator's access-token login session. Administrators receive `catalog.item.changed` with
`change` `added`, `removed` or `files_changed`, carrying ids only (see
[realtime-api.md](realtime-api.md#catalog-item-changes)); fetch the named items
with `content_ids`, and drop any the listing no longer returns. Fetch on
`metadata_updated` too: titles, years and provider ids change through it.

`GET /api/v2/admin/catalog/capabilities` reports `item_listing`,
`item_listing_max_content_ids`, `item_change_events`, true when the socket
carries those changes, `item_match_hints`, true when
`GET /api/v2/admin/items/{id}/match/hints` is served, `item_metadata`, true
when items carry the stored metadata above and the listing accepts
`include_people`, `item_file_paths`, true when this caller may send
`include_file_paths`, `item_posters`, true when items carry `poster_url` under
that rule, `item_metadata_reset`, true when
`POST /api/v2/admin/items/{id}/refresh-metadata` accepts `mode: "reset"`,
`metadata_listing`, true when `GET /api/v2/admin/metadata/items` is served,
`lock_changes`, true when metadata edits accept `lock_fields` and
`unlock_fields`, `image_slot_locks`, true when `locked_fields` takes one lock
per image and an image pick locks only that image, `episode_stills`, true when
an episode's image list offers stills and an upload accepts `type: "still"`, and
`custom_tags`, true when the metadata update accepts `custom_tags` and
`GET /api/v2/catalog/custom-tags` is served.

## Metadata item listing

`GET /api/v2/admin/metadata/items` (`listAdminMetadataItems`) feeds the
Metadata Manager. It lists movies and series that have a membership row in an
enabled library, in title order: the catalog's default sort key
(`LOWER(COALESCE(NULLIF(BTRIM(sort_title), ''), title))`), then `content_id`,
with `limit` 1–200 (default 50) and an opaque cursor bound to the caller,
`limit` and every filter.

| Filter | Effect |
| --- | --- |
| `library_id` | Items present in that enabled library |
| `q` | Case-insensitive substring of `title`, `sort_title` or `original_title`; `%` and `_` match literally |
| `type` | `movie` or `series` |
| `filter=locked` | The item, or one of a series' seasons or episodes, has a non-empty `locked_fields` |
| `filter=missing_artwork` | The item has no `poster_path` or `backdrop_path`, or a series has a season without a `poster_path` or an episode without a `still_path`, counting only seasons and episodes served by a present file in an enabled library (a multi-episode file serves every episode it spans), and with `library_id`, a file in that library |

`filter` repeats; an item must match each one. An empty path and the `-`
placeholder both count as missing artwork.

Each row carries `content_id`, `type`, `title`, `year`, `status`,
`library_ids` (every enabled library the item is in), `poster_url` (the same
server-path poster URL `listAdminCatalogItems` returns), `lock_count` (locked
fields on the item plus its seasons and episodes) and `missing_artwork`, by the
same rule as the filter, `library_id` included.

The operation requires `metadata_curation`. It runs that permission's library
gate (`Operation.LibraryScoped`) rather than its item gate, since a listing has
no single item to check. An acting administrator lists every library. A
delegated curator lists only titles whose every library membership, enabled or
not, is one of their assigned libraries: the rule the item gate applies before
an edit, so every listed title is one they may open and change.

## Export and import

| Endpoint | Acknowledgment |
| --- | --- |
| `POST /api/v2/admin/catalog/export` | `200` with synchronous gzip bytes |
| `POST /api/v2/admin/catalog/export-jobs` | `202` after a queued export job is persisted |
| `POST /api/v2/admin/catalog/import` | `200` after the catalog import transaction commits |
| `POST /api/v2/admin/catalog/import-jobs` | `202` after a queued import job is persisted |
| `POST /api/v2/admin/catalog/export-jobs/{id}/publish` | `200` with a saved signed download URL, or `409` when storage cannot presign |
| `GET /api/v2/admin/jobs/capabilities` | Whether artifact download and public links are supported |
| `GET /api/v2/admin/jobs/{id}/artifact` | Streams a completed job's artifact to a signed capability |

Export requests use JSON `{}` for the entire catalog or `library_ids` containing
opaque string IDs. Direct export declares `application/gzip` as its success
representation; request it with an appropriate `Accept` header. A JSON-only
`Accept` is refused with `406`. Errors still use `application/problem+json`.
Other operations retain JSON negotiation. Large exports should use background
jobs, whose exporter writes through a temporary file before storage upload.

Import requests use JSON with exactly one of `local_path`, `export_job_id`,
`artifact_key`, or `remote_url`, plus `conflict_mode` (`skip_existing` or
`overwrite_existing`) and `path_rewrites` (an array of `from`/`to` pairs, possibly
empty). Null fields and incomplete rewrite pairs are rejected before execution.
Missing root rewrites produce a validation problem with `path_rewrite_required`
field errors that explain the affected source roots.

Direct import runs the existing catalog transaction and returns its committed
counts. If a response is lost, callers must inspect the catalog before deciding
whether to submit again.

Import keeps a bundle's embeddings only when they come from this installation's
embedding model: the model in the recommendations embedding lock, or the
configured embedding model when nothing is locked yet. `embeddings_skipped`
counts the others; the embedding backfill embeds those items with the local
model. Import never writes the embedding lock. The web explicitly offers background execution or
"Import and wait"; it does not fall back between them after an error. All transfer
mutations disable automatic mutation and authentication retries.

Queued responses contain the existing typed administrator job and a `Location`
pointing to `GET /api/v2/admin/jobs/{id}`. An active job of the same kind produces
`409`; when available, `Location` identifies that active job. Persisting a job
acknowledges scheduling, not import/export completion or exactly-once execution.
The worker later opens the local path, downloads the remote URL, or reads the
storage object. Source bytes are not frozen at submission. Local paths must be
available on the worker that claims the job; remote content may change between
submission and execution.

An import job names its source in `source_label`: the remote URL, the local
file name, the artifact key's file name, or the English text `Export job <id>`.
An import queued with `export_job_id` also returns that ID as
`source_export_job_id`; clients that show the source should build their own
label from it, since `source_label` is not translated. Imports queued before the
server recorded that ID have only `source_label`.

The publish operation requires a completed export artifact. It saves a signed URL
with a seven-day signature lifetime and returns `job_id`, `url`, and `expires_at`.
It does not change the storage ACL. Repeating it returns the saved URL and original
expiry, even after expiry; it does not renew the link. Artifact retention or
removal can make the link unavailable before its signature expires.

Publishing needs object storage that can presign. A server storing artifacts on
local disk cannot produce a URL that works off the server, and publish answers
`409 conflict` there. Read `public_links` from
`GET /api/v2/admin/jobs/capabilities` before offering the action; the same answer
appears per job as `public_link_supported`.

## Artifact download

`GET /api/v2/admin/jobs/{id}/artifact` streams a completed job's artifact as
`application/gzip`. It is authorized by the `exp` and `sig` capability carried in
the job's `download_url`, not by a session, so the URL works in a browser tab
that sends no `Authorization` header — the same property the presigned storage
URL has. The capability is scoped to one job, expires with `download_expires_at`,
and answers `404` when it is absent, invalid, expired, issued for another job, or
when the job or artifact does not exist. Storage that is configured but
unreachable answers `503`.

Read `download_url` from the job rather than constructing this URL. An S3-backed
server returns a presigned storage URL there instead, and both forms are opaque.

## Catalog search status

`GET /api/v2/admin/catalog/search/status` (`getAdminCatalogSearchStatus`)
requires an acting administrator and reports the configured search provider, the
provider currently answering requests, Meilisearch health, index state, semantic
readiness, and links to the search maintenance tasks. Instants are UTC with
millisecond precision, `last_processed_event_id` is a string, and the task links
and media-type coverage groups are finite collections. A server without the
status service answers `503`.

`active_provider` describes the route requests actually take; it is not merely
the configured provider. `degraded` and the optional `degraded_reason` explain
temporary fallback or keyword-only operation. `index.rebuild_required` is true
when the active index's document schema does not match the current search
settings, or when Meilisearch no longer has it (for example after its data
directory was emptied); in that case `index.document_count` is 0 and searches
use PostgreSQL, while `meilisearch.healthy` still reports whether Meilisearch
itself answers. A status read learns that the index is missing from the
semantic capability probe, so it can take up to five minutes to show.

Background search maintenance runs at startup and every minute: it rebuilds a
missing or stale index, applies changed index settings to a current one in
place (not a rebuild, so not `rebuild_required`), then resumes incremental
event sync. When the prior index is known to have the same document and media
scope, Meilisearch continues serving keyword search while the replacement is
built; otherwise searches use PostgreSQL.

## Editions of a book

A book (`type: "book"`) groups the audiobooks and ebooks of one title. Silo
links them automatically by rules, and a curator can correct the result here.
Every operation requires the `metadata_curation` permission for every library
holding any of the editions, including libraries that currently hide the
edition's format. `GET /api/v2/admin/books/capabilities` returns
`state: "available"` on a server that supports these operations.

| Endpoint | Result |
| --- | --- |
| `GET /api/v2/admin/books/{id}/editions` | The editions, with `ETag` |
| `PUT /api/v2/admin/books/{id}/editions/{content_id}` | Links an edition, or every edition of another book. Returns the editions |
| `DELETE /api/v2/admin/books/{id}/editions/{content_id}` | Moves an edition to a book of its own. Empty `204` |
| `PUT /api/v2/admin/books/{id}/chosen-edition` | Sets `content_id` as the edition that describes the book, or lets Silo choose when empty. Returns the editions |
| `POST /api/v2/admin/books/{id}/editions/changes/{change_id}/undo` | Undoes that change. Returns the editions |

`{id}` must be a book, not an edition. The `PUT` and `DELETE` operations
require `If-Match` with the editions' `ETag` (which also changes when a scan
updates the editions): `428` if missing, `412` if stale.

Each change modifies only the books named in the request, and `{id}` stays the
target book's ID. Silo's automatic grouping runs asynchronously afterward: it
may add an edition tied to a linked edition by rules, or assign an edition's
catalog ID to a book that has none. See
[architecture/book-works.md](architecture/book-works.md#changes-by-hand).

**Link** records that the editions belong to the same book, so future scans do
not separate them. User state from two linked books (favorites, watchlist,
ratings, and collections) merges onto `{id}`; if a profile
rated both, the newest rating wins. Progress, files, and history stay on each
edition.

**Move out** records that the edition is not the same book as any of the
remaining editions, so future scans do not join them again. User state on the
book stays with the remaining editions.

**Undo** reverses the last change on a book for one hour, and is offered in
`undo` to any curator allowed to edit every library holding one of its
editions. A `PUT` response also includes `change` for what that request
changed; base an undo offer on `change`, not `undo`, because a no-op request
omits `change` while still carrying an earlier `undo`. After a move out (which
returns `204` with no body), re-read the editions; `undo` matches that move
when its `action` is `move_out` and its `content_id` is the moved edition's ID.

Undo restores the exact prior state, including each book's own fields and
locks, or returns `409` (`changed_since`) if an edition was deleted, changed
ID, or was linked or moved since. User state still matching what the change
left moves back to each book, while entries a person changed or removed since
stay as they left them. A server storing user data in SQLite files cannot split
lists merged by a link; it offers no `undo` for such a link and returns `409`
(`sqlite_user_store`), though moving the edition out still works. A second undo
of the same change returns `404`.

| Refused | Status |
| --- | --- |
| An `{id}` that is not a book, such as an edition | `404` |
| Linking an unknown item, or moving out or choosing an item that is not an edition of the book | `404` |
| Linking the book itself, a manga chapter, or an item that is not a book, audiobook, or ebook | `422` |
| Linking another book by ID when an administrator recorded that an edition of each are different books (`separated`); linking that edition directly is allowed and replaces the record | `409` |
| Linking an audiobook or ebook that has no book yet and is in no library (`not_in_library`) | `409` |
| Moving out the only edition (`only_edition`) | `409` |
| Undoing a change when one of its editions changed since (`changed_since`) | `409` |
| A library outside the curator's own | `403` |

## Person curation

`POST /api/v2/admin/people/{id}/refresh` waits for the existing provider refresh
(up to its two-minute deadline) and returns the typed `Person`. It differs from
the viewer refresh operation, which queues work. A missing person returns `404`;
a provider without person metadata returns a `503` dependency problem.

`PATCH /api/v2/admin/people/{id}` accepts optional `name`, `bio`, `birth_date`,
`death_date`, `birthplace`, `homepage`, `tmdb_id`, `imdb_id`, and `tvdb_id`.
Omission or null preserves the existing value. Empty strings clear values;
nonempty dates must use `YYYY-MM-DD`. Validation precedes persistence. Success
returns the updated `Person`, with its ID represented as an opaque string.
The existing update service reads and writes a whole person row; this API adds
no optimistic concurrency or durable replay guarantee.

Both operations require acting-administrator authorization, remain registered
when unavailable, and are non-retryable. Existing web editor actions disable
mutation retries and authentication replay.

## Metadata translation jobs

These item routes use the `metadata_curation` permission, including delegated
curators, rather than requiring a server administrator. The item in the URL
is checked by the item-scoped permission middleware.

| Endpoint | Result |
| --- | --- |
| `POST /api/v2/admin/items/{id}/metadata-translation` | `202` with the canonical translation job |
| `GET /api/v2/admin/items/{id}/metadata-translation/jobs` | `jobs`: the newest 50 jobs for this content ID |
| `POST /api/v2/admin/items/{id}/metadata-translation/jobs/{job_id}/cancel` | Empty `204` after a cancellation request |

Enqueue accepts `target_language`, optional `include_children`, and optional
`force`. Here and on the library prewarm below, `target_language` must be a
registered `language[-script][-region]` tag whose region is a country or a
numeric UN M.49 region (`es-419`, `ar-001`); private-use, extension, variant and
extlang forms, and `und`, `mul`, `zxx` and `mis`, are refused with a `422`
`validation_failed` Problem. A job fills only fields with no localized text; `force` also replaces
text an earlier AI translation wrote. Provider and manual text is never
replaced, and the repository enforces the same rule on every AI write.
Children default to included for item targets; season and episode targets
never include children, and neither do movies. The requesting account is
recorded by the service. When a pending or running job for the same target
and language already covers the request (it includes children whenever the
request does, and is forced whenever the request is), the service returns that
job, so its `include_children` and `force` can differ from the request;
otherwise the service persists and dispatches a job. `Location` identifies the
item's recent-job listing. Success does not mean translation has completed.
The existing metadata AI capability endpoint describes whether the translation
provider is configured.

Job IDs use opaque strings and timestamps use UTC millisecond instants. The web
polls while jobs are pending or running. Cancellation checks that the job belongs
to the authorized content ID before invoking the service; a mismatch returns
`404`. Cancellation of running work signals its local runner, so a `204` does not
promise that a running job has already stopped. Existing terminal jobs are a no-op.

Enqueue and cancellation have no durable request replay receipt. The web enqueue
mutation disables both mutation retries and authentication replay. The web has
no cancel control.

### Library prewarm

A server administrator can fill a whole library's missing translations ahead
of browsing. These routes require the acting-administrator role, not the
per-item curation permission.

| Endpoint | Result |
| --- | --- |
| `POST /api/v2/admin/libraries/{library_id}/metadata-translation` | `202` with the canonical translation job |
| `GET /api/v2/admin/libraries/{library_id}/metadata-translation/jobs` | `jobs`: the newest 50 prewarm jobs of the library |
| `POST /api/v2/admin/libraries/{library_id}/metadata-translation/jobs/{job_id}/cancel` | Empty `204` after a cancellation request |

Enqueue accepts only `target_language`. The job's `target_kind` is `library`
and its `content_id` is `library:{library_id}`. It walks the library's items that still
miss an overview, tagline, season overview, or episode overview in that
language, in title order, and translates each item with its seasons and
episodes. Items already in that language are skipped. A prewarm never forces:
provider, manual, and earlier AI text is kept. `fields_done` and `fields_total`
count items, and `progress_message` names the current one.

One prewarm translates one item at a time on a slot of the shared AI job
bound, and gives the slot back between items so queued on-view and subtitle
jobs run in the meantime. An item that fails is skipped and named in the
server log; three failures in a row stop the job, since then the provider
itself is failing. Translated items stay. Re-running after a failure, a cancellation, or a
restart resumes with whatever is still missing. An active prewarm for the same
library and language is reused. Enqueue and list answer `404` for an unknown
library; cancel finds the job by `library:{library_id}` alone, so a job of a
library deleted while it ran can still be stopped.

## Item metadata edits and refresh

`POST /api/v2/admin/items/{id}/refresh-metadata` accepts `mode: "quick"` (the
default), `mode: "complete"` or `mode: "reset"`. Supply `library_id` as a string to
choose a present file from that library for the scan. If none is available
in that scope the request fails before it queues a job. Omitting it lets
the resolver choose across libraries. The job records the resolved folder,
path and requesting account ID.
Success is `202` with the typed administrator job, a job `Location`, and
`Retry-After: 5`. Delegated curators receive the permitted job projection and
can poll their own item jobs. The web waits on that job; it does not equate
submission with completion.

`complete` clears the file links in the refresh scope and rescans it, so the
files are matched again. For a series, season or episode, the worker checks
that the files still belong to the requested series before clearing links
and claims. If a correction has moved them, the old job fails without
changing the new series. A job interrupted after clearing its own links
can resume the scan while the series still belongs to the library and
every cleared file still names that job. Another job cannot take over
the cleared scope. A podcast library keeps its links: the podcast scanner
finds a show through them and rewrites the show and its episodes from their tags
on every scan, so clearing them would replace the show and episode IDs that
favorites and progress refer to. An audiobook or ebook runs `complete` as
`reset`: the book scanners find a book only through its linked files, so
clearing them would give the book a new content ID and leave its progress,
favorites and provider IDs on the old one.

The match can merge the rebuilt movie or series onto the existing item that
holds one of its provider IDs, which keeps that item's content ID, files and
history. That item's values may come from a match the admin has since removed,
so a `complete` refresh of a movie or series ends like `reset` does: every
unlocked field other than the title and artwork, the credits and the rating
sources get the providers' values, empty when no provider has one. Unlike
`reset`, it keeps `locked_fields` and the values they hold. It clears only the
base row: the localization rows keep their descriptions in other languages,
including text the removed match wrote, and update only the titles the providers
send. A library whose metadata language isn't the
item's own keeps the base row's overview and tagline, as `reset` does. When a
provider in the chain fails to answer (the failures that fail a reset, and also an
enrichment provider whose key is rejected), it ends with a quick refresh instead
and keeps the values the providers leave empty. A season
or episode target ends with a quick refresh of that season or episode.

`reset` is Reset to Provider: a quick refresh of the movie, series, season or
episode that also removes its `locked_fields` and gives every lockable field,
the credits and the rating sources the providers' values, empty when no
provider has one. A season or episode the providers don't list is emptied too.
A refresh keeps a stored value a provider sends empty, because it can't tell a
value the provider lacks from one it failed to send; a reset clears it. So a
reset fails, and the target keeps its values and locks, when a provider in the
chain fails to answer, including a search and a fallback-language lookup. A
not-found answer, or an enrichment provider whose key is missing or rejected, doesn't fail
it, nor does a lookup in another metadata language that only refreshes a season's or
episode's localization row after the reset. A reset of an item pinned unmatched fails too, since no provider describes
it, and a reset whose write merges the item onto another existing item leaves
that item's edits and locks alone. A reset through a library whose metadata language
isn't the item's own writes that language's text to the localization rows, as
any refresh does, and keeps the base row's title, overview and tagline. Any
refresh of a movie or series also writes the titles its providers send for other
languages into those rows, unless the item's title is locked: a scheduled refresh
fills missing titles, and a manual refresh replaces them. A season
or episode is rewritten instead when its base text is in that language, or is
only a numbered title and either no library uses the series' own language or
the library's language is `metadata.fallback_language`. When
the refresh adopts that language as the item's own, because every library
holding the item uses it, the base row is rewritten in it instead. Clients
that can't read the capability document, such as delegated curators, can send
`reset` and treat a `422` as a server without it, unless its field error at
`body.mode` has the code `reordered_series`: a reset of one season or episode
of a series that uses its own episode order
([architecture/episode-ordering.md](architecture/episode-ordering.md)) answers
that before any job is queued, and resetting the series works. A
series reset leaves its seasons' and episodes' locks alone, and artwork follows
the ordinary refresh rules.

`PATCH /api/v2/admin/items/{id}/metadata` retains the existing partial metadata
fields, including descriptions, dates, ratings, provider IDs, numbering and
locked fields. Omitted fields preserve values. Explicit `null` clears the
nullable fields: `rating_imdb`, `rating_tmdb`, `rating_rt_critic`,
`rating_rt_audience`, `release_date`, `first_air_date`, `last_air_date`,
`air_time`, `air_timezone`, and `air_date`. A target without the field ignores
it. Clearing a rating also deletes the item's stored score for that source
(`imdb`, `tmdb`, `rt_critic`, `rt_audience`), which title pages would otherwise
show in its place. Clearing an episode's air date recomputes the series air
dates. `null` on any other field preserves its value. Explicit empty strings,
zeroes, and empty arrays remain edits. An air timezone must be empty or a valid
IANA timezone. A date must be a `YYYY-MM-DD` calendar date; any other string,
an empty one included, is `422 validation_failed` at that member and nothing is
written. `countries` is stored as a refresh stores it: two-letter ISO 3166-1
codes without repeats, and a value that isn't a country code in uppercase.
`custom_tags` replaces a movie's or series' custom tags
([catalog-api.md](catalog-api.md#custom-tags)); for a season, an episode or
another item type it is `422 validation_failed` at `body.custom_tags`, and
nothing is written. `imdb_id`, `tmdb_id` and `tvdb_id` are stored trimmed, an IMDb ID in
lowercase, and a TMDB ID without the slug of a TMDB URL (`550-fight-club` saves as
`550`). An empty string clears the ID. Any other value that isn't an IMDb title ID
(`tt` and 7 to 10 digits) or a positive TMDB or TVDB number is
`422 validation_failed` at that member. On an item (not a season or episode), an
edit that changes an ID also replaces the item's durable provider ID for that
provider, which lookups and refreshes read, or removes it when the ID is cleared.
An ID resent unchanged (compared trimmed and in any case) leaves the durable ID as
it is. When another item of the
same type already holds the new ID, only the column changes, and the next refresh
settles which item keeps it. `status` is the item's match status and must be `pending`, `matched`,
or `unmatched`; any other value fails with `422`. The service tries item,
season, then episode ownership and returns canonical catalog detail after the
update and existing invalidation events.
A follow-up detail-read failure can occur after persistence; it does not roll
back the metadata change.

A season stores `title`, `original_title`, `overview`, `tagline`, `air_date`,
`season_number` and the `imdb_id`, `tmdb_id` and `tvdb_id` provider IDs. An
episode stores the same text fields and IDs, plus `sort_title`,
`episode_number`, `runtime`, `rating_imdb` and `rating_tmdb`. A season has no
`sort_title`, since seasons order by number, and neither stores a
`content_rating`: the series' rating decides age limits for its episodes. No
metadata provider writes a season's or episode's original title or tagline, an
episode's sort title, or a season's IDs, so a refresh keeps them without a lock.
A refresh does write an episode's IDs. Reset to Provider empties them, except
that a reset in a language that is neither the series' own nor the one the
row's text is in keeps the sort title, original title and tagline, as it keeps
the title and overview.

`locked_fields` holds the `MetadataField` numbers a refresh, library scan or
seed import must keep. Artwork locks one image at a time: `14` the poster,
`15` the backdrop, `16` the logo and `17` an episode's still, each on the row
that shows it, so a movie or series takes `14`-`16`, a season `14` and `15`, and
an episode `17`. Applying or uploading an image sets the lock of the slot it
fills on that row and nothing else. `18` locks an audiobook's series and its
position in it, which a scan otherwise reads from the tags. `10` (Images) on a movie or series still
locks every image it shows, including its banner, thumb, clear art and disc
art, which have no lock of their own, and on a series every season and episode
image too. A season also accepts the name, overview and release-date locks,
which cover its title, overview and air date; an episode also accepts those and
the runtime lock. On seasons and episodes, `locked_fields` and `lock_fields`
ignore any other `MetadataField` number; the request still returns `200` and
stores nothing for it. Field `10` locks on the parent series, and season and
episode numbers cannot be locked because refreshes use them to find the rows.
Sending a number that is not a `MetadataField` in `lock_fields` or
`unlock_fields` returns `422`. Each row's locks are its own, so clearing a
series' locks leaves its seasons' and episodes' in place.

Sending `locked_fields` replaces the whole list, dropping locks another editor
set since the caller read the item; `locked_fields: []` clears every lock.
`lock_fields` and `unlock_fields` add and remove the named locks and keep the
rest, so single-lock controls should use them. Null or an empty array in
`lock_fields` or `unlock_fields` changes nothing. The request returns `422` if
either is sent non-empty with `locked_fields`, both name the same lock, either
exceeds 50 entries, or either contains a number that is not a `MetadataField`.
Admin catalog capabilities report `lock_changes` when these fields are accepted.
Only an acting admin can read those capabilities; a delegated metadata curator
can still use these fields. Older servers return `422` with code `unknown_field`
at `body.lock_fields` or `body.unlock_fields` and change nothing.

A correction that replaces the show, by an Identify or a corrected NFO, clears
the season and episode locks, resets the values they held and empties the title
details above; an Identify that confirms the same show keeps them. A locked
title or overview shows in every language unless a manual or AI translation of
the overview exists.

Both operations preserve item-scoped `metadata_curation` authorization and are
non-retryable. Web actions disable both mutation retries and authentication
replay. Neither the metadata refresh nor the metadata edit has an `If-Match`
check or a request replay receipt. Existing native viewers and Jellyfin reads
remain separate from these curation actions.

## Episode order

Admins and profiles with metadata curation choose how a series orders its
episodes ([architecture/episode-ordering.md](architecture/episode-ordering.md)).

- `GET /api/v2/admin/items/{id}/episode-order` (`getAdminEpisodeOrder`) answers
  the series' `choice` (`provider`, `order_id`, `file_order`, `layout`),
  `inherited` while it follows its library, `library_provider`, the stored
  `order_name`, and each remote episode provider's `orders`, with the order's
  `ETag`. `?orders=false` skips asking the providers.
- `file_order` is empty for the files named in the series' provider's default
  order, `tvdb` or `tmdb` for that provider's default order, or `order` for the
  chosen `order_id` itself, before the layout renumbers it. Without an
  `order_id`, `order` is stored as empty.
- `PUT …/episode-order` (`setAdminEpisodeOrder`) requires `If-Match` with the
  order's `ETag` (`428` without it, `412` with the current tag when stale),
  stores the choice and answers `202` with the metadata refresh job that applies
  it. Default values (empty provider, order and file order, layout `seasons`)
  return the series to its library's order; an arrangement stays stored. Layout
  `custom` needs an arrangement saved first, else `422`. Its episodes belong to
  the provider the seasons were arranged from: an empty provider takes that one,
  and another provider is a `422`.
- `GET /api/v2/admin/items/{id}/custom-seasons` (`getAdminCustomSeasons`)
  answers the arranged seasons, each with its admin `title` and `overview`, the
  base order's `provider_title` and `provider_overview` for its number, and its
  episodes in order (`key`, provider numbers, linked `file`,
  `placed_automatically`, the provider's `still_url`), and each season's uploaded
  `poster` with its `poster_url` and the base order's `provider_poster_url`. A
  stored arrangement opens on the order it was made from. Without one
  (`saved: false`), or with `start_over=true` and a base order in `provider`,
  `order_id` and `file_order`, it starts from that order's seasons; when the
  chosen provider has no episodes for the series, the base names the provider
  that numbered it. The seasons and episodes are the remote providers'
  structure, so an episode only a local NFO describes is not among them. It
  also reports how the series' files fit the base order (`file_count`,
  `matched_files`, `unmatched_files`) and `file_order_fits`: how many files each
  file order would place. `titled_files` and `title_matches` in each fit count
  the placed files whose name carries a title and those whose title agrees with
  the episode's, which tells apart file orders that place the same number of
  files. It carries the order's `ETag`.
- `POST …/custom-seasons/posters` (`uploadAdminCustomSeasonPoster`) stores an
  uploaded poster (JPEG, PNG or WebP, at most 10 MiB) for the series' arranged
  seasons without publishing it, and answers its `poster` reference and
  `poster_url`. A season save names it in the season's `poster`; a reference
  this series has no upload for answers `422`. The poster stays with that
  season wherever it moves; a season that drops it gets the provider's poster
  back.
- `PUT …/custom-seasons` (`setAdminCustomSeasons`) stores the arrangement, with
  regular seasons numbered 1…N and season 0 for specials, switches the series
  to the `custom` layout and to the provider its episode keys belong to, and
  queues the refresh, guarded and answered like `setAdminEpisodeOrder`.

Series detail carries `episode_order` (provider, order and its name, layout,
file order, and `custom_arrangement` when arranged seasons place an episode
elsewhere than the provider's default order) while the series has its own
order, and `getLibraryCapabilities` reports `episode_ordering`. Reset to
Provider (`refreshAdminItemMetadata` with `mode: reset`) of one season or
episode of a series in its own order fails; reset the series instead.

## Episode and movie marker analysis

`POST /api/v2/admin/items/{id}/refresh-markers`,
`POST /api/v2/admin/items/{id}/redetect-markers`, and
`POST /api/v2/admin/items/{id}/redetect-intro` require acting-administrator
authorization and run the existing local analyzer, which finds an episode's
intros and end credits and a movie's end credits. Movie credits are best
effort, and movies never get local intros.

- `refresh-markers` refreshes an episode or a movie from its configured
  sources. In `both` mode, local analysis then fills an episode's missing
  intro or credits, or a movie's missing credits, for the kinds the detection
  settings leave on, and is skipped when none apply. In `local` mode it runs
  local analysis of every kind that is on, and returns the same `409` as
  `redetect-markers` when none are.
- `redetect-markers` backs the web **Re-detect Markers** action for episodes
  and **Re-detect Credits** for movies. Its optional JSON body
  `{"kind": "intro" | "credits" | "all"}` selects what local detection runs
  again; an absent body or kind means `all`. For an episode, `intro` and
  `credits` run that kind alone and `all` runs both. For a movie, `credits`
  and `all` run the credits analysis. `intro` takes episodes only, so it
  answers a movie like any other item that is not an episode. Any other kind
  returns a `422` validation problem at `body.kind`. The requested kinds are
  narrowed to those `markers.detect_intros` and `markers.detect_credits` leave
  on; when none remain, it returns a `409` conflict whose detail names the
  kinds that are off, such as `Credits detection is turned off in marker
  settings`. A movie counts as a credits request.
- `redetect-intro` finds episode intros only, whatever the detection settings
  say.

For local analysis the item must exist, have media files, and have at least
one in a library with marker detection enabled: a series or mixed library for
an episode, a movie or mixed library for a movie. An item of the wrong type
returns a `422` validation problem: anything but an episode for
`redetect-intro` and `redetect-markers` with `intro`, and anything but an
episode or a movie otherwise. Marker settings must allow local analysis; off
and online-only modes return `409`. Unconfigured dependencies return `503`.

`GET /api/v2/admin/markers/capabilities` tells a client which of these it can
use. `movie_credits: true` means the server accepts movie IDs in
`refresh-markers` and in `redetect-markers` with `credits` or `all`, and looks
for their credits locally. `redetect_markers: true` means the server offers
`redetect-markers`. `detection_kind_settings: true` means local detection
honors `markers.detect_intros` and `markers.detect_credits`. Servers without a
field lack that support: without `movie_credits` they analyze episodes only
and reject a movie, without `redetect_markers` the operation does not exist,
and without `detection_kind_settings` they store the two settings but detect
both kinds anyway, so clients should not offer them. The document describes the
build; marker settings and library switches still decide whether an item is
analyzed.

All three return `202` with `status: "queued"` or `status: "already_running"`.
These statuses acknowledge process-local background work. There is no persisted
job, job Location, cluster-wide exclusion, or restart recovery promise. Active
work is coalesced by item ID within the process, and one analysis of an item
runs at a time. While local analysis of an item runs, a request for kinds that
analysis, together with any work queued behind it, already covers reports
`already_running`. A request for further kinds, such as `credits` while an
intro-only analysis runs, reports `queued` and runs just those kinds once the
running analysis finishes. While an online `refresh-markers` runs, every other
request for the item reports `already_running`, and a `refresh-markers` that
would run online reports `already_running` while local analysis runs. Successful analysis retains the existing marker-update
notifications.

The operations are non-retryable. The web re-detection actions disable mutation
retries and authentication replay. Playback marker reads are separate; see
[markers-api.md](markers-api.md).

## Seek preview administration

These operations require acting-administrator authorization: an administrator
account and, when `X-Profile-Id` is present, its primary household profile.
Discover the feature through `GET /api/v2/libraries/capabilities`
(`getLibraryCapabilities`), whose `trickplay: true` covers the library setting
and these administration operations, and whose `trickplay_sidecars: true` covers
the sidecar members below. Library `trickplay_supported` separately
reports whether public asset storage is configured.

| Endpoint | Result |
| --- | --- |
| `GET /api/v2/admin/items/{id}/trickplay` | `200` with `files`, ordered by file ID |
| `POST /api/v2/admin/items/{id}/trickplay/regenerate` | `202` with `requeued`, the number of files queued ahead of the backlog |
| `GET /api/v2/admin/trickplay/libraries` | `200` with `items`, ordered by library ID |

The item ID can name a movie, episode, or series; a series includes all its
episode files. Each represented episode of a multi-episode file resolves that
file, including when it is missing. File and library IDs are opaque strings.
The arrays are complete lists, never null, without pagination.

Each file reports `state`, `servable`, and `failures`, with optional
`last_error`, `generated_at`, `thumbnail_count`, `thumbnail_width`, `interval_ms`,
`sheet_bytes`, `source`, and `sidecar_status`. `source` says where the published
sheets came from: `generated` (FFmpeg), `sidecar_trickplay`, or `sidecar_bif`.
`sidecar_status` says why the file has no sidecar previews: `awaiting_sidecar`
(its library only imports sidecars and none is there yet; the file stays
`pending`), `sidecar_stale` (the sidecar's journal names another version of the
video), or `sidecar_invalid` (the sidecar cannot be used). `state` is `off` for a disabled library, a library with an
unsupported type, or one with previews turned off; `unusable` for an ineligible
file or one whose sampling failed on the file's data several times in a
row; otherwise it reflects `pending`,
`running`, or `ready`. An eligible file with
no queue row yet reports `pending`. `servable` independently reports whether
the current store has a published revision matching the file: previous sheets
can remain available after a failed or unusable regeneration. Turning previews
off or disabling the library suppresses availability immediately. Published
timestamps are canonical UTC instants; widths are pixels, intervals are
milliseconds, and storage sizes are bytes.

Regeneration queues eligible video files in enabled, opted-in libraries and
clears their failure backoff and sidecar verdict, so a refused sidecar is read
again. Missing, unprobed, zero-duration, and audio-only
files are skipped. Running files finish their current attempt. A successful
response may report `requeued: 0` when no eligible file needs queuing; `202`
acknowledges persisted queue changes rather than completed extraction. Previous
published sheets keep serving until replacements publish. There is no
administrator job resource or replay receipt. Repeating the request after work
finishes queues another generation, so it is non-retryable; clients must disable
automatic mutation retries and authentication replay.

The library listing includes enabled video libraries with previews turned on.
Each entry contains `library_id`, `name`, `pending`, `running`, `ready`, `unusable`,
`sheet_bytes`, `trickplay_generate`, and `awaiting_sidecar`, the pending files
of a library that only imports sidecars that wait for a usable one to appear. Pending counts include failure backoff and eligible files
not yet reconciled into the queue. A tracked file that becomes missing,
unprobed, zero-duration, or audio-only counts as `unusable` regardless of its
persisted queue state. Ineligible files that have never entered the queue do
not contribute to these counts. Status reads do not alter queue rows. Storage
sums the retained published sheets; generation counts do not replace each
file's `servable` value.

The item operations return `404` `not_found` when no associated media file
exists. Regeneration returns `409` `capability_disabled` when none belongs to an
enabled, opted-in video library. All three return `503` `dependency_unavailable`
when the service is unconfigured, and `500` `internal_error` on an unexpected service
failure, using the common Problem response. Ordinary profiles receive `403`
`permission_denied`; authentication failures use the common `401` problems.
Playback preview reads are separate.

## Marker edit history

Acting administrators can read recent edits through `GET /api/v2/admin/markers/history`,
`GET /api/v2/admin/markers/files/{fileId}/history`, and
`GET /api/v2/admin/markers/items/{id}/history`. Each returns a `history` array,
newest first, with `limit` from 1 to 100 (default 25). These are bounded recent
results, without a continuation cursor. An unconfigured audit reader returns
an empty array. File selection retains catalog access authorization; item
selection includes every file version under the existing administrator scope.

Audit, file, account and API-key IDs are opaque strings. Timestamps are canonical
UTC instants. Before/after snapshots use `start_seconds` and `end_seconds`; an
absent snapshot means no marker existed on that side of the edit. Existing admin
attribution and request audit fields remain available. The web history views
preserve string IDs and adapt absent snapshots for display.

## Marker providers

`GET /api/v2/admin/markers/providers` lists registered provider configurations,
ordered by fetch priority then provider ID. Plugin installation IDs are opaque
strings. `PUT /api/v2/admin/markers/providers/{provider}` retains partial-update
semantics: omitted/null members preserve current values; explicit false and zero
remain edits. Confidence must be between 0 and 1. `fetch_min_confidence`,
default 0, leaves the provider's markers rated below it out of lookups; see
[markers-api.md](markers-api.md#provider-modes-and-storage). Persistence and the
existing configuration event run synchronously; there is no revision
precondition or whole-operation replay receipt.

`POST /api/v2/admin/markers/providers/{provider}/validate` asks the provider for
contribution statistics. It returns `200` with `valid: true` and typed statistics,
or `valid: false` and a generic error without the provider's raw error text.
Providers that cannot submit return a validation Problem. All three operations
require acting-administrator access. Web mutations disable both retry layers.

## Marker contributions

`POST /api/v2/admin/files/{fileId}/contribute` requires acting-administrator and
file access. Its optional body selects a provider and marker segments; an absent
body uses the existing contributor defaults. The request waits for contribution
processing and returns `200` with per-provider outcomes, including skipped or
failed outcomes. Provider-specific claims do not make the whole request
replay-safe across providers; the operation is non-retryable.

A claim covers the provider item (show, season and episode, or movie), not the
submitted times: providers accept one submission per account for each item and
segment and cannot amend it, so a later payload for a claimed item is skipped.
A file that is one part of a split movie or episode is also skipped because
markers on it, whether timed or cleared, do not apply to the whole title. The
outcome has `status` `skipped` with the explanation in `reason`.
A provider refusal of the item itself, such as a season the provider's catalog
does not list, is recorded with status `invalid` and holds the claim for 30 days
before one more attempt. Retryable errors release the claim.

`GET /api/v2/admin/files/{fileId}/contributions` applies the same access checks
and returns `items` plus `page`, with default limit 50 and maximum 200. Database
keyset paging sorts by descending `updated_at`, then contribution ID. Cursors
bind the operation, account/profile/access scope, file, limit and sort. This is
live history: a row updated during traversal may move ahead of the current page;
there is no snapshot or lossless synchronization guarantee. File IDs are strings,
instants are canonical UTC, and the explicitly named millisecond fields retain
their existing units.

## File grouping repair

`GET /api/v2/admin/items/{id}/files` returns administrator-visible files through
SQL keyset pages ordered by ID (default 50, maximum 200). Cursors bind the item,
account/profile, limit and sort. IDs are opaque strings. The web split dialog
collects complete pages under one captured authority and rejects repeated cursors
or an authority change before publishing the file list.

`POST /api/v2/admin/items/{id}/split` retains the existing target choices,
`history_mode` (`evidence`, `keep`, `move_all`), identity overrides and dry-run
behavior. `file_ids` are strings, with at most 10,000 selected files. Omitted/null
`persist_override` retains the existing default of true. A dry run performs the
transactional move and reattribution calculations, then rolls back. A committed
split persists those changes before existing follow-up identification/refresh.
The result reports counts and capped ambiguous-history samples using string
account IDs and canonical watched-at instants.

`POST /api/v2/admin/items/{id}/merge` retains the `into` target and waits for the
existing merge and best-effort target refresh. It returns `400` for books,
audiobooks, and ebooks: separate recordings or files of one book are editions
and are linked instead of merged. Neither mutation supplies a
whole-request replay receipt; both are non-retryable. The split web action
disables mutation retries and authentication replay, including dry runs. All
three operations require acting-administrator access.

Explicit split/merge and match/apply re-check each existing source and destination
against the current transaction's complete library memberships before identity or
state movement. Delegated metadata curators must cover every library of each item;
an existing item with no memberships is refused. A newly inserted split target
inherits only the authorized selected-file libraries. Concurrent target creation
is treated as an existing target. Split and merge require acting-administrator
access. A policy refusal returns a 403 `permission_denied` problem. Each refused
transaction rolls back; the multi-step match pipeline has no whole-request atomicity
guarantee. Detached split identification retains the originating curation authority.

Provider IDs a delegated curator stores are held to the same policy, because work
that runs later with no curator present acts on them: a refresh, a refresh-debt
retry or a scheduled refresh merges the item onto the item already at the anchor
the IDs derive or holding one of them. A metadata edit that changes `tmdb_id`,
`imdb_id` or `tvdb_id`, and a split that creates a target from chosen provider IDs,
lock and authorise every such existing item (other than the edited item, or the
split source and target) and are refused with 403 when one is out of scope. Unchanged
IDs a form resends are not re-checked. An item refresh job a delegated curator
queues records the curator's assigned libraries in its payload (`curation_scope`)
and runs its metadata refresh under that scope on whichever node claims it; the job
checks that snapshot rather than a fresh policy decision. A refresh refused for
curation scope records no refresh failure or refresh debt, since debt retries run as
automatic work. IDs a provider adds during a later automatic refresh, and identity
overrides a split persists for scans, are not curator choices and converge as
automatic work does.

### Match repair

`POST /api/v2/admin/items/{id}/match/search`, `/match/apply` and
`GET /api/v2/admin/items/{id}/match/hints` require the item-scoped
`metadata_curation` permission, including the existing item access check.
Library IDs are strings. Search preserves the existing provider-ID
normalization, library selection and provider ranking. An empty `title` falls
back to the item's title; an absent `year` searches without a year, because the
stored year belongs to the current match, which is usually the one being
corrected.
Search's optional `limit` defaults to 100 and accepts 1–500. The response contains
`candidates` (never null) and `truncated`; refine the search when truncated.
This bounds the response, not the provider fetch or normalization work, and
provides no snapshot or continuation guarantee. The web requests 500 candidates
and displays the refinement notice when needed.

Hints return the `title`, `year` and `provider_ids` (`tmdb`, `imdb`, `tvdb`)
the scanner read from the folder and file names of the content group holding
the item's files in the selected library (`library_id`, required for an item in
several libraries, as for search). When those files span several groups, the
one holding most of them wins. Empty values mean the scanner found nothing; the web
then suggests the item's own title and year. The web fills the Match Item
fields the admin hasn't edited from the hints and waits for them before it allows a search.

Apply requires nonempty provider IDs and runs the synchronous metadata
pipeline. It returns `content_id` and `updated`; it is not a queued job. The
returned `content_id` differs from the path ID when the item moved: a `local-`
item takes its provider-anchored ID, and an item whose match the choice
corrects moves to the ID its new identity derives (see
[deterministic content IDs](architecture/deterministic-content-id.md#re-anchor-on-a-corrected-match)).
For a shared series, applying a new identity with `library_id` moves that
library's files to a separate series. This applies to a first match and
to a different TV provider match. Confirming the same identity keeps the
series shared. A specialist result without a TV provider ID can separate
the files when only the selected library uses that provider in place of
the TV providers. If the provider cannot establish a separate identity
or confirm the current one, Apply returns `409` and leaves the shared
series unchanged. The split also returns `409` if the selected library or
the remaining series has no playable file, the file selection changes,
the destination conflicts with the selected provider ID, or a provider
edit prevents Silo from confirming that only this library uses the specialist.
If another library has an outstanding match on the destination, the split
returns `409` and leaves the files in place. Retry after that match finishes.

The files, group and root claims, and attributable history move together.
Episode state follows an episode when no other present file still serves
it on the original series. The original series ID still serves the other
libraries. Follow the returned ID in the selected library and invalidate
cached details for both IDs. If the split commits and a later metadata
write is refused, Apply returns the saved ID only if the caller can still
curate the destination in the requested library. Otherwise it returns
`403`. Silo does not retry the refused write.

For other enrichment failures Silo retries in the selected library with
the caller's authority. An administrator's split also records a recovery
request in the transaction that moves the files. A worker picking up
the request uses the selected library's providers even when the new
series belongs to other libraries. An earlier refresh cannot clear that
request when it finishes. If the selected library no longer
holds the series or is disabled, the worker discards the match request
and keeps any independent work for the remaining libraries. Delegated
curators get one retry in the running server because automatic refresh
work cannot carry their library permissions. If the server stops before returning the
result, reopen the selected library to find the saved series.

Apply records the choice on the item. Later refreshes keep it when a local `.nfo` names another
title, instead of re-matching to the file's `<uniqueid>`. Neither web mutation automatically retries or refreshes
and replays authentication.

### Unmatched files

`GET /api/v2/admin/unmatched` lists actual files with neither a content match nor
an extra association. Acting administrators receive `items` and `page`; file and
library IDs are strings. `limit` defaults to 50 and accepts 1–200. SQL applies the
ID-ascending keyset and limit before scanning rows. Signed cursors bind the
operation, authority and page size. This is a live collection: concurrently
matched files may disappear.

### Item image selection

`GET /api/v2/admin/items/{id}/images` requires acting-admin access and returns
`items`, `page`, `current`, and optional `provider_errors`. Pages default to 50
choices and accept `limit` 1–200. On movie and series lists, local sidecar
choices come first, in discovery order. Provider choices follow by rating,
highest first; on a season list the season's own images come before the show
artwork offered as a fallback, each group by rating. Choice metadata breaks
ties, so the order is stable.
Continuation binds the content ID, authority, limit and complete choice digest.
Expiring display URLs are excluded from that digest. A provider choice change
returns `invalid_cursor` and requires reloading. Each page fetches and resolves
the provider list again; pagination bounds response size, not provider work or
memory, and stores no server-side snapshot. Provider failures expose generic
messages. The web drains all pages under one captured authority and refuses
repeated or invalid continuation rather than publishing a partial list.

The picker reads the title fields, stored provider IDs and rejected IDs
together so a concurrent Identify cannot mix IDs from two shows. It excludes
rejected IDs from both sources. Populated TMDB, TVDB and IMDb fields take
precedence over other stored values. Season and episode lookups use the
series IDs. The picker uses the episode's own IDs to match stills. The same
read checks that the season or episode still belongs to the series and that
its numbers and episode IDs still match. If the check fails, the picker
skips the provider request.

On lookup failure the picker omits unverified title IDs and reports a generic
error under `chain` in `provider_errors`. It can still offer local artwork and
uploads. A successful lookup with no eligible IDs adds no error.

For a movie or series the list also offers its local sidecar artwork (the
`poster.jpg`, `fanart.jpg` and similar files a refresh would use), found by
Silo's own sidecar discovery whether or not the library's metadata chain uses
the NFO provider. A `file://` URL from any other provider is not offered. These
choices have `provider_id` `local`, a `file://` `original_url`, and a small
WebP preview as a `data:` URI in `url`. A file that cannot be read under the
library-root, symlink and size checks is left out, and `provider_errors`
reports the failure under `local`. Banner, thumb, clear art and disc art
sidecars, and image URLs an NFO names, are not offered. When the library's
provider chain cannot be resolved, the movie or series list still returns `200`
with its local choices and reports the failure under `chain` in
`provider_errors`; other lists return `500`. When a movie or series shows an
uploaded poster, backdrop or logo, or a season shows an uploaded poster, the
list also offers that image as a `local` choice, after the sidecar choices,
with an `upload://` `original_url` and a display URL for the stored image. An
upload that has since been replaced is not listed. See
[Local NFO metadata](architecture/local-nfo-metadata.md#admin-image-picker).

`POST /api/v2/admin/items/{id}/images/apply` accepts `original_url`, `type`, and
optional `provider_id`. An HTTP(S) `original_url` may name a public or
local-network address; link-local, cloud metadata and other blocked addresses
are refused (see
[Outbound address guard](architecture/outbound-address-guard.md#artwork-downloads)). A `file://`
`original_url` is accepted for a movie or series only when the item's sidecar
discovery offers that file for that image type; anything else returns a `422`
validation problem. A failure to read or cache an offered file returns `500`.
An `upload://` `original_url` publishes the uploaded image the target shows
for that type again; any other upload returns `422`, since an upload is
stored nowhere else.
The operation preserves target validation before remote work,
episode-to-still coercion, parent/season/episode cache identity, immutable upload,
transactional catalog publication with the slot's lock (see `locked_fields`
above) and orphan-GC scheduling after publication failure. Success returns the stored path, thumbhash and available revision/display
URL. This is synchronous and may fail after upload; it is not a persisted job
or replay-safe operation. Both web retry layers are disabled.

`POST /api/v2/admin/items/{id}/images/upload` takes a multipart form with
`type` (`poster`, `backdrop`, `logo` or `still`) and `image`, a JPEG, PNG or
WebP file of at most 10 MiB. Movies and series take `poster`, `backdrop` and
`logo`, seasons take `poster` and `backdrop`, and episodes take `still` (when
`episode_stills` is advertised); any other type or item type returns `422`. The bytes decide the
format, not the part's declared type, so a part sent as
`application/octet-stream` is accepted when the image is. Anything else
returns `422`, except that a JPEG or PNG over 4 megapixels whose header reads
but whose pixel data is damaged returns `500`, as collection artwork uploads
do. A larger file returns `413`, and a server without artwork storage `503`.
The image is stored as the item's local artwork and published like an applied
image, with the same
slot lock, source record (`upload://` and the image's SHA-256), orphan
cleanup and response. The upload replaces the current image of its type, and
the replaced revision is collected after the usual grace period. It is
synchronous and non-retryable. The web metadata editor is
its only caller.
