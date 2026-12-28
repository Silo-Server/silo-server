# Dialogue Transcripts

`internal/dialogue` builds a timed transcript of one media file in one language from the file's
subtitles and keeps it in `dialogue_transcripts`. [Watch Companion](watch-companion.md) reads it
for "Just said" and for its recaps. Nothing is built until one of them asks, and nothing is written
to a subtitle row, a kept track or a media file.

Dialogue is off until an admin turns on the `watch_companion.enabled` server setting. Every node
reads it live, so changing it needs no restart. While it is off, `getWatchCompanionCapability`
answers `disabled` and the reads and requests answer 409, so no new transcript is queued. The
builder and its queue exist either way, sitting idle while the setting is off. A build already
queued when the setting is turned off finishes; it runs on the server and sends nothing.

## The Transcript

One row per `(media_file_id, language)`, where the language is a language key: the language, plus
the script when it is not the language's usual one, and never the region. `en`, `eng`, `en-US` and
`en-GB` are all `en`, so a title that mixes them has one English transcript per file; `zh-Hant`
and `zh-TW` are `zh-Hant`, apart from `zh` and `zh-Hans`. A requested or profile language is reduced
the same way, and the response names the key. The payload is one zstd frame holding three sections:
the normalized text of every run, joined, with one space between cues and one newline between runs;
a map from each non-empty cue to its offset in that text; and every cue's start and end in
milliseconds and its cleaned text. Cues are the lines a player shows, cleaned by
`subtitles.CleanCueText`, in start order. A run goes on while the next cue starts at most 2 seconds
after the previous cue ends. `payload_version` names the layout, `Normalize` and the run rule the
row was built with. The row also holds what it was built from and for:

- the media file's identity: hash, size and duration;
- `source`, the descriptor of the subtitle source read (`Source{Chosen, Skipped}`);
- `status`: `building` (a node holds the lease in `claimed_by` until `claim_expires_at`),
  `complete`, or `failed` (`failure_count`, `last_error`, `retry_after`).

The table is derived data. It is left out of backups, and deleting a media file deletes its
transcripts by cascade. An uncompressed payload is at most 64 MiB.

## Sources and Their Order

For a file and a language, `Lister.Candidates` lists the sources in rank order: embedded text
tracks, then text sidecars, then downloaded subtitles, then [picture tracks](#picture-tracks) the
server can read. A forced track, a commentary track, any other image track and a source with no
language tag whose key is the language are not candidates. Within a kind
a regular track ranks before a hearing-impaired one, then the lowest stream index or row ID. Among
downloaded subtitles, one Silo's AI made (provider `transcribed` or `translated`) ranks after every
other one, from a subtitle provider or an upload, whatever its row ID or hearing-impaired flag;
the regular-first rule and the row ID then order each group.
`Describe` picks the first candidate that is not in the row's `Skipped` list; the builder and the
reader both call it, so they cannot disagree about which source a transcript is read from.

A build reads the chosen source and falls to the next one in the same language when it fails. It
captures the descriptor before reading and stores that one, so a source that changes during the
read leaves a descriptor that no longer matches and the next read rebuilds.

### Picture Tracks

Many discs carry English only as PGS, which stores each subtitle as a picture. `internal/pgstext`
decodes a PGS track and reads its pictures with the `tesseract` command, which Silo's images
install. A PGS track is a candidate when all of these hold:

- the language is English, the only model shipped and the only language `Reader.Reads` accepts;
- the file is Matroska, where the index finds PGS packets;
- this server has `tesseract` and its English model. It checks once, when first asked.

Every API server of a cluster should have it, as the same image gives them. A server without it
uses a transcript another server read, or is reading, from pictures, and never claims that row. Until
one has, it offers only the languages the file has as text, so it may write a recap in one of them.

A display set becomes one picture, dark text on white, shown until the next set, or until its
packet's duration ends when it has one. It holds the part
of each object the set shows, at most two, and an object larger than a 4096x2304 frame is dropped. A
set that only changes the palette is a fade of the same subtitle, drawn in the palette that shows
the colours it uses brightest.
Subtitles with the same text and at most 100 ms between them are one. The build fails the track, and
tries the next source, when Tesseract's mean word confidence is under 70 of 100 or the track
averages less than one subtitle in 45 seconds, as a track of signs and titles does.

While a file's English row is failed on its present tracks and inside its backoff,
`Lister.Languages` leaves out the English its pictures offered and `Service.Transcript` answers
that the file has no English subtitles, so every reader goes on to a language the file has as text.
The web app asks once for a recap in that language when it sees the change. A "So far" recap
already asked for in English fails with the pictures. A "Previously on" one reads earlier episodes,
so it can still finish and be stored beside the new one. Text subtitles never lose their language
this way.

Pictures are written to a temporary directory as they are drawn and removed after they are read, in
batches of 64 pictures or 32 MiB, whichever comes first, with at most three batches on disk. A
film takes about 40 seconds of CPU time on a 2024 server core; two processes run at once on a node,
one thread each, at a lower priority than playback.

## Freshness

A transcript answers only while the media file (hash, size, duration) and the chosen source are
unchanged. A source's version is: for an embedded track, text or pictures, its stream index, container track ID and
the file's modification time; for a sidecar, its path, size, modification time, content SHA-256 and
the timing row's ID and revision; for a downloaded subtitle, its row ID, content hash and revision.
A read builds the current descriptor of each file from the database and compares it with the
row's `source` without reading the payload. `Lister.Current` walks a file's sources in rank order
and stops at the first one not in the row's `Skipped`: it makes one `stat` for each sidecar it
passes on the way, so a file whose chosen source is an embedded track makes none, and one whose
chosen source is a sidecar makes one for it and one for each sidecar skipped before it.

A stat on a stalled network mount can block until the mount answers, so one call does not wait
for it. `Lister.Current` lists up to 64 files at once and ends all its stats 5 seconds after it
starts. A file whose stat has not answered by then is reported as unanswered, neither read nor
queued, and the next call asks again; the files that have no sidecar to stat, and the files on
mounts that answer, are not held up. When more files than the 64 at once are stalled together, the
files queued behind them that need a stat are unanswered too; a queued file with no sidecar to
stat is still answered.

A source that failed and has not changed since is kept in `Skipped`. A file whose preferred source
failed and whose fallback answered therefore stays current: a read does not try the failing source
again until it or the media file changes. A failed row stays failed until `retry_after`
(`mediaartifact.RetryDelay` of the failure count) or until a source or the file changes; a
build inside the backoff reads nothing and leaves the failure count alone. A retry that a stopped
node never finished leaves the row `building` with every source skipped; the next build, once the
lease ends, reads those sources again like any retry and records a failure only when a read fails.
A build claims with the descriptor a read compares, skipped sources included, so a file another
node already holds under a live lease is left to that node.

### The "Missing" Rule

A read and the claim statement decide "missing" by one rule. `Store.Claim` is one conditional
upsert that writes only when the row is absent, or its identity or `source` differs from the
caller's, or it is `failed` with `retry_after` reached, or it is `building` with
`claim_expires_at` reached; every comparison uses Postgres's `now()`. `classify` in
`service.go` reads the same clauses from the other side, and `TestClassifyAgreesWithClaimDB` runs
both against every row state. A file a read queues is a file the claim takes.

A build chooses its source from the row it read, so a claim over a different identity or `source`
counts only while `updated_at` still is that row's. When another build has written the row since,
the claim is refused and the next read decides again. Otherwise a server without Tesseract could
replace a transcript just read from pictures with its own failure to read the text.

For a file that still has a matching subtitle source, a row whose `payload_version` is above the
server's is never claimed and counts failed on that server, whatever its state. For the same
identity and source, a row whose `payload_version` is below the server's is missing unless it is
building under a live lease; a failed one is missing even inside its backoff. A server therefore
rebuilds the rows an older server wrote. After a rollback, the rows a newer server wrote stay
unreadable on the older one until the newer version returns or an operator deletes them
(`DELETE FROM dialogue_transcripts WHERE payload_version > N`; the table is derived data). Changing
`Normalize`, the run rule or the stored layout bumps `PayloadVersion`;
`TestPayloadBytesArePinned` fails until the new version's bytes are pinned.

### Residuals

Two cases stay stale until the file changes again, in exchange for no scanner change and no
background reconcile: a sidecar edited without changing its size or modification time, and a media
replacement that keeps its size, modification time and both ends (the hash reads only the ends).
A claim also takes a row under a live lease when the caller's identity or source differs from the
row's, so a changed file can be built twice at once; only the build that holds the lease when it
finishes writes its result or its failure, and the other writes nothing.

## Building

Each node runs a queue with two lanes, one for files read from text and one for files read from
pictures, so slow picture builds never hold up text. A lane holds at most 512 files; text runs 2
builds at a time and pictures 1, which uses both Tesseract processes. A full lane answers
`ErrBusy`. A build is claimed before it reads: the claim sets `building`, the holder and a lease of
`buildTimeout + 1 minute`, with `buildTimeout` 6 minutes, so a live build never loses its lease.
A node that dies leaves its lease to expire and any node takes the file at the next read.

Embedded tracks are read through the kept-track store when the playback side already holds the
track, otherwise through `keptsub.IndexReader` (2 tracks at once per node, 500 ms slow-read
threshold, 16 MiB cap, background priority). A PGS track is read through the index at normal
priority with 8 reads in flight and a 128 MiB cap. The index reader needs no kept-track store, so a server that has
none still builds. A sidecar read is at most 16 MiB and is cut off when the build's context ends,
so a stalled network mount never holds a worker past the build timeout; the read's own goroutine
outlives the build until the kernel returns the read. A downloaded subtitle is read as clients
receive it, with its timing correction.

## Access

`DetailService.DialogueFiles` is the one source of file IDs for dialogue. It resolves the target
with `resolveDetailTarget`, so a missing or hidden item, a hidden presentation library and a
synthetic season ID answer not found. Only a movie, a series and an episode go on; any other
authorized item answers `ErrDialogueTargetUnsupported` (`422`) before a file is read. It reads the
files (a series' through its episodes), orders them by season, episode and file ID, drops a
repeated file ID, applies `FilterMediaFilesByAccess` once, and drops files whose probe was
rejected. It adds no other rule: episodes inherit their series' rating through
`resolveDetailTarget`.

Watch Companion reads and builds only those files, so a restricted profile never causes a read of a
file it may not play.

## Limits

| Limit | Value |
|---|---|
| Queue per node | text: 512 files, 2 builds at once; pictures: 512 files, 1 build |
| Build timeout and lease | 6 minutes, and the timeout plus 1 minute |
| Index reads per node | 2 |
| Sidecar read | 16 MiB |
| PGS track read | 128 MiB, 8 reads in flight |
| Tesseract processes per node | 2, each on one thread |
| Cue gap | 2 seconds |
| Sidecar stats of one call | 5 seconds in all, 64 files at once |
| `Retry-After` when the queue is full | 30 seconds |
| Uncompressed payload, on write and read | 64 MiB |
