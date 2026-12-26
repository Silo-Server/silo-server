# tv-tuner-fixture

A stand-in for the live sources a development server reads: a network tuner, and a
playlist source with its guide file, both served by one process on one address. Every
channel is a synthetic test pattern made on demand with FFmpeg: the channel's number and a
running clock burned in, over a tone of the channel's own pitch. Nothing it serves is a
real channel, title or address.

The code is `internal/livetv/tunerfixture`; its tests drive the server's own tuner and
playlist adapters against it.

## Run it

Commands assume the repository root is the cwd. FFmpeg must be on `PATH` or given with
`-ffmpeg`; without it the fixture stops at once and says so.

```sh
go run ./cmd/tv-tuner-fixture -listen 192.168.1.50:5004 -channels 12 -tuners 2
```

`-listen` has no default: choose the one interface the server reaches. The control routes
under `/fixture/` change faults and cut streams for anyone who can reach the listener, with
no sign-in, and every playlist stream starts an encoder, so do not listen on every interface
of a host on a shared network. Bind the host's address on the network the server is on, a
container bridge address, or `0.0.0.0` only inside an isolated container network.

The server refuses loopback addresses for every source, whatever its settings, so the
fixture must listen on an address the server reaches that is not `127.0.0.1` or `::1`. A
server in a container reaches a fixture on the host at the host's address on the container
network (the bridge gateway), never at `localhost`.

On a signal the fixture stops taking connections, ends every stream, and exits once every
FFmpeg it started has exited.

## Flags

| Flag | Default | What it does |
| --- | --- | --- |
| `-listen` | required | Address to serve on; see above for which. |
| `-channels` | `8` | How many channels to list. 600 and more work: an untuned channel costs nothing. |
| `-tuners` | `2` | Tuner streams that may run at once, 1 to 255; one past it is answered `503`, as a device answers. The device reports this count, and the server takes it as the source's stream limit at each refresh. There is no "no limit": a device that reported none would leave the server at its own default of 1 without saying so. To test a high limit, give a high count. |
| `-playlist-encoders` | `4` | Channels that playlist readers may keep running at once. Another reader of a running channel shares its encoder; a playlist stream of one more channel is answered `503`, which the server treats as a source to retry. Tuner streams are held to `-tuners` instead. |
| `-profiles` | `h264,mpeg2` | Profiles given to the channels in turn (channel 1 the first, 2 the second, and so on). `h264` is 720p progressive H.264 with AAC, the packager's copy path. `mpeg2` is 1080i MPEG-2 with AC-3, top field first, the transcode path. `file` loops `-loop-file`. `h264i` is 1080i H.264 with AAC (transcoded for its interlacing), `h264ac3` 720p H.264 with AC-3 (video copied, audio re-encoded), and `opengop` 720p H.264 whose keyframes after the first are recovery points (copied, found unsafe, then transcoded). `aac24k` is 720p H.264 with AAC-LC at 24 kHz, the rate HE-AAC's core uses, so its audio is re-encoded. `hevc` is 720p50 HEVC with AAC, and `hevchdr` the same in HDR10 with E-AC-3 and open groups of pictures: each is copied for a player that declares HEVC (and `hdr10`), and converted for others. They need an FFmpeg with libx265. `loopclip` sends a clip of a few seconds again and again, as a provider's placeholder does, `loopclipflagged` the same with each seam flagged and no clock, and `loopcliplong` a ten-second clip. |
| `-loop-file` | | A transport stream file the `file` profile loops as it is, for what the test pattern cannot make, such as captions. |
| `-ffmpeg` | `ffmpeg` | FFmpeg binary. Without the drawtext filter the channels carry no number or clock, and the fixture says so. |
| `-device-id` | `1F1C0001` | The tuner's device id, eight hexadecimal digits. |
| `-drm` | `1` | Copy-protected channels added to the end of the tuner lineup. The server keeps them and marks them unplayable; tuning one answers `403`. |
| `-account`, `-password` | `fixture-account`, `fixture-secret` | The credentials in the playlist's stream addresses. Changing them changes no channel's key. |
| `-guide-hours` | `12` | Hours of guide ahead of now; the guide starts two hours back, in half-hour programs. |
| `-discovery` | off | Answer tuner discovery on UDP port 65001. The server then reads the device's documents on port 80 of the address the answer came from, so use it with `-listen <address>:80`. |
| `-fault` | | A channel's fault, repeatable: `<channel>=<kind>:<value>[,…]`. Kinds: `slow:<duration>` holds the answer back, `status:<code>` answers that status and no stream (400 to 599, or a tuner's own error `805`, `806`, `807` or `811`, answered as `503` with that error in `X-HDHomeRun-Error`), `drop:<duration>` cuts the connection that long into each stream, `stall:<duration>` stops sending that long in with the connection left open. Example: `-fault 3=drop:30s -fault 4=slow:5s,stall:20s`. |

A channel's encoder starts with its first reader and stops when the last leaves; every
reader of a channel, tuner or playlist, shares it. A reader that falls several seconds
behind is cut. A `HEAD` of a stream answers its headers and starts nothing. Faults combine:
a stream with both `stall` and `drop` stops sending at the stall and is cut at the drop.

## What it serves

| Path | What |
| --- | --- |
| `/discover.json`, `/lineup.json`, `/lineup_status.json` | The tuner's documents. The lineup numbers channel *n* `n.1`. |
| `/auto/v<n>.1` | Channel *n* on a tuner, counted against `-tuners`. |
| `/playlist` | The playlist. |
| `/guide` | The guide file for the playlist's guide ids. |
| `/logo/<n>.png`, `/icon/<n>.png` | Channel *n*'s logo, a square of its own colour, and its icon in the guide file. |
| `/large/playlist`, `/large/guide` | With `-large-channels N`: a playlist of *N* channels in about 130 groups and a guide file of `-large-guide-channels` stations and about `-large-programs` programs, shaped like a big provider's (event feeds first, guide ids shared, missing, in another case or with spaces around them, names only one station has, keys that differ only in case, streams listed twice). Its streams are on a host that does not exist: it is for reading, refreshing and matching at size. `-large-changed` and `-large-gone` make it a later read of the same source, in tenths renamed and left out. |
| `/fixture/state` | Tuners in use, tunes, refusals, the channels whose encoder runs. |
| `POST /fixture/fault?channel=<n>&fault=<spec>` | Set a channel's fault while running; an empty `fault` clears it. It applies from the next tune. |
| `POST /fixture/drop?channel=<n>` | Cut every stream of channel *n* now. |

Every address in the documents is built from the `Host` the client used, so the documents
point back at whatever address the server reached the fixture on.

The playlist is shaped like a provider's. It lists every channel once, in groups by
profile. Channels 2 and 3 share a guide id, as 12 and 13 do and so on, the way an HD and an
SD feed of one station do. Every seventh channel has no guide id, and every fifth has no
name attribute, so its title is its name. The stream addresses use six shapes in turn:
the stream in the query string, in a host-and-port path segment, in a numbered directory
before a fixed file name, in a directory before a fixed word, in the file name after the
account and password, and in the query with no directory. Three more entries follow,
which the server must leave out: channel 1 listed again (`duplicate`), an address with a
user name and password before the host (`unsupported_scheme`), and a manifest
(`not_a_transport_stream`). The guide file has a channel for each guide id and two that
no entry names, with half-hour programs of invented titles.

## Recipe: a tuner source

With the fixture on a host address the server reaches, `$FX` (for example
`http://192.168.1.50:5004`):

```sh
curl -sS -X POST "$SILO/api/v2/admin/tv/sources" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d "{\"kind\":\"tuner\",\"name\":\"Fixture tuner\",\"enabled\":true,\"tuner\":{\"base_url\":\"$FX\"}}"
```

Then refresh the source (`POST /api/v2/admin/tv/sources/{id}/refresh`, or Refresh on its
page in Live sources), and turn channels on from its channel list. A tuner source needs no
address switch: the server always lets a tuner be on a private network, and holds it to
that one device.

To find it with discovery instead, run the fixture with `-discovery -listen <address>:80` on
the server's network segment (on a container network, a container beside the server), and
use Discover on the Live sources page or `POST /api/v2/admin/tv/sources/tuner/discover`.

## Recipe: a playlist source and a guide source

```sh
curl -sS -X POST "$SILO/api/v2/admin/tv/sources" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d "{\"kind\":\"playlist\",\"name\":\"Fixture playlist\",\"enabled\":true,\"stream_limit\":2,
       \"playlist\":{\"url\":\"$FX/playlist\",\"allow_private\":true}}"
curl -sS -X POST "$SILO/api/v2/admin/tv/guide-sources" -H "Authorization: Bearer $TOKEN" \
  -H 'Content-Type: application/json' \
  -d "{\"name\":\"Fixture guide\",\"enabled\":true,\"url\":\"$FX/guide\",\"allow_private\":true}"
```

A fixture on a private address needs `allow_private` on both: a playlist source and a guide
source reach public addresses only without it. It admits every private address the server
can reach, so turn it on only for a development server. Refresh both, then the source's
channels match the guide channels by guide id, and those with a guide id get guide rows.
