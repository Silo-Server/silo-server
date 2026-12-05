# Direct Stream Resumption

Protocol v3 advertises `direct_stream_resume_v1` for playback plans whose
delivery is `original_http`. The capability formalizes resumption of the
original file by issuing sequential authorized HTTP requests. It does not
change authentication, authorization, or playback-session ownership.

Original-file responses follow the HTTP byte-range contract:

- `Accept-Ranges: bytes` advertises byte addressing.
- A satisfiable `Range` request returns `206 Partial Content` with the selected
  interval in `Content-Range`.
- Open-ended and suffix byte ranges are supported.
- A range starting at or past end of file, or another invalid range, returns
  `416 Requested Range Not Satisfiable` with `Content-Range: bytes */<size>`.
- `HEAD` returns the same representation headers as `GET` without a body.

On every platform, each response that carries a representation has a
strong-form, opaque `ETag` when the sampled bytes can be read: a SHA-256 over
the file's size, its modification time to the microsecond, and its first and
last 64 KiB (the whole file when it is under 128 KiB). The tag holds no device, inode, or change time, so it
survives inode churn on a FUSE mount, `chmod`, a hardlink removal, and a switch
between API servers. The exception is an upgrade from a build that sends the
older `dsr1` tag: every tag changes once, so a resume that carries a `dsr1` tag
gets `200 OK`, on a single server as well as across old and new servers during
a rolling upgrade. Status-specific header rules
stay as they are: for example, `http.ServeContent` strips the tag from a `416`.

The server samples the file only on a cache miss. A process-wide cache of 4,096
entries, least recently used evicted, maps the path, the platform's filesystem
revision, and the size and modification time to the tag. A miss happens on the
first request for a file in a process, after a change of the local stat or the
path, after an eviction or a restart, and on every request where the platform
gives no usable local revision. The local stat decides only when to read again;
the bytes, size, and modification time decide whether the tag changes. A failed
read of the sampled bytes logs a warning without the media path, caches nothing,
and serves the file without an `ETag`, so each later request samples again.
With no tag, `http.ServeContent` answers an `If-Range` that carries an entity
tag with the full `200 OK`, fails an `If-Match` entity tag with `412`, and never
matches an `If-None-Match` entity tag. Date-form `If-Range` and the `*` wildcard
keep their standard handling.

Two origins comparing fresh samples send the same tag only when both see the
same size, modification time to the microsecond, and sampled bytes. API servers
agree under the operator requirement in
[transcode-nodes.md](transcode-nodes.md), while a node or proxy mount that
dates files differently sends another tag, and a resume that switches to it
gets `200 OK`. A warm cache entry can also differ from a fresh sample after a
write the stat hides.

The tag does not prove byte equality. Two changes keep the old tag:

- A same-size edit that keeps or restores the modification time and leaves both
  sampled ends unchanged.
- An edit at a sampled end that the local stat does not show, until the next
  stat change, restart, or eviction. A network mount whose attribute cache
  hides the write does this, and so does a same-size rewrite on a local disk
  that restores the modification time inside one tick of the coarse change-time
  clock.

For either, a stale matching `If-Range` gets `206` with the requested range of
the current file, which a client may append to bytes it received from the
previous version; `If-Match` passes (`206`); `If-None-Match` answers `304`.

The tag leaves out the inode, device, and change time, because they differ
between hosts and change without the bytes changing. It leaves out a hash of the
whole file, because that makes each request cost the file's size. It leaves out
a stored version or digest, which would be exact but needs the server to record
one for each file.

A client resuming a transfer sends both `Range` and `If-Range` with the
validator. When it still matches, the server returns the requested `206`
response. When the entity changed in a way the tag detects, the server ignores
the range and returns the entire current entity as `200 OK`, preventing bytes
from different revisions from being combined. `If-None-Match` uses the same
validator for ordinary conditional requests.

For a bounded chunk read, a client can instead send `Range` and `If-Match`.
When the validator matches, the server returns the requested `206` interval.
When it does not match, the server returns `412 Precondition Failed` without a
body. This contract avoids materializing a full entity when a bounded read's
validator is stale. It does not change `If-Range`: an `If-Range` mismatch still
ignores the range and returns the full current entity as `200 OK`, as required
by the HTTP range contract.

Direct-stream completion logs record whether `If-Match` and `If-Range` were
present, a bounded conditional-result value, and short SHA-256 fingerprints for
the emitted and requested validators. The raw validators and media path are not
logged. The fingerprints are only correlation aids and are not protocol
validators.

Playback sessions already treat each transport request independently.
Sequential ranged requests refresh transport activity, and cleanup never
expires a session while one of those transport requests is active. A late
request within the paused-session grace remains valid under the same rules as
the initial request.

The capability does not apply to progressive remux delivery
`server_remux_progressive`, which is not byte-resumable. It applies only to
`original_http`; remux and transcode transports retain their existing
contracts.
