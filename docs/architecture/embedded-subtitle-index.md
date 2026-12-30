# Reading embedded subtitles through the container index

A subtitle track's packets are spread through the whole media file, so
extracting one with FFmpeg reads all of it: minutes on network storage.
`internal/embeddedsub` reads only the track's packets, found through the
file's own index. The server hands those packets to the same FFmpeg conversion,
so the output bytes don't change. For on-demand HLS segments whose window
contains only plain SubRip or WebVTT cues, the server writes the same bytes
itself without starting FFmpeg.

## What it reads

- **Matroska.** `ReadIndex` reads the EBML header, the seek heads (following
  one that points at another), Info, Tracks, Tags and Cues. It never walks a
  cluster, so Cues stored after the clusters without a seek head entry are
  not found. `ReadPackets` reads, per cue, the cluster's head (its Timestamp,
  once per cluster) and the block at the cue's CueRelativePosition. The two
  reads go out together: the block read starts where the block would be with
  the shortest cluster header and covers the seven bytes a longer one adds.
  A cue without CueRelativePosition costs a walk of its cluster's element
  headers instead. Nonzero CodecDelay, nondefault TrackTimestampScale, or
  CueBlockNumber greater than one without CueRelativePosition makes the
  track unsupported, so FFmpeg preserves its timing and block identity.
- **MP4 and MOV.** `ReadIndex` walks the top-level boxes to `moov` and
  expands each text track's sample table (stsd, stts, stsc, stsz, stco or
  co64). Edit lists are mapped when they are leading empty edits plus one
  edit at normal rate. Fragmented files, composition offsets and sample
  entries other than tx3g and QuickTime text are reported as unsupported.

The parsing primitives shared with `mediaprobe` and `playback/keyframes` live
in `internal/matroska`.

## Completeness

A Matroska track's cues are trusted only as far as the file can vouch for
them. `Completeness` is `complete` when the cue count equals the muxer's
`NUMBER_OF_FRAMES` statistics tag, `incomplete` when it differs, `unknown`
without the tag, and `none` without cues. FFmpeg may copy mkvmerge's old
count when cutting or converting, and the parser preserves the frame count
and `incomplete` rating for all callers.

`ReadPackets` refuses `none` (`ErrNoCues`) and, unless asked, `incomplete`
(`ErrIncompleteCues`). Playback callers still fall back to demuxing the whole
file, and HLS and the kept store never promote mismatched indexes. Dialogue's
read-only `IndexReader` is the only caller that can read indexed text despite
a mismatch, and only when `WritingApp` starts with `Lavf` and the same track
`Tag` has a different non-empty `_STATISTICS_WRITING_APP`. Tracks with no cues
stay unusable, and unindexed lines can still be missing from a transcript. A
cue that points at data that isn't the track's block, is cut off, or doesn't
decompress is reported in a `DamagedError` alongside the packets that were
read. Laced blocks count as one cue for several frames, so a laced track
tagged with `NUMBER_OF_FRAMES` rates `incomplete`.

## Same output as extraction from the source

Packets go back to FFmpeg as a one-track file on stdin, written by
`WriteStream`: a subtitle-only Matroska stream (`WriteMKS`) or a one-track MP4
that copies the source's ftyp, mvhd, tkhd, edts, mdhd, hdlr and stsd boxes.
`playback.StreamExtractSubtitle` (with `StreamExtractOpts.Packets`) and
`ExtractSubtitlePacketsWithFormat` run the same output options on it as on
the source. The tests compare the bytes against FFmpeg's extraction from the
source for SubRip to WebVTT and SubRip, ASS to ASS and WebVTT, PGS to SUP,
and mov_text to WebVTT and SubRip. Invariants that keep them equal:

- **Timestamps.** A demux of the source subtracts the source's start time
  (ffprobe's `format.start_time`, from all streams), and a subtitle-only
  stream has none of its own. The conversion runs with
  `-copyts -itsoffset -<start time>`, so the same offset applies.
  `playback.SubtitleSourceStartTime` reads it with ffprobe, which reads only
  what FFmpeg probes at the head of the file; keep it with the index.
- **Block layout.** `WriteMKS` writes each packet with the duration and
  keyframe flag FFmpeg read from the source block, and leaves out a duration
  that came from the cue or the track default. The frames of one laced block
  go back into one laced block: FFmpeg keeps a laced block in one buffer, and
  its SubRip decoder reads a frame's text on into the frames after it.
- **Order.** Packets are written in file order, the order FFmpeg demuxes.
- **MP4 times.** Samples keep their decode times in media ticks; a gap before
  or between a window's samples is filled with empty text samples.

When a cue starts before the source's start time, FFmpeg's muxer shifts the
whole output later so no timestamp is negative (`avoid_negative_ts`). Extraction from
the source does it too, so the whole-track output matches, but a window that
leaves that cue out isn't shifted. Windows can also differ from FFmpeg's own
seek through the source, which lands on whatever packet precedes the seek
point; an empty window converts to the WebVTT header alone.

## Windows

`ReadPackets(from, to)` returns the packets that show at any time in
`[from, to)` on the container's timeline, before the start time is
subtracted. A packet without a duration shows until the next one starts,
so the last packet to start by `from` is always included. Cues that carry
CueDuration bound the lookback exactly; otherwise it starts at 30 s and widens
when a block read turns out to last longer, up to 10 minutes, so a long
packet that started earlier than any packet read can still be missed. The
frames of a laced block are kept or dropped together, since FFmpeg converts
each frame with the ones after it in view.

A PGS display set can place objects that an earlier set of its epoch defined.
When a PGS window opens on such a set, the read goes on backwards to the last
epoch start or acquisition point, where a decoder can start, and returns the
packets from there. This lead-in is bounded to 10 minutes, 3 seconds of
reading (or half of what is left before the caller's deadline) and the read's
own memory and I/O budgets. When one of them, or a damaged block, comes before
the set a decoder can start from, the window is returned without a lead-in. So
it is when a read is still stalled once the time is up, wherever its block lies,
or when a cluster without block positions in its cues holds both that set and a
damaged block. A stalled read finishes in the background and keeps its
packet-read slot. A window cut from the cached `.sup` starts at the same
kind of set, within 10 minutes and 16 MiB. Finding it reads the file once up
to the window, as FFmpeg's seek does, and is given up after 3 seconds, when
the request ends, or at once when 16 such searches are already running. One
stuck on stalled storage counts until its read returns. A window FFmpeg
demuxes from the source starts where it was asked to, with no lead-in.

## Use

An `Index` is immutable and safe for concurrent use; `Cache` keeps them by
path, size and modification time, and concurrent misses share one read. A
process keeps one `Cache` (`playback.SubtitleIndexes`, 64 MiB), for sources
and kept tracks alike, which kept-track serving, on-demand renditions and the
planner all read through. `ReadPackets` opens the file itself, sets
`POSIX_FADV_RANDOM` on Linux so the kernel doesn't read ahead around each
small read, keeps up to 16 reads in flight, and refuses a file whose size or
modification time changed since it was indexed (`ErrFileChanged`). What
indexes and reads may hold is bounded as [Bounds](#bounds) lists.

HLS streams read their on-demand subtitle renditions through it
(`playback/subtitle_rendition_tracks.go`): one window per segment, from the
track's kept copy when there is one (`playback.SetRenditionKeptTracks`, on
servers that keep tracks) or else the source, through that `Cache`. When every
cue in a segment's window is plain SubRip or WebVTT, the server writes the
WebVTT itself (`playback/subtitle_plain_webvtt.go`) with the same bytes FFmpeg
gives. No FFmpeg process starts for that segment.

Plain means cues in time order, each with times in whole milliseconds and a
duration of its own. Cue text has no markup except simple, closed, unnested
`<i>`, `<b>` or `<u>` tags; no ampersand, braces, backslash or control
characters; no blank line; and no space at the start or end of a line. For
WebVTT, this also requires a Matroska or WebM subtitle block with no identifier,
settings or comments, no track header metadata, and a whole-millisecond clock
offset. One cue that isn't plain sends the whole window through
`playback.ExtractSubtitlePacketsWebVTT` to FFmpeg with the options of the
stream's own cue output. ASS and MP4 text tracks always take that
FFmpeg path, and every path outside on-demand HLS segments uses FFmpeg.

One stream can mix direct and FFmpeg segments, so both outputs must match.
When `SILO_FFMPEG_VERSION` changes, run `TestPlainSubRipConvertsWithoutFFmpeg`
and `TestPlainEmbeddedWebVTTMatchesFFmpeg` with the new FFmpeg on `PATH`.

The planner checks with `playback.CueIndexedSubtitleTracks` which tracks
qualify before it lists them. Source-start probes share one run per file
version, with at most eight runs in flight. An excess cold request answers 404
for the player to retry.

Errors tell the caller what to do. `ErrNotSupportedContainer`, `ErrMalformed`,
`ErrNoCues`, `ErrIncompleteCues`, `ErrUnsupported` and `ErrTooLarge` describe
the file: fall back to FFmpeg. `ErrSlowReads` describes its storage, for a
read that set `ReadOptions.SlowRead`: once its last 16 reads took longer than
that on average, it sends no more (those already sent finish, so a read that
needs no more still succeeds), and the caller falls back to FFmpeg too.
`ErrFileChanged` means index the file again. A `DamagedError` comes with the
packets that were readable; a whole-track reader falls back. Any other error
is a failed read or the caller's context.

## Bounds

A crafted file can declare far more than it holds, so every allocation sized
from file data is bounded before it is made. A read past a bound fails with
`ErrTooLarge` or `ErrMalformed`, which callers answer by demuxing with FFmpeg,
or, for an on-demand segment, with an empty segment.

| What | Bound |
| --- | --- |
| Matroska metadata reads | EBML header 4 KiB, SeekHead and Info 1 MiB, Tracks and Cues 16 MiB, Tags 8 MiB; Info, Tracks, Cues and Tags together 32 MiB per index read |
| Matroska layout | 64 top-level elements read before the first cluster; 8 SeekHeads followed and 4 Tags elements read, each SeekHead's entries visited without keeping a list; Chapters and Attachments aren't read |
| Matroska tracks | 1,000 TrackEntries; 8 ContentEncodings kept per entry |
| Matroska frame-count tags | counts only for indexed subtitle TrackUIDs, at most 1,000; targets are visited without retaining a list, including repeated UIDs |
| Codec-private data | 16 MiB of decompression shared by an index's tracks, old and new buffers counted while one grows; a track past it is unsupported |
| MP4 metadata | `moov` 64 MiB; 1,000 tracks; `ftyp` 4 KiB and `mvhd` 64 KiB kept; each box a track keeps 64 KiB and all its index's tracks' kept boxes 16 MiB, a track past either keeping nothing and unsupported; the codec's private data is read from the kept `stsd`, not copied again |
| Index entries | 2^20 cues (Matroska) or samples (MP4) across an index's tracks, checked before any is kept; past it the Cues aren't trusted, or the MP4 index is malformed |
| MP4 output gaps | 4,096 empty samples synthesized across a written track; larger decode-time gaps fail with `ErrTooLarge` before expansion |
| Matroska output | clusters of about 1 MiB; a cluster holds its headers and frames under 4 KiB, and larger frames, a laced block's included, are written from their packets, never copied |
| Index construction | 256 MiB across every index load in the process, both containers, held until the load returns: an MP4 load reserves its worst case (movie, sample table, kept boxes) before reading `moov`; a Matroska load draws metadata read past its first 16 KiB probe, decompressed codec private data and cue lists as it allocates them. A load past it fails with a busy error and is retried, never cached |
| Index cache | 64 MiB by estimate, counting cues, samples, kept boxes and compression settings |
| Index reads | callers wait 30 s; a read that timed out stays registered until its I/O finishes, so retries of that file version share its timeout; eight reads at most across the process, timed-out ones included, and a load past them fails at once |
| Packet reads | eight operations across the process, including canceled ones until every worker exits; one operation per file version, track and window; a busy key or full limit fails a new read promptly |
| Local copies of kept tracks | 1 GiB per node by default, least recently used first; a copy being written, fetched or read, holds its size from before its first byte, so eviction makes room ahead, and fetches may not hold more than the budget |
| Kept tracks | a text track 16 MiB, a PGS track 128 MiB; one media file's tracks together at most the file's own size and 1 GiB; every kept text track together 16 GiB and every kept PGS track 48 GiB, past which no more are kept. The file and store checks are approximate (see Budget). A track past a bound isn't kept and is demuxed when requested |
| Whole-track flights | 16 running or queued per store and 8 per source file, including canceled workers until they exit; callers may join an admitted track at capacity; a request for another track is answered `503` with `Retry-After`, and whole-track text conversions demux instead: jellycompat within the source demux bound, AI translation in its job slots; a flight still waiting for a read slot stops when its last caller goes |
| Source demuxes | four FFmpeg runs reading a source file for a request's subtitle at once across the process, whichever subtitle cache runs them (native, jellycompat, transcode node): whole-track demuxes, a demux whose kept copy failed running again in the same slot, window demuxes of any length, and jellycompat's batch extract, one slot for all its tracks; a run past it is refused, not queued, and answered `503` with `Retry-After: 5` when nothing has been written yet, otherwise the response ends as a failed demux does; requests joining a running demux need no slot, a demux keeps its slot until FFmpeg exits even after its viewers leave, and warms (two slots per cache) and AI translation jobs (their job slots) are bounded on their own |
| Cold mirror downloads | eight workers and 256 MiB of recorded output bytes reserved across the process, including temporary files until their worker finishes cleanup; past these or the copies' budget no fetch starts: a whole track streams the object from storage, checked against the row's size and SHA-256 at its end, and a window reads the source; local copies and callers joining a fetch remain available |
| Opens and stats | observe the caller's context; one kernel call per path and 32 per process until it returns |
| One read's memory (`MaxBytes`) | 256 MiB by default, 128 MiB for a kept PGS track's whole read and 16 MiB for a text track's, 16 MiB (`WindowMaxBytes`) for a window; it counts packet data, blocks being read, decompression buffers before they grow, 1 KiB per selected cue or sample, 512 bytes per packet, and a window's visited flags and cue times, so a 16 MiB window selects at most about 16,000 cues |
| One read's source I/O | `min(4*MaxBytes, MaxBytes+128 MiB)` cumulative raw bytes read from storage, clamped to `[1 MiB, 384 MiB]` (64 MiB for a 16 MiB window or kept text track, 192 MiB for a 64 MiB burn-in track, 256 MiB for a 128 MiB kept PGS track, 384 MiB at default `MaxBytes`). Within that limit, one cluster walk for cues without `CueRelativePosition` reads at most 32 MiB. A cue whose block another cue in the same read already resolved to is reported as damage before the full block is read; a cluster walk discards duplicate blocks after reading them so they are not emitted twice. A cue pointing at another track's `SimpleBlock` (or a `BlockGroup` whose `Block` child starts within the initial probe window) is rejected before reading the rest of the block; other `BlockGroup` layouts remain capped by the cumulative source I/O limit. The first fatal job error cancels remaining jobs so the read releases its slot promptly |
| Blocks and samples | 16 MiB each, compressed or not |
| On-demand segments | eight conversion slots, each holding one read, so 128 MiB of read budget at once; 256 window reads running or queued; eight start-time probes |
| Decoder reset searches in a cached track | 16 at once per process; more fall back to the requested start |

Packet-read callers return promptly on cancellation. The operation keeps its
descriptor, budget and key until all its workers exit, so retries cannot start
duplicate blocked reads. A busy read is retryable for renditions; extraction
can fall back to demux.

## Kept tracks

A track read whole is kept, so reading it costs the source once on any node.
`internal/keptsub` stores it in a private blob store, the operational one when
there is one ([blob-storage.md](blob-storage.md)), as
`subtitles/embedded/<media_files.id>/<stream index>-<sha256>.<mks|mp4>` and
records it in `embedded_subtitle_tracks`, one row per file and probed stream
index.

The stored bytes are a subtitle-only stream FFmpeg converts in milliseconds,
with the same output options as a demux of the source, so every format,
window and offset comes from the existing FFmpeg conversion or, for plain
SubRip on-demand HLS windows, from the direct WebVTT writer
(`playback/subtitle_plain_webvtt.go`) that matches its bytes:

- **Read through the index** (`method = cues`): `WriteKept`, which is
  `WriteStream` plus, for Matroska, a Cues element ahead of the clusters with
  an entry and a CueDuration for every block, so `ReadIndex` reads the kept
  stream back to the same packets and windows can be cut from it. An MP4
  stream has its sample table anyway. Timestamps stay on the source's
  timeline and `start_time_us` holds the source's start time, which the
  conversion subtracts.
  Matroska writing makes two passes over the packets: one records cluster
  offsets and cue metadata, then one encodes and writes each cluster. The
  encoded track is never retained whole alongside its input packets.
- **Demuxed** (`method = ffmpeg`), for a file the index can't read: the
  demux that serves the request also copies the track, unconverted
  (`-c:s copy`, Matroska, or MP4 for `mov_text`), into a temporary file.
  `-output_ts_offset` adds the start time the demux took off back, so the
  copy is on the source's timeline too and a muxer has no negative timestamp
  to shift. An MP4 copy is written with `+faststart`: it is converted from a
  pipe, where FFmpeg can't seek back to a moov written after the samples and
  converts nothing past the first few dozen kilobytes. FFmpeg writes Cues for every subtitle packet of a file it can
  seek in. A demux whose copy fails runs again without it, so the copy never
  costs a viewer the track.

  FFmpeg exits 0 when a source read fails partway, and only its
  `Error during demuxing` line says so. That counts as a failed read when the
  reason is on Silo's read-error list (such as `Input/output error` and
  `Stale file handle`), or is `Invalid data found when processing input` after a
  failed seek inside an MP4. Then nothing written is cached or kept, and it
  doesn't run again for the same request. Other reasons mean the content stopped
  FFmpeg: every run stops there, so Silo serves and caches the extract without
  keeping a copy. Bounded windows log the error and end normally, since FFmpeg
  reads past them and they are never cached or kept.

  The copy output flushes packets and has a 128 MiB `-fs` cutoff; the converted
  response continues to completion. FFmpeg may flush buffered output or a
  trailer beyond that cutoff. Copies at or above it are discarded, so an
  output stopped early is never recorded as a complete track. `KeepDemuxed`
  refuses such files before indexing them, then hashes the copy where it is
  and renames it into the local copies, so it is written once. It refuses a
  copy whose size changed after its check, and a copy on another file system
  is copied with the same bound. A copy fetched from storage reads no more
  than the row's recorded size.

The row records the source version read (`source_size`, `source_mtime_ns`),
the codec and `container_track_id`, the key, SHA-256, size and packet count,
`completeness` (`complete` when the cues matched NUMBER_OF_FRAMES or FFmpeg
demuxed the file, else `unknown`), and `has_override_tags` for plain-text
tracks (`embeddedsub.HasOverrideTags`; NULL for ASS and PGS).

**Invalidation.** A reader compares the row with a stat of the source and
treats any other size or modification time, container track ID or codec as no
row; the next whole read replaces it. A row kept without a container track ID,
from before the scanner recorded one, still matches when everything else does.
A catalog update that changes `media_files.file_size` or `file_modified_at`
deletes the file's rows. Override-tag facts also require the row's size to
match the catalog's.

**Garbage.** Database triggers queue a stream's key in `blob_gc_queue` a day
out when its row is replaced, invalidated or deleted, including by the cascade
from a deleted media file. `keptsub.StreamBlobNamespace` lets the collector
delete a key no row names; `keptsub.FileBlobNamespace` lets the orphan sweep
queue a deleted file's prefix. A row whose object is missing, as after a
storage transition that left objects behind, is deleted and the track read
again.

A conversion of a kept track, which holds packets, that yields no cue is a
failure however FFmpeg exited: the request demuxes the source instead, and
the empty result is neither served nor cached.

Stream opens use the conversion's context, including a direct read from
storage when mirror admission is full. Canceling conversion closes its
opened reader; when FFmpeg exits, the input context is canceled before the
feeder is joined. An output-write failure can therefore stop storage I/O
without waiting for the parent request to end.

**Local copies.** A node copies a kept stream it reads to
`<transcode dir>/subtitle-cache/kept/<sha256>.<ext>` and serves from there; a
fetched copy must match its hash. Copies never go stale, since the name is the
content. A copy's file is never touched after it is written, so the index
cache, keyed by path, size and modification time, keeps its index; recency is
kept in memory, and copies are held to 1 GiB, least recently used first. A
copy stays pinned during persistence, window reads, and opening a stream;
if pinned copies leave the directory over budget, eviction resumes when a
caller releases its last pin. Releases under budget do not scan the directory.
A node without a transcode directory keeps no tracks.

**Storing.** A read writes the kept stream to a local copy, not to memory,
and the object is streamed from it. The key goes into `blob_gc_queue`, due a
day later, before the object is stored: if the row then fails to land, the
collector deletes the object, and if it lands, the collector finds the key
live and only dequeues it. A row that already names the key has its object,
so reading an unchanged track again writes only the row.

**Budget.** Before a read and again before storing, a keep checks that the
track has room (see Bounds): the file's other kept tracks and this one may not
hold more than the file's own bytes, since its tracks are parts of it and
more means packets the file points at more than once; and the store's text or
PGS tracks may not pass their total, kept apart so PGS tracks can't crowd out
text ones. A track without room isn't kept and is demuxed when requested;
nothing is evicted. The checks take no locks, so they are approximate: a
node counts the store's totals about once a minute and adds what it keeps
itself, so keeps running at once on several nodes, or of one file's tracks,
can pass a limit by those keeps, each one track's size at most. Objects leave
storage only through the collector, which rechecks that no row names them
while holding the key's queue entry; a keep queues its key before storing
the object, so a key kept again is never deleted under its new row.

**One read at a time.** Concurrent calls for a track on a node share one
read. A prefetch starts its read at background priority and stops it when
its callers go; a request that joins it raises its I/O priority and
concurrency (`embeddedsub.Priority`). A request's read that has started,
holding one of the node's read slots, finishes and keeps the track even
after every caller has gone, so a client that gave up and retries finds the
track kept or still being read; a read still waiting for a slot, or for
another node's claim, stops when its last caller goes or stops waiting. Up to
four whole reads run on a node at once, each holding at most 128 MiB of
packets, 16 MiB for a text track; a larger track is demuxed. Admission is bounded too (see Bounds): a
request past it is answered `503` with `Retry-After: 5` instead of starting a
read or a demux, and a prefetch skips the track. Across nodes, a reader holds a claim in
`embedded_subtitle_track_claims` with a lease longer than its read and keep
can last, and releases it after. A request that finds another node's claim
polls for that node's row, or the claim coming free, for up to three
minutes, then reads anyway; a prefetch skips the track. The claim only saves work: there
is no fence, since a read that outlives its lease keeps an equally valid
track, and two writers of a track write the same key or replace each other's
row.

**Timing.** Waiting on another node and the read itself are each bounded to
three minutes, and storing to one. A request waits on the read for at most
90 seconds, well inside the response's write stall window, which runs until
the first byte; it then demuxes the source, which streams its first cues at
once, while the read goes on and keeps the track. Every demux of the source
for a request takes one of the process's source demux slots first, or is
refused busy (see Bounds).

A whole read gives way sooner where its reads average over 500 ms with 16 in
flight (`ErrSlowReads`), as on a mount of remote storage that fetches a large
chunk for each small read: reading every cue there takes minutes and starves
any playback stream reading the same file. So does a sidecar window open to
the end that `keptsub.Store.Window` reads from the source when its kept
track's copy fails. A sidecar request then demuxes, which keeps the track.
Jellycompat and translation demux without keeping it, and a prefetch skips
the track, so on such storage only sidecar requests keep tracks. A track
only the index can read has no demux to give way to, and is read as before.

**The first byte.** Players give up on a silent response sooner than the
server does: Android's player client reads with a 30-second timeout, and
Apple's player gives up after about a minute. Every WebVTT output starts
with `WEBVTT\n`, so while a WebVTT response's output is late, those seven
bytes go ahead one at a time, the first after five seconds and the rest
twelve seconds apart, and are dropped from the output when it comes, which
must start with them. Once the header is sent, blank lines continue at the
same interval until output past the header arrives, including during a slow
fallback demux, whose FFmpeg writes the header long before its first cue.
Those extra empty WebVTT blocks preserve the cues. A failure after the
first of them aborts the response instead of answering 500. ASS and SUP
output have no constant prefix (an ASS header is the track's own, and a SUP
stream starts with a timestamp), so their first byte waits on the read, as
does a SubRip or ASS answer that jellycompat or translation builds whole
before writing it; a client that times out leaves the read running (unless
it gave way to slow reads), and its retry finds the track kept or joins the
read.

## Serving

`playback.SubtitleCache.ServeExtract` serves an embedded track that a request
names (`StreamExtractOpts.Embedded`), in order:

1. a whole track converted earlier, from the node's subtitle cache;
2. a fill that converts the kept track, and commits the result to the cache;
3. a fill that reads the track whole through the index, keeps it, converts
   it, and commits;
4. a fill that demuxes the source as before, copying the track to keep.

A conversion is held until it completes (or passes 16 MiB), so one that fails
before anything reaches the response falls back to the demux. Windows
(`position`/`duration`, and PGS `windowed=1`) come from the kept track, else
from `ReadPackets` for just the window, else from FFmpeg's seek through the
source as before. A window open to the end (a position without a duration)
covers most of the track, so it is read whole and kept first, as a
whole-track request would; a PGS one is answered from the node's cached
`.sup` first, when there is one. A PGS window answered from the source warms
the cached `.sup` in the background, as a demuxed one did, which keeps the
track too. FFmpeg still runs over the source for a window of a file
without usable cues and without a kept track, and for a window that can't
be read in time.

A window with a duration waits at most 10 seconds for the kept track or the
index, then is demuxed instead. Players give up on a silent window
(the web player after 30 seconds), and on storage where each random read
costs about a second, such as a FUSE mount of remote storage, reading one
window through the index takes minutes. A PGS window that gave up this way
warms the cached `.sup` with a demux, not a whole read through the index:
that read would be slower still, and its random reads would starve the
playback stream reading the same file. A track only the index can read waits
for its window, and on-demand HLS rendition windows (above) have no such
bound.

The native route, offline downloads' embedded sidecars and AI translation
share the API's cache; jellycompat's cache uses the same store, for track
requests and for the warm at PlaybackInfo, which demuxes only the tracks the
index can't read. The standalone proxy has neither database nor blob storage
and demuxes as before.

## Facts and prefetch

`keptsub.Store.SubtitleTrackFacts` answers planning's
`SubtitleTrackFactsV3` from the kept rows: the first `OverrideTags` question
of a plan reads the file's rows in one query, and a plan whose client declares
no limitation makes none. A track without a row, or with a row for another
version of the file, is unknown.

`keptsub.Prefetcher` runs at a v3 start: for a client that declares
`literal_override_tags`, the playing file's plain-text tracks; and the next
available episode's text tracks in the language of the subtitle the plan
selected (`EpisodeRepository.ListAdjacentInSeries`). It reads through the
index only, never demuxes, at idle I/O priority with four reads in flight,
two jobs server-wide and at most eight tracks a job, skips a track another
node is reading, remembers for an hour a track it couldn't read, and cancels
a session's job when the session ends.

