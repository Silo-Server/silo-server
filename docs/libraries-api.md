# Library diagnostics API

The native library administration operations are acting-admin operations. Their
complete request and response schemas are generated in `contracts/api/v2/openapi.json`.

`POST /api/v2/libraries` accepts an optional `providers` object with the
same `levels` array as `PUT /api/v2/libraries/{id}/providers`. The server
saves the folder and its providers together before it starts monitoring or
queues the first scan. If a provider entry fails to save, creation fails and
the path stays available. Omitting `providers` uses the library type's defaults.

## Books libraries

A library of type `books` holds audiobooks, ebooks, or both. `book_formats`
lists the enabled formats (`audiobook` and `ebook`) and appears only on Books
libraries, on both the library resource and `GET /api/v2/user/libraries`.

- `createLibrary` accepts an optional `book_formats`; omitting it enables both
  formats. The retired types `audiobooks` and `ebooks` return `422` with an
  error at `body.type`.
- `updateLibrary` replaces `book_formats`. Any omitted format is hidden: its
  books leave all listings and cannot be opened by ID, and scans skip it. Files,
  progress, history, and added dates are preserved; re-enabling the format
  restores visibility and queues a scan. A book that another library still shows
  stays visible there, without the hidden library's files.
- `book_formats` requires at least one format. An empty list, or any list on a
  non-`books` library, returns `422` with an error at `body.book_formats`.
- Changing `type` to or from `books` returns `409 conflict` (with `body.type` in
  `errors`) unless the library is empty. Changing `type` to `books` without
  `book_formats` enables both formats.

`GET /api/v2/libraries/provider-defaults` requires `library_type` and accepts
repeated `book_formats` for `books`. `GET /api/v2/libraries/{id}/providers`
returns the provider levels for the library's enabled formats, and saving it
preserves the saved provider chain of any disabled format. Passing repeated
`book_formats` to that read (for example,
`?book_formats=audiobook&book_formats=ebook`) returns one level for each named
format, enabled or not: its saved chain if one exists, otherwise the default
chain. Re-enabling a format keeps its saved chain, or saves the default chain
when none exists.

`getLibraryCapabilities` reports `book_formats`, and
`getUserLibraryCapabilities` reports `supports_book_formats`. See
[architecture/books-library.md](architecture/books-library.md) for the full
rules.

## Books library home

`GET /api/v2/library/{id}/books-home` (`getLibraryBooksHome`) returns a reader-focused home page for a `books` library; other types answer `404`. `getHomeCapabilities` reports `books_home: true` when supported. `tz` (IANA time zone, default `UTC`; `Local` answers `422`) sets the calendar year of `finished`, alongside standard artwork parameters.

- `in_progress`: up to 40 started audiobooks and ebooks, most recently used first, one edition card per book for the format used last, without dismissed cards.
- `current_series`: series of the first book in `in_progress`; absent if it has no series or no other visible book.
- `next_in_series`: up to 10 series with a finished book and a later unstarted book waiting, skipping series in `in_progress`.
- `new_series`: up to 3 unstarted series (at least three visible books starting at or before book 1), sent only while `in_progress` and `next_in_series` are empty.
- `suggested`: one starter book (`reason`: `watchlist` or `recently_added`), present only while `in_progress` is empty.
- `watchlist`: up to 20 watchlist books in this library.
- `finished`: `year`, total `count`, and up to 20 `items` finished that year. All list fields are empty arrays, never `null`.

Removing a Continue row from the library's layout drops its cards from `in_progress`; removing `next_in_series` empties `next_in_series` and `new_series`. Clients that cannot open ebooks leave out `ebook` cards in `in_progress` and books without an audiobook; when `book.format` is `ebook`, `book.audiobook` names the audiobook to play if one exists.

`getLibraryBooksHome`, `listLibrarySections`, and `getLibrarySectionItems` accept an optional `format` query parameter (`audiobook` or `ebook`; omit it for both), announced by `books_home` in `getHomeCapabilities`. For the same filter, `listCatalogItems` with `source=section` takes `type` (`audiobook` or `ebook`), matching `listBookGroups`. With `format` set, the response behaves as if the library held only that format: cards describe and open that edition while still listing both formats, `finished` lists only books finished in that format, series progress still counts books finished in the other format, and a book the library holds only in the other format is not counted as missing.

## Listings

`GET /api/v2/libraries/roots`, `GET /api/v2/libraries/skipped-roots`,
`GET /api/v2/libraries/stale-ids`, `GET /api/v2/libraries/unmatched-items`, and
`GET /api/v2/libraries/unlinked-episode-files` return
`{items, page, total}` collections, where `total`
counts the matches across every page. `limit` defaults to 50 and is
at most 200. Continue with `page.next_cursor` while `page.has_more` is true. A cursor
is bound to the acting administrator and query filters; changing a filter starts a
new listing without a cursor.

All five operations accept a trimmed, case-insensitive substring query `q`. Search
runs before database pagination, so a match can be found without loading preceding
pages. Percent signs and underscores are literal characters.

| Operation | Search fields | Additional filters |
| --- | --- | --- |
| Roots | Root path, title, sample file path | Required `library_id`; optional `state` |
| Skipped roots | Root path, library name, reason | None |
| Stale IDs | Title, provider, provider ID, library name | Actionable provider IDs only |
| Unmatched items | Title, type, status, library name | Optional `ignored` |
| Unlinked episode files | Series title, file path, library name | None |

The roots list holds one item per scanned group and is ordered by the group's
`last_seen_at`, newest first: the last time a scan changed what it records for that
group. A scan that finds a group unchanged leaves the time alone, except that a full
scan can rewrite a group with files under two separate library paths, because each
path infers the group from its own files. A group that no scan has changed since the
upgrade keeps the time it was last seen before the upgrade.

The web administration page loads diagnostics when their section opens. It requests
more results through **Load more** and starts a new first page when the search changes.
Unmatched items are the exception: they load with the page, for the section's count,
and page through a page bar. Unlinked episode files load when the Catalog Health tab
opens, for their count.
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

## Unlinked episode files

`GET /api/v2/libraries/unlinked-episode-files` (`listUnlinkedEpisodeFiles`) lists the
files that belong to a series but to no episode, by series title and then path. No season
lists such a file, so it can't be found by browsing the series. Usually its name gives no
episode Silo can use: episode 0 (`S16E00`), no number at all, a number without a season
that doesn't identify one episode, or an air date that doesn't settle on one episode (see
the [naming rules](architecture/media-naming.md)). A numbered file can also stay unlinked when
the series' [episode order](architecture/episode-ordering.md) has no episode for its numbers.

The list leaves out extras, missing files, files in a disabled library, and series in no
library. It also leaves out files of a series that is still `unmatched`, `pending`, or
`ambiguous`, unless an admin ignored that series; otherwise the unmatched items list
covers it. A file can appear briefly after its series matches and before its episodes
are linked. Scanning an unchanged file again doesn't link it: a file named by the air
date of an episode the provider added later stays listed until the next metadata refresh
for the series. A refresh doesn't look up episodes for a series an admin ignored: its files
need an episode number, and a season from the name or the season folder.

`getLibraryCapabilities` reports `unlinked_episode_files` when the server supports the list.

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

## Dialogue processing

The library resource carries `dialogue_processing_enabled`, the library's Watch
Companion opt-in: when it is on, the library's subtitle dialogue may be sent to the
server's AI provider to write recaps and answer viewers' questions. It appears on every
library read; a server that predates it omits it, which a client reads as `false`. It is optional
on `createLibrary` (omitted means `false`), and is an optional, non-nullable member
of the `updateLibrary` body (omitted leaves it unchanged). Existing libraries have it
off. Turning it off needs no AI provider. It takes effect only while the server's
`watch_companion.enabled` setting is on and an AI provider is set.

A restore keeps the setting off on a library where it is off here, and a restore
with no live server turns it off on every restored library.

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
refresh. Deletion stages have no honest shared work denominator and omit progress.
Successful work exposes a named `refresh_result` or `deletion_result`. A failed job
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
`200`, and succeeded, failed, or noncancelable deletion jobs return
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
