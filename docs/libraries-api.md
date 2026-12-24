# Library diagnostics API

The native library administration operations are acting-admin operations. Their
complete request and response schemas are generated in `contracts/api/v2/openapi.json`.

`POST /api/v2/libraries` accepts an optional `providers` object with the
same `levels` array as `PUT /api/v2/libraries/{id}/providers`. The server
saves the folder and its providers together before it starts monitoring or
queues the first scan. If a provider entry fails to save, creation fails and
the path stays available. Omitting `providers` uses the library type's defaults.

## Books libraries

A library of type `books` holds audiobooks, ebooks, or both. `book_formats` lists
which, as `audiobook` and `ebook`. It appears on books libraries only, on the
library resource and on `GET /api/v2/user/libraries`.

- `createLibrary` takes an optional `book_formats`; without it the library holds
  both. The former types `audiobooks` and `ebooks` answer `422` with an error at
  `body.type`.
- `updateLibrary` replaces the list. A format left out is hidden: its books leave
  every list and cannot be opened by ID, and scans skip it. Its files, progress,
  history and added dates stay, and adding the format again shows the books.
  Adding a format also queues a scan. A book that another library shows stays
  available there, without the files of the library that hides it.
- `book_formats` needs at least one format. An empty list, and any list on a
  library of another type, answers `422` with an error at `body.book_formats`.
- Changing `type` to or from `books` answers `409 conflict` unless the library is
  empty. The problem's `errors` name `body.type`. Changing it to `books` without
  `book_formats` holds both.

`GET /api/v2/libraries/provider-defaults` accepts repeated `book_formats` for the
`books` type. `GET /api/v2/libraries/{id}/providers` lists the levels of the
formats the library holds; saving it keeps the chain of a format that is off.
The same read with repeated `book_formats`, as in
`?book_formats=audiobook&book_formats=ebook`, answers one level for each format it
names, held or not. That is the saved chain, or the default chain when none is
saved. Switching a format on keeps the first and saves the second.

`getLibraryCapabilities` reports `book_formats`, and
`getUserLibraryCapabilities` reports `supports_book_formats`. The rules are in
[architecture/books-library.md](architecture/books-library.md).

## Combining two books libraries

An administrator with one library of audiobooks and one of ebooks can make them
one. `combine_books` in `getLibraryCapabilities` says that the server can.

`GET /api/v2/libraries/{id}/combine?source_library_id={other}` previews it.
`{id}` is the library that stays, the target. `source_library_id` is the one that
goes, the source. The answer has both libraries with their folders, formats and
numbers of books, the formats of the combined library, `consequences`, and a
`revision`. It changes nothing.

`POST /api/v2/libraries/{id}/combine` with `source_library_id` and that `revision`
starts it and returns `202` with a library job of kind `combine_libraries`. When
anything in the preview is different by now, it returns `409` with the code
`preview_outdated`, and the client shows the new preview. The job reports progress
in items and cannot be canceled. Its result is `combine_result`.

A refusal of either operation has one entry in `errors`, whose `code` is the reason:

| Status | Code | Meaning |
| --- | --- | --- |
| `422` | `same_library` | Both IDs name the same library |
| `422` | `not_a_books_library` | One of them is not of type `books` |
| `409` | `sqlite_user_store` | The server keeps user data in SQLite files (`userdb.backend=sqlite`) |
| `409` | `folders_overlap` | A folder of one is, or is inside, a folder of the other |
| `409` | `library_scanning` | A scan is running. A scan that waits in the queue is no obstacle |
| `409` | `library_refreshing` | A metadata refresh of the library is queued or running |
| `409` | `library_deleting` | The library is being deleted |
| `409` | `library_combining` | The library is being combined already |
| `409` | `preview_outdated` | Only for the start: the revision is not the current one |

Each consequence has a `type` and a `count`, and no text. `library` is `source` or
`target`, `format` is a book format, and `reason` says why books appear, go or stay hidden.
Clients word the types they know and show the count of any other.

| Type | Meaning |
| --- | --- |
| `accounts_lose_access` | Accounts that can see only one of the libraries, `library`, by their own list or their access group's. They will see neither until an administrator adds the combined one |
| `groups_lose_access`, `profiles_lose_access`, `invitations_lose_access` | The same for access groups, limited profiles, and invitations that can still be accepted or sent again |
| `profiles_hide_library` | Profiles that hid one of the two, `library`, from themselves. The combined library is hidden for them |
| `policies_to_review` | Active custom access policies that may name one of the libraries. They stay as they are |
| `books_in_both` | Books that both libraries have. Each is there once afterwards, with the earlier added date |
| `books_become_visible` | Hidden books that people will see. `reason` is `format_switched_on` when one library hides a format that the other shows, and `library_disabled` when the source is switched off and the target is not |
| `books_become_hidden` | Books that nobody will see, because the target is switched off |
| `books_stay_hidden` | Books of a hidden format, `format`, that nobody will see. `reason` is `library_disabled` when the combined library shows the format but the target is switched off. Without a `reason`, both libraries hide the format |
| `home_rows_updated`, `home_rows_removed` | Home rows that name the source, and the ones Silo made for it |
| `library_rows_moved`, `library_rows_removed` | Rows of the source's page. Those that the target's page has too are removed, and the others go to its end |
| `collections_moved`, `collections_removed` | Collections shown in the source, and those that Silo keeps for each library, of which the target's stay |
| `personal_collections_updated` | Personal collections whose rules or source name the source |
| `rules_widened` | Rows and smart collections limited to one of the two libraries. They will take books of the other too |
| `providers_moved`, `providers_removed` | The metadata providers for `format` come from the source, because the target did not show it, or the target's stay and the source's differ |
| `library_settings_removed` | `settings` names those of the source that differ from the target's |
| `profile_settings_moved`, `profile_settings_removed` | What profiles chose for the source: playback languages and changes to its page. Where a profile chose something for both, its choice for the target stays |

Access changes when the job is accepted. The first book moves a minute later, when no
server acts on the old access any more. Until then the job is `running` without
`progress`. Until the job is done, an access list that is saved with only one of the two
libraries loses it, so read the list again after saving. Both libraries can be used, and
scans of either wait. Editing, refreshing and deleting either returns `409`. No media
file is changed or read again.

A job that fails or stops leaves books in both libraries. `listLibraries` then has
`combining` on both, with the two IDs and `interrupted: true`. While a job works on
them, `interrupted` is `false`. The preview for these IDs returns what the
administrator agreed to, and starting it again with that revision goes on from there. How it works is in
[architecture/books-library.md](architecture/books-library.md#combining-two-libraries).

## Listings

`GET /api/v2/libraries/roots`, `GET /api/v2/libraries/skipped-roots`,
`GET /api/v2/libraries/stale-ids`, and `GET /api/v2/libraries/unmatched-items` return
`{items, page, total}` collections, where `total`
counts the matches across every page. `limit` defaults to 50 and is
at most 200. Continue with `page.next_cursor` while `page.has_more` is true. A cursor
is bound to the acting administrator and query filters; changing a filter starts a
new listing without a cursor.

All four operations accept a trimmed, case-insensitive substring query `q`. Search
runs before database pagination, so a match can be found without loading preceding
pages. Percent signs and underscores are literal characters.

| Operation | Search fields | Additional filters |
| --- | --- | --- |
| Roots | Root path, title, sample file path | Required `library_id`; optional `state` |
| Skipped roots | Root path, library name, reason | None |
| Stale IDs | Title, provider, provider ID, library name | Actionable provider IDs only |
| Unmatched items | Title, type, status, library name | Optional `ignored` |

The roots list holds one item per scanned group and is ordered by the group's
`last_seen_at`, newest first: the last time a scan changed what it records for that
group. A scan that finds a group unchanged leaves the time alone, except that a full
scan can rewrite a group with files under two separate library paths, because each
path infers the group from its own files. A group that no scan has changed since the
upgrade keeps the time it was last seen before the upgrade.

The web administration page loads diagnostics when their section opens. It requests
more results through **Load more** and starts a new first page when the search changes.
Unmatched items are the exception: they load with the page, for the section's count,
and page through a page bar.
Sorting controls on diagnostic tables sort the loaded results.

Library poster uploads allow a file of up to 10 MiB plus 1 MiB of multipart framing.
The file limit is checked separately from the total request size. Accepted library
deletion and metadata-refresh jobs return their canonical job URI in `Location`.

The poster part must declare `image/jpeg`, `image/png` or `image/webp`; any other type
answers `400`. After that the server goes by the file's bytes, not the declared type. A
still JPEG, PNG or WebP that fits within 1920×1080 after its EXIF rotation is stored byte
for byte. A larger or animated JPEG, PNG or WebP, or a GIF, is stored as a WebP within
1920×1080, turned upright, converted to sRGB and without metadata. A file in any other
format, such as TIFF, HEIF, AVIF or SVG, or one whose pixel data does not decode,
answers `400`. The stored bytes go under a key named for their
SHA-256, `library-posters/{library_id}/poster/original.{sha256}{ext}`, where `ext`
is `.jpg`, `.png` or `.webp` to match their format, so each new image gets a new
`poster_url` and the same upload keeps one key. A replaced or cleared poster with such
a key stays in storage for 76 hours, so a link already handed out keeps working until it
expires, which falls within that time at the default link grace; deleting a whole library
is outside that promise. A poster
uploaded before this scheme, `library-posters/{library_id}{ext}`, is deleted as soon as an
upload or clear replaces it, and links already handed out for it stop working. An upload
answers `503` with `Retry-After: 30` while the artwork collector or another upload holds
the key, when the collector's queue cannot be read, and on a server with no such queue.
Change library posters only after every node of a cluster runs a version with this scheme.

## Unmatched items

`GET /api/v2/libraries/unmatched-items` (`listUnmatchedItems`) lists the items still
`unmatched`, `pending`, or `ambiguous`, in title order. Audiobooks have no such status;
one is listed as `unmatched` when enrichment found no provider match for it or its
providers kept failing, and leaves the list once matched. It leaves out items in no
library, such as one whose file was renamed away and that the scanner's file removal
grace still holds. It also leaves out items an administrator marked as intentionally
unmatched; with `ignored=true` it lists only those, each with `ignored_at`. The cursor is bound to `q` and `ignored`.

`PUT /api/v2/libraries/unmatched-items/{content_id}/ignore` (`ignoreUnmatchedItem`)
marks a movie or series as intentionally unmatched, for media no provider lists. It
answers `204`. Only an `unmatched`, `pending`, or `ambiguous` movie or series can be
ignored; a matched item or a book answers `409 conflict` (books keep their own
enrichment), and an unknown item `404`. Ignoring an ignored item again keeps its first
`ignored_at`. While the mark is set, automatic matching skips the item: the matcher
queues drop its files, a scan neither retries it nor reports it as still unmatched, a
library refresh leaves it out, an item refresh completes without changes, and a season
or episode refresh stops before any provider search and counts as a failed attempt. The
item stays in its library and playable with its local metadata. Match Item
still works, and a successful match clears the mark. A root override saved for an
ignored item waits: the matcher applies it only after the item is restored, when it
matches the item's queued files again. Match Item is the way to give an ignored item a
provider identity directly.

`DELETE /api/v2/libraries/unmatched-items/{content_id}/ignore`
(`unignoreUnmatchedItem`) clears the mark and answers `204`; an item without the mark is
left as it is, and an unknown one answers `404`. The item returns to the listing and its
files are queued for matching again.

`PATCH /api/v2/libraries/unmatched-items/ignore` (`patchUnmatchedItemsIgnore`)
atomically applies `ignore` and/or `unignore` lists (up to 100 combined unique IDs) in
one transaction and answers `200` with `{ "ignored", "unignored", "unchanged" }`. Missing
items in either list fail atomically with `404`; matched items or books in `ignore` fail
atomically with `409 conflict` before any write. Matcher queues are updated only for
items whose state actually changed. `getLibraryCapabilities` reports
`batch_ignore_unmatched` when supported.

The mark lives on the item, and an unmatched item's `local-` ID comes from its file
path, so a renamed or moved file comes back as a new unmatched item.

## Episode order

The library resource carries `episode_order_provider`: `tvdb` or `tmdb`, the
provider whose seasons and episode numbers the library's shows follow, or empty
for the first remote provider of the library's Episodes chain. It is an
optional, non-nullable member of the `updateLibrary` body; a change queues a full
metadata refresh of the library, which renumbers its shows. While a refresh of
the library is queued or running, a change answers `409` (`conflict`): retry
when it finishes. A show the provider
has no episodes for follows the other enabled provider. A show can override the
library (see [admin-catalog-api.md](admin-catalog-api.md#episode-order)); the
rules are in [architecture/episode-ordering.md](architecture/episode-ordering.md).
`getLibraryCapabilities` reports `episode_ordering` when the server supports
the setting and the series operations.

## Real-time monitoring

The library resource carries `realtime_monitoring`, the library's real-time
monitoring switch: scan automatically when files in the library's folders
change. It appears on every library read, is optional on `createLibrary`
(omitted means `true`), and is an optional, non-nullable member of the
`updateLibrary` body (omitted leaves it unchanged). Existing libraries have it
on. Monitoring takes effect only while the server-wide
`scanner.realtime_monitoring` setting is on and the library is enabled.

`GET /api/v2/libraries/realtime-monitoring` (`getLibraryRealtimeMonitoring`,
administrators only) reports whether monitoring works for each library. The body
is `server_enabled` (the server-wide setting) and `libraries`, one entry per
library ordered by `sort_order` then ID. Each entry carries `library_id`,
`enabled` (the library's own switch), `state`, `backend` (`inotify`, or empty
when the node records no folder), `detail`, and `directories`. `node_id` and `updated_at` name the
server node whose report the state comes from, and are omitted when the state
does not come from a node report.

Monitoring is node-local: every API or integrated node monitors the library
folders it can see, stores one status row per library, refreshes it every 60
seconds, and deletes its rows on clean shutdown. A report older than 3 minutes
is ignored. `state` is the first that applies:

| State | Meaning |
|---|---|
| `server_disabled` | `scanner.realtime_monitoring` is off. |
| `library_disabled` | The library is disabled. |
| `monitoring_off` | The library's `realtime_monitoring` switch is off. |
| `not_reporting` | No node has a fresh report; no node can see the library's folders. |
| node report | The best state any node reported: `monitoring`, then `starting`, `limit_reached`, `root_unavailable`, `unsupported_filesystem`, `unsupported_platform`, `error`. |

`GET /api/v2/libraries/capabilities` (`getLibraryCapabilities`, administrators
only) is the feature-detection document for these library features; it answers
`realtime_monitoring: true`, `trickplay: true`, `trickplay_sidecars: true`, and
`ignore_unmatched: true` (the unmatched-item ignore operations above) alongside
the common capability members. `trickplay_sidecars` covers the library's
`trickplay_generate` setting: on (the default when omitted on create), Silo
imports a Jellyfin `.trickplay` folder or Emby/Roku `.bif` file beside a video
and makes previews with FFmpeg for files without one; off, it only imports
sidecars and keeps the FFmpeg previews it already made (see
[trickplay](architecture/trickplay.md#sidecars)). `trickplay_supported` reports
whether public asset storage is configured, so administrators can enable seek
previews when creating the first library.

Scans the monitor queues carry the trigger `realtime_monitor`.


## Accepted library work

`DELETE /api/v2/libraries/{id}` and library metadata refresh return `202`, a polling
`Retry-After: 5`, and the canonical job body with an origin-relative
`Location: /api/v2/library-jobs/{job_id}`. This corrects the previously emitted
unimplemented v2 `/admin/jobs/{id}` monitor URL. The monitor survives deletion of its
library. Failed persistence never returns acceptance. Library deletion disables its
folder and inserts the job in one transaction; repeated acceptance for the same active
delete conflicts, while deletion of different libraries remains independent.

`POST /api/v2/libraries/{id}/refresh-metadata` takes an optional body with `mode`.
`quick`, the default when the body or mode is absent, refreshes only matched items that
need it, such as ones never refreshed, lacking an overview or artwork, with a failed
refresh, or with incomplete episodes. `full` refreshes every matched item and re-scans
items that have no provider IDs.
A refresh holds a per-library PostgreSQL advisory lock, shared with the
`refresh_all_library_metadata` task; a job that starts while another refresh of the
same library holds it fails rather than refreshing the library twice. A job recovered
after its worker stopped heartbeating waits for the lock instead: its earlier attempt may
still hold it until that worker notices the recovery, or until PostgreSQL closes the
session of a server that disappeared. The wait counts toward the job's six-hour limit
and can be cancelled.

The job contains `id`, `kind`, `state`, `terminal`, `cancelable`, `created_at`, optional
`started_at` and `finished_at`, and optional progress measured in items for metadata
refresh and for combining libraries. Deletion stages have no honest shared work denominator and omit progress.
Successful work exposes a named `refresh_result`, `deletion_result` or `combine_result`. A failed job
exposes safe `JobFailure` data in `failure`; polling itself still returns `200`.
Internal request documents, storage details, operator messages, and raw errors are
never included. Clients use `terminal` rather than an exhaustive state list.

`GET /api/v2/library-jobs/{job_id}` is available to an administrator account acting
through its primary profile (or with no profile while the household requires none;
a declared profile is verified, with `X-Profile-Token` when it has a PIN), supports
ETag/`If-None-Match`, and sends `Retry-After` while nonterminal. The validator covers
the entire authorized body and is deterministic across API replicas. Authorization
precedes conditional evaluation. Unknown jobs and jobs hidden from the caller return
`404`. The structured response retains the default `Cache-Control: no-store` policy.

`POST /api/v2/library-jobs/{job_id}/cancel` retains the acting-admin gate, including
the primary-profile requirement when a profile is supplied; gate denials return `403`.
After that gate, hidden or unknown jobs return `404`. It accepts refresh cancellation with `202`
and `state: canceling`. Pending retries coalesce, an already canceled job returns
`200`, and succeeded, failed, deletion and combine jobs return
`409 job_not_cancelable`. Cancellation is best-effort: already refreshed metadata
remains. Intent is persisted in the job row, is observed by remote workers at their
heartbeat interval, and survives worker restart. Queued intent is acknowledged by the
ordinary worker without executing the refresh. The database serializes cancellation
and completion; once a terminal outcome wins, a stale worker cannot overwrite it.

Jobs remain retrievable for at least 24 hours after completion, failure, or cancellation;
the runner normally retains them for seven days. Cleanup may then remove the monitor.
The same canonical job shape is returned when work completes before the acceptance
response is sent. Retrying terminal work submits a new operation under that operation's
retry policy. Jellyfin behavior is unchanged; native Apple and Android clients must use
the canonical v2 monitor during their coordinated v2 migration.

## Scoped library discovery

`libraries:read` allows `GET /api/v2/user/libraries` and its `/capabilities`
endpoint. It reuses the existing account/profile visibility rules and response:
library IDs, names, types, sort order and optional poster URLs. It grants no
access to administrator storage metadata, library management or media playback.
The credential owner supplies the account identity; this is not discovery on
behalf of an arbitrary user.

Existing web, Apple and Android library callers keep the same response and access
rules. The new API-key scope requires no changes to those clients or Jellyfin.
