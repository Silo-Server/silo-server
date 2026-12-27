# startbench: how long live channels take to start

`cmd/tvstartbench` times live TV channel starts on a running server, from the
session-start request to the first displayable picture. It covers 16 stream
formats sent by tuners and playlist sources: MPEG-2, H.264, and HEVC; SD to 4K;
interlaced; HDR10 and HLG; with AAC, LATM, AC-3, E-AC-3, and MP2 audio.

The benchmark acts as both source and player. It streams pre-generated clips at
live playback speed and loads playlists the way hls.js does, so no real channel
is needed.

A player cannot show anything before the source sends a complete keyframe.
Results therefore report two numbers: total wait time, and **Server adds**, the
time elapsed after the source's first complete keyframe. Only **Server adds** is
under the server's control.

Run it only against a disposable development server on a network nobody else
uses during a run: it enables live TV, creates sources named `bench …` with
`allow_private` on (allowing private addresses), and leaves them behind. Over
`http://`, the administrator's password and token cross the network unencrypted
(use `https://` for `-server` if others can listen). Anyone who can reach
`-advertise` can also open its streams; doing so or editing a `bench …` source
during a run can spoil the measurements.

## Run it

Run these commands from the repository root.

```sh
# Once: generate the clips (about 2 GB) into a directory (created if missing).
# Requires FFmpeg with libx264 and libx265.
go run ./cmd/tvstartbench clips -dir /tmp/clips

# Time the starts. The server must be able to reach -advertise and refuses loopback addresses.
# -out must be a new file; existing files are never overwritten.
SILO_ADMIN_USER=… SILO_ADMIN_PASSWORD=… go run ./cmd/tvstartbench run \
  -clips /tmp/clips -advertise http://192.168.1.50:5130 \
  -server http://192.168.1.60:8080 -out before.jsonl

# Print one run's summary table again, or compare two builds.
go run ./cmd/tvstartbench report before.jsonl
go run ./cmd/tvstartbench compare before.jsonl after.jsonl
```

Conversions use all available CPU. To compare two builds, run them one after the
other on the same quiet host.

## Read the results

Timing columns report the median across starts that showed a picture (or across
timed starts for **Source's first picture** and **Server adds**). **Worst** is
the slowest start, and **Stalls** sums stall count and total stalled time across
starts that showed a picture. As in the web app, a stall under 250 ms does not
count.

- **Player** is what the player declared (`takes H.264` or `takes HEVC`), and
  **Output** is the video codec the server reported delivering.
- **Failed** shows starts that never displayed a picture (`failed/total`),
  including any start whose first piece of video does not begin with a keyframe
  or whose first segment the server failed to deliver (even if a web player
  would skip ahead to the next one). A trailing `2 later` counts starts that
  showed a picture and later failed or skipped an undelivered segment; those
  starts still count in the row's timings and stalls.
- `-` means no value is available. **Server adds** requires the source's own
  keyframe timestamp, which is missing when the benchmark's source did not send
  the keyframe for that start (for example, if the server or a proxy already
  held the channel open). `(3 of 5)` means only three of the five starts that
  showed a picture had a source timestamp.
- `compare` leaves **Times faster** and **Times less** as `-` unless every start
  on both sides showed a picture and had a source timestamp. Both also stay `-`
  if the two runs did not connect at the same keyframe offsets the same number
  of times, so run both builds with the same `-rounds`. Rows with missing
  timestamps or mismatched offsets, and channels present in only one file, are
  listed below the table.

## What to vary

| Flag | Default | Use |
| --- | --- | --- |
| `-formats` | all | Subset of streams by name, such as `h264-1080p30-aac,mpeg2-1080i-ac3`. |
| `-deliveries` | all | How the source streams: `live` (tuner-like, nothing buffered before connect), `ahead2` and `ahead10` (2 or 10 seconds buffered at once, then live), `slow` (responds after 2 seconds), `hls2` and `hls6` (HLS with 2- or 6-second segments, cut on keyframes, so a clip with 8-second keyframes gets 8-second segments in both). |
| `-via` | `playlist,tuner` | Use the benchmark's built-in sources, or route through a proxy such as `dispatcharr=http://proxy:9191/output/m3u` or `proxy=tuner:http://proxy:9191/hdhr`. See [Test a proxy](#test-a-proxy). |
| `-parts` | `auto` | `auto` checks the server's capabilities and declares `quick_start` if supported. Pass `yes` or `no` to force it on or off. |
| `-zap` | off | One player switches from channel to channel, one lane at a time, with a one-connection limit on playlist sources and one tuner on the built-in tuner. Requires at least two channels per source. The run adds unlisted starts to tune another channel first; if the previous start failed (listed or not) or the server ended its session, the next start has no channel to switch from and is recorded as failed for that reason. |
| `-rounds` | 5 | Starts per channel. The first five rounds connect at five evenly spaced offsets between two keyframes; further rounds repeat them. |
| `-watch` | 8s | How long to watch each started channel for stalls, up to 40s (before the 90s clips end). |
| `-lanes` | 4 | Channels started in parallel (ignored when `-zap` is set; a proxy given with `-via` is one source, so its channels still start one at a time). |
| `-cold` | 13s | How long a channel and its source stay idle between starts (at least 13s; the server keeps an unwatched channel open for 12s, and waits 0.3s after closing one before opening another channel on the same playlist source). The run stops with an error if the server does not confirm that a session ended or never answers a start request, since its channel could still be open and the next start would not be cold. With `-zap`, at most 30s because the server ends a session after 45s with no requests. |

HEVC channels run twice: once as an HEVC-capable player and once as a player
that needs H.264. Pass `-convert=false` to skip the H.264 run.

The built-in tuner serves only `live` channels. Because each source handles one
start at a time and rests for `-cold` afterward, the benchmark creates
`2 × lanes + 1` sources (each with its own address) for each built-in kind
(`playlist` and `tuner`) to keep the lanes busy. Total sources across `-via`
cannot exceed the server's limit of 20, which allows up to 4 lanes with both
built-in kinds or 9 with one of them. A proxy given with `-via` is a single
source, so its channels always start one at a time.

An existing source on the server is reused only if its name, kind (`playlist` or
`tuner`), address, and stream limit all match (tuner limits are not compared
because the server reads them from the device). If a source with the same name
has a different address, kind, or stream limit, or another source already uses
that address, the run stops and names the source to remove. It also stops if the
server holds a source refresh because most of its earlier channels would
disappear (for example, after a previous run with many more channels). Because
this affects every playlist source from the earlier run, remove them all or use a
fresh server.

## Test a proxy

1. Run `tvstartbench serve` with the same `-clips`, `-advertise`, `-formats`,
   `-deliveries`, and `-listen` flags you will use for `run`. Add one of the two
   addresses it prints, the playlist or the tuner, to the proxy. If you use the
   tuner address, pass `-deliveries live` to both `serve` and `run`: the
   built-in tuner lists only `live` channels, while a proxied `-via` entry
   expects every delivery in `-deliveries`.
2. Stop `serve`. `run` serves the clips at that address itself and only records
   source timestamps for connections made to it.
3. Wait until the proxy closes its connections to the channels, then start
   `run`. A channel the proxy still holds open starts without a source
   timestamp, or with a wrong one if it is HLS.
