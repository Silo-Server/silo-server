# Multipart progress

How Silo saves and resumes a movie or episode that is split into several files. The
[progress API](../progress-api.md#multipart-video) describes the behavior for clients.

## What a row holds

`user_watch_progress` has one row per profile and item.

| Column | Meaning for a multipart item |
| --- | --- |
| `position_seconds`, `duration_seconds` | The whole item. Progress bars and older readers use these. |
| `last_file_id` | A copy of the part that played: the requested file when it resumes at the same point, else the playing file. |
| `last_file_position_seconds` | The position inside that part. |

`last_file_position_seconds` is null on every single-file row, and on a multipart row whose
writer didn't know the part. Such a multipart row counts inside a file when `duration_seconds`
is that file's own length, and on the whole item otherwise. Rows from before the column need no
backfill: native clients saved nothing for a part, and Jellyfin apps saved the position inside
the file with the file's length.

Imports and watch providers save the whole item, and their length can differ from Silo's total. A
new importer must save the length of the whole item, so `GetMediaDurations` adds up the parts of
a movie or episode.

A sync upload names the item and not the file. An app that played a part offline sends the
position inside that part with its length, which reads as a position in the part last played when
the lengths match. One that is newest applies as it is, so finishing any part offline marks the
whole item watched. `LatchCompletion` ignores a finish that arrives after newer progress in a part:
on Postgres by the item's files, and on both stores by a set `last_file_position_seconds`. On
SQLite a late finish therefore still counts when that column is null, such as after an offline play.

Two kinds of older rows can't be told apart and resume in the wrong part until the item plays
again. Before the column `GetMediaDuration` returned the longest part's length, so a multipart
movie imported from a watch provider looks like a Jellyfin play inside one part. A Jellyfin play
that never stopped names no file, or the part last stopped, so when the parts' lengths differ it
can look like the whole item.

Every writer of the position sets or clears the column. An older server doesn't know it,
so the `clear_replaced_file_position` trigger clears it when the position, duration or file
changes and the column doesn't. The trigger can also clear a correct value when a play moves
to another part or copy at the same local position, or a rescan changed an earlier part's
length. The whole-item position then places the point until the next write.

`internal/playback/parttimeline` does the conversion for native playback and for the Jellyfin
layer. Don't add part arithmetic elsewhere. Jellyfin apps see the resumed part listed first. A
Jellyfin download that names no file still gets the catalog's first version (`DownloadFileID`),
because the resume point can move between two ranges of the same download. A list row carries no
versions, so `openListedPart` resolves it from the item's files. A later part opens at least one
second in, because those apps take 0 as no resume point.

## Order between sessions

`resume_at` and `resume_session_id` record which session owns the point and when it last
played. The attempt row keeps that time with its last sample, and the stop receipt carries the
time from before the stop as `played_at`. A finalizer on another server therefore orders the
stop the same way. A receipt sealed by an older server has no `played_at`, so its stop counts
from the attempt's start.
A stop gives way only to another session's later save. A change made by a person clears
`resume_session_id`, so it never holds a stop back.

Jellyfin reports carry no time or sequence. A report while playing applies as it arrives. A
stop or a paused report applies while the row still holds that play's position, or when no
other session has saved since the play started. The play's ID and start are shared between
servers, so any of them can decide.

A paused client repeats an old position, and a session can expire long after its last report. On
both APIs these give way to a change a person made since: they don't undo marking the item
watched, and they don't bring back a row that marking the item unwatched removed.

## Starts that can't resume

The point is protected by `multipart_start.hold_until_seconds` in the attempt's durable
request, so any server applies it. The attempt saves no position until it reaches that value on
the whole item, whatever the row holds by then. The first save past it removes the value, so
rewinding saves normally. Finishing the item always counts.
`multipart_start.part_index` names the part that plays, which lets a replan use the requested
copy when the playing copy's row is gone. An older server drops `multipart_start` when it
rewrites the request on a replan, so the `keep_multipart_start` trigger puts it back.
