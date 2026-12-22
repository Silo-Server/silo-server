# Multipart progress

How Silo saves and resumes a movie or episode that is split into several files. The
[progress API](../progress-api.md#multipart-video) describes the behavior for clients.

## What a row holds

`user_watch_progress` has one row per profile and item.

| Column | Meaning for a multipart item |
| --- | --- |
| `position_seconds`, `duration_seconds` | The whole item. Progress bars and older readers use these. |
| `last_file_id` | A copy of the part that played: the requested file when it is one, else the playing file. |
| `last_file_position_seconds` | The position inside that part. |

A null `last_file_position_seconds` means `position_seconds` counts inside one file. Every
single-file row has it null. Multipart rows from before the column need no backfill,
because native clients saved nothing for a part and Jellyfin apps saved the position
inside the file. Imports, watch providers and sync uploads can save a whole-item position
without a file. Their `duration_seconds` matches the item's total, which tells the two apart.
A new importer has to keep that true: `GetMediaDuration` adds up the parts for this reason.

Every writer of the position sets or clears the column. An older server doesn't know it,
so the `clear_replaced_file_position` trigger clears it when the position, duration or file
changes and the column doesn't. The trigger can also clear a correct value when a play moves
to another part at the same local position. The whole-item position then places the point.

`internal/playback/parttimeline` does the conversion for native playback and for the Jellyfin
layer. Don't add part arithmetic elsewhere.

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

## Starts that can't resume

The point is protected by `multipart_start.hold_until_seconds` in the attempt's durable
request, so any server applies it. The attempt saves nothing until its position on the whole
item reaches that value. The first save past it removes the value, so rewinding saves normally.
`multipart_start.part_index` names the part that plays, which lets a replan use the requested
copy when the playing copy's row is gone.
