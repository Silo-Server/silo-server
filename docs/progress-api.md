# Progress bootstrap API

The bootstrap protocol returns a durable, immutable **full replacement** of
one profile's server progress. It does not provide incremental deltas. Ordinary
`GET /api/v2/progress` remains browse pagination, and
`POST /api/v2/sync/progress` remains a separate upload operation.

Every bootstrap operation requires the existing account/profile authentication
and PIN gates. The service rechecks the current credential, account, profile,
effective policy and generation. Responses use `Cache-Control: no-store`.

| Operation | Method and path | Success |
| --- | --- | --- |
| getProgressBootstrapCapabilities | GET `/api/v2/sync/progress/capabilities` | 200 capability document |
| createProgressBootstrapSnapshot | POST `/api/v2/sync/progress/snapshots` | 201 first page and canonical Location |
| getProgressBootstrapSnapshot | GET `/api/v2/sync/progress/snapshots/{snapshot_id}?cursor=…` | 200 next page |

Capability state is `available` only for the selected account's PostgreSQL store
on the central authority database with the production policy service configured.
SQLite reports `unsupported`, with `allowed=false` and no installation/generation
identity. Missing configuration or schema reports `not_configured`; dependency
outages return a safe 503 Problem. Capability availability does not switch a
provider or claim native clients have adopted bootstrap.
The document includes `mode="full_replace"`, `incremental=false`, installation
and generation identifiers when available, and the admission limits below.

## Admission and continuation

Create accepts `{ "request_id": "<UUID>", "limit": 200 }`. Limit is optional,
defaults to 200, and must be between 1 and 200. Generate a request ID once for an
admission intent and persist it with the staged replacement. Repeating it within
the retention horizon returns the same first page, without recapturing state or
extending expiry. Changing its limit returns `snapshot_request_conflict`.
A new request ID means a new snapshot and consumes another admission slot.

Each page contains `snapshot_id`, `installation_id`, `account_id`, `profile_id`,
`generation`, `mode`, `captured_at`, `expires_at`, stored `item_count`, `items`,
`page`, and `complete`. Account/profile IDs are strings. Items use the existing
progress projection: `media_item_id`, `position_seconds`, `duration_seconds`,
`completed`, and `updated_at`. Completion false and position zero are real values.

Follow only `page.next_cursor`, keeping the same snapshot path and captured
account/profile. Tokens bind the operation, replacement mode, installation,
account/profile, access digest, generation, snapshot, page size, ordinal and
expiry. Clients cannot choose an offset or pass a legacy numeric `since` value.
A terminal page has `complete=true`, `page.has_more=false`, no next cursor, and a
`completion_token`. That token is a signed completion receipt, never an upload
acknowledgement, continuation cursor, or incremental checkpoint. An empty terminal
snapshot is a valid instruction to clear the matching server-derived cache.

After the final authority check, the service rechecks that the snapshot is
still active before returning any page, including terminal pages.

Admission is synchronous and bounded to 30 seconds, 100,000 visible rows, and 64
MiB of retained normalized JSON payload. There are at most two active snapshots
per account. Snapshots expire after 15 minutes. Authorized page rechecks also
expire a snapshot early when a captured item loses visibility, including removed
titles. Captured payloads stay immutable, and racing readers both receive a
reset. Early expiry releases the active slot, allowing replacement with a fresh
request ID. Expired payloads are removed by bounded startup/minute cleanup;
metadata remains for 24 more hours to distinguish expired retries from new
requests. Retry safety is finite: after that metadata horizon the server may
admit a reused request ID anew. Clients must start a fresh intent and staging
cache after expiry rather than relying on indefinite replay.

## Failures and client obligations

Existing 401/403 authentication and PIN failures apply. Missing or foreign
snapshots return 404 before cursor parsing. Malformed, tampered, wrong-operation,
or mismatched cursors return 400 `invalid_cursor`. Known expired snapshots and
changed generation/access return 409 `sync_reset_required`; start a new intent.
Changed admission input returns 409 `snapshot_request_conflict`. Admission bounds
return 413 `progress_snapshot_too_large`, never a truncated successful result.
Quota exhaustion returns 429 with `Retry-After: 30`. Unavailable dependencies
return 503 without database errors or source values.

Stage every page separately from the visible cache. Check captured authority after
each asynchronous operation and atomically publish only a complete replacement
for that same installation/account/profile/generation. Keep the previous cache
when staging fails or expires. Preserve downloads and the offline event queue;
completion receipts acknowledge neither. Do not OR previous completion state into
a replacement. Upload acknowledgements remove only the exact submitted event IDs,
never events appended while an upload was in flight.

Apple and Android adoption remains coordinated follow-up: persisted staging and
request ID, atomic replacement, completed-to-incomplete handling, empty replacement,
interruption/restart recovery, identity-switch cancellation, and offline-queue
preservation must be verified before backend conversion can be activated.
See [Playback-origin uploads](#playback-origin-uploads) below for progress
upload access rules.

Storage and transaction invariants are described in
[progress bootstrap storage](architecture/progress-bootstrap.md).

## Clearing a resume position

`clearResumePosition` (DELETE `/api/v2/progress/{media_item_id}/position`)
clears the acting profile's resume position on a movie or episode and answers
204. It is the manual edit for an item someone skimmed and does not want left
partly watched. The progress entry stays with `position_seconds` 0 and keeps
`completed` and `duration_seconds`, so a rewatched item stays watched. Watch
history is untouched. Mark unwatched (`unmarkWatched`) is different: it also
clears the watched state. It keeps watch history too, but plays from before the
unmark no longer count as watched, and watch providers keep theirs. Only
`removeHistoryEntries` removes plays from history. The web app offers Mark
Watched and Mark Unwatched (`unmarkWatched`) on a partly watched movie or
episode, rewatches included.

`markWatched` on a partly watched item records a play. On a rewatch in progress
(a watched movie, episode or audiobook with a resume position) it records
another completed play and clears the position, where it used to be a no-op. So does a
mark on a book whose play button opens such an audiobook. A
season or series mark leaves those episodes alone, as do the
Jellyfin played endpoints. A repeated mark records nothing until playback sets
a new position, so it is not exactly once: a retry that lands after a new
progress report records another play.

An audiobook's manual play uses the total duration of its present files,
grouped by recording root and library, then takes the longest copy the
profile can access. If those files report no usable duration, it uses the
catalog runtime when available, otherwise zero. A file lookup failure aborts
the mark before progress or history is written. Unmarking does not require a
duration lookup.
Audiobookshelf-compatible Reset Progress also clears listened state through
the shared history cutoff; it keeps the plays in history without letting
them restore completion on native reads.
New ABS reports and session ticks stay newer than that cutoff, including when
reset covered a future-dated imported play.
ABS reset requires an accessible audiobook; unknown or inaccessible targets
return 404 without writing a cutoff. Progress reports serialize with reset
under the shared profile history lock before reading that cutoff.

The write is stamped with the server time. It advances the delta-sync cursor, so
other devices receive the cleared position, and an older provider resume point
cannot restore it. No watch-provider event is sent, so a provider that kept a
resume point from an earlier scrobble keeps it. Like mark unwatched, clearing an
episode of a [dropped series](architecture/dropped-shows.md) ends the drop, and
watch sync then lifts it on providers that sync drops. When a position was
cleared, the server publishes `user_state.changed` with `change: "progress"`.

An item without a resume position is a no-op 204. A season, series, book or ebook has
no single resume position and fails validation at `path.media_item_id` (422). An
unknown or hidden item is 404, and so is an audiobook: `markWatched` handles
audiobooks, but this operation does not cover them. The operation is profile scoped and
`non_retryable`: a delayed retry would also clear a position recorded after the
first request.

Clients detect the operation with `getProgressCapabilities`
(GET `/api/v2/progress/capabilities`), a profile-scoped capability document
whose `clear_resume_position` is true when it is served, whose
`mark_watched_records_rewatch` is true when `markWatched` records a rewatch in
progress, and whose `batch_watched` is true when `patchWatched` is served. An
older server answers that mark with a 204 that records nothing, so a client
checks the flag before offering Mark Watched on a rewatch. Jellyfin clients
already have the equivalent: `PlaybackPositionTicks` 0 without `Played` on
`/UserItems/{itemId}/UserData` ([Jellyfin compatibility](jellycompat-api.md)).

## Batch watched and unwatched updates

`patchWatched` (`PATCH /api/v2/watched`) atomically marks up to 100 targets
watched and/or unwatched for the acting profile in a single transaction and
answers `204 No Content`. Request bodies supply `watched` and/or `unwatched`
arrays of catalog IDs (combined count 1..100, unique, non-overlapping).

The seasons and series in `unwatched` may cover up to 10,000 distinct episodes,
including episodes without files. A series and a season of that series count
their shared episodes once. The server checks this limit before locking the
profile. For larger requests, split the series or send individual seasons.

A clear includes episodes with files and episodes without files that still
have visible history or progress. The server checks that history and progress
under the profile write lock before changing any titles. The two lists together
may target at most 5,000 distinct items after expansion. An episode named
directly and through its parent on the same side counts once. Direct movie, episode, and
audiobook targets in `watched` preserve rewatch recording semantics, whereas
episodes expanded from a season or series leave active rewatch positions alone.
Any unknown or inaccessible target fails atomically with `404`; ebooks,
exceeding either limit, or any overlap between expanded `watched` and
`unwatched` leaves fails atomically with `422` before any write occurs. A book in
one list and one of its editions in the other is an overlap too, whichever edition
the book would change.

In `watched`, a book marks the edition its play button opens; in `unwatched`, it
clears every finished edition. A book's ebook editions count toward the
5,000-item limit. An ebook that is already finished keeps the time it was
finished.

`library_id` is the library the books were opened from. It matters only when
`catalog.scope_versions_to_library` is on: a book in `watched` then marks the
edition its page opens in that library. If the book has no visible edition in
that library, it falls back to the edition chosen without `library_id`. Non-book
items ignore `library_id`. `markWatched` and `unmarkWatched` accept the same
value as a query parameter. Servers whose
[search capabilities](catalog-api.md#books) report `books` accept `library_id`.

Everything is written in one transaction, so a failed request changes nothing.
One case differs: when the server stores user data in SQLite files
(`userdb.backend=sqlite`), ebook reading progress still lives in PostgreSQL. The
server then writes ebook changes last, just before committing the SQLite
transaction; if that commit fails, those ebook changes remain.

The operation is `non_retryable`: after a failure, read the current state before
sending a new request. It is admitted by the `watch:write` API key scope.

## Playback-origin uploads

`POST /api/v2/sync/progress` uploads playback positions,
including client-owned audiobook timelines and offline queues. Neither
`force_overwrite` nor `updated_at` carries playback authority. Genuine manual
watch-state edits and trusted imports use separate operations and retain their
existing behavior.

A book has no progress of its own. Name the audiobook that was played, one of the
book's [editions](catalog-api.md#books), in `media_item_id`. An entry with a
book's ID fails with `status` 422 in its `failure`; other entries are still
saved. Correct the ID before sending it again.

V2 progress uploads, including offline and forced writes, require access to open
the item. When both library membership and file rows are gone, a profile with
unrestricted library access can update a movie or show only if its own History
still shows that title. Episodes follow their show. Another profile's history or
progress alone does not qualify. Rejected entries return "Catalog item not
found." and others proceed.

A multi-part audiobook starts with `progress_persistence: "client"`, so the
playback session records no resume position of its own. The client owns the
timeline and reports the global book position through
`POST /api/v2/sync/progress`. Session progress and stop
([playback API](playback-api.md)) still sequence the session itself; they do not
carry the book position for these attempts.

## Which session keeps the resume point

One item has one resume point for each profile. When two devices play it, the
session that played most recently keeps the point, whichever report arrives last.

- A heartbeat counts from when the server accepted it. A paused client that
  repeats its position has not played since it paused.
- A stop counts from the session's last play before the stop, or from its start
  when it never reported. If another session has saved since, that session keeps
  the point. The stop still adds its history entry, and a stop that finishes the
  item still marks it watched.
- Marking an item watched or unwatched and setting a position apply when they
  arrive. A sync upload with `updated_at` applies when it is newer than the stored
  progress ([offline sync](downloads-api.md)). None of them holds a later stop back.

This covers single files, multipart items and Jellyfin apps.

## Multipart video

A multipart movie (CD1/CD2) or split episode (part1/part2) keeps one progress row
for the whole item. `position_seconds` and `duration_seconds` are on the item's
whole timeline: the durations of the earlier parts plus the position inside the
part playing. Clients can draw a progress bar from them and need no other
arithmetic. Each part lasts as long as its longest present copy in the requested
file's library. Only the last part can mark the item watched, and its end credits
count from where it starts.

The server saves a part's progress, stop and history for an attempt that listed the
client feature `multipart_item_timeline_v1` on start
([playback protocol](architecture/playback-protocol-v3.md#21-get-playbackcapabilities)).
Such a client reports positions inside the playing file and does the following:

| To | Send |
| --- | --- |
| Resume | No `start_position`. The server opens the right part, which can be a different file from the one named. |
| Start over | `start_position: 0` with a file of the first part. |
| Play the next part | `start_position: 0` with a file of that part. |

The server remembers the file that played and the position inside it, so a rescan that
changes an earlier part's duration does not move the point. If that file is gone,
another copy of the same part plays, then the whole-item position decides.

With `allow_alternate_versions: false`, the server opens another part only as the same
version: same library, resolution, dynamic range and video codec.

When the server can't open the saved point, it starts the named file from the
beginning and saves no position until the viewer passes that point. This happens
when the part is missing, the pinned version doesn't have it, or no copy the viewer
may play reaches that far. An explicit `start_position: 0` saves right away.

When a scan finds only one part left, or one file has replaced the parts, that file counts
as the whole item. It resumes the saved point if the point is inside that file. Otherwise it
starts over the same way. A `start_position` that is the saved whole-item position, or past the
file's end, is read as the saved point.

An attempt without the feature saves nothing for a part. If its `start_position` is
the saved whole-item position, or up to 30 seconds before it, the server opens the
part that position falls in. So does a position past the end of the named file. With
`allow_alternate_versions: false` it stays on the named file and starts over when the
point is in another part.

Nothing is saved while any part is missing or has no known duration.

`syncProgress` doesn't name a file, so it can't say which part an offline play was in.
The newest event applies as it is: finishing any part offline marks the whole item
watched. A finish that arrives after newer online progress in a part changes nothing.

Jellyfin apps list each part as a version and report the position inside it. The server
converts both ways. It saves the whole item, returns the position inside the part, and
lists that part first. The played percentage is the share of the whole item.
