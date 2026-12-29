# Downloaded subtitle storage

Subtitle objects live in the assets blob store (`internal/blobstore`), so either
a local filesystem root or the public S3 bucket backs them; see
[blob-storage.md](blob-storage.md). Subtitles own the `subtitles/` key prefix,
which is what separates them from artwork when a local backend puts both in one
root. Bytes always flow through the server — a client never receives a signed
storage URL for a subtitle — so the backend is invisible across the API and to
compatibility clients. The `downloaded_subtitles.s3_key` column keeps its name
and holds a backend-neutral object key.

Downloaded subtitle content has separate logical and physical identities. The
logical identity is the media file, provider, language, format, and full SHA-256
of the bytes. PostgreSQL enforces uniqueness for rows with a known digest. Every
new publication uses a fresh UUID object key; keys never move when metadata
changes and are never reused by later publications of the same content.

Concurrent publishers may upload separate candidate objects. Only one row wins
the content identity constraint. A confirmed losing insert may delete its own
unpublished candidate. An uncertain insert error must retain its object: the
transaction may have committed before its reply was lost. Retrying identical
content can recover the committed row through the full content identity.

Legacy rows have no full digest. Their old object keys contain only 32 bits of a
hash, which cannot establish content identity. A candidate legacy duplicate is
read and its full content hash compared before reuse. Language edits obtain a
missing full digest from the stored bytes. Migration does not fabricate digests
or rewrite existing objects.

Metadata updates merge only supplied fields in one SQL update. An optional
expected revision is compared in that same statement. A database trigger
increments the revision for every update, including direct SQL
writers, so an intervening change invalidates a captured guard. Language changes
can conflict with an existing full content identity; a conflict leaves both rows
and objects intact.

A stored subtitle may carry a timing correction (`timing_offset_ms`,
`timing_scale`) set by [subtitle sync](subtitle-sync.md) or a manual
adjustment. It lives on the row, never in the bytes: client delivery paths
apply it when they serve the subtitle, while the administrator download,
content identity, and deduplication use the stored bytes. Changing it bumps
the revision like any other metadata update. Replacing the media file resets
it (see [subtitle sync](subtitle-sync.md#jobs)). Subtitle files next to the
media (sidecars) are never stored here; their corrections live in
`external_subtitle_timings` (see [subtitle sync](subtitle-sync.md#sidecar-subtitles)).

Embedded tracks the server has read whole are kept under `subtitles/embedded/`
in a private store, the operational one when there is one (see
[blob storage](blob-storage.md)), with rows in `embedded_subtitle_tracks`. They are a cache
of the media file, not subtitles in their own right: their keys hold a content
hash, a changed or deleted file retires them, a store-wide budget stops more
being kept, and the blob collector deletes their objects. See
[embedded-subtitle-index.md](embedded-subtitle-index.md#kept-tracks).

Deletion removes the row before attempting object cleanup. A delayed cleanup
cannot remove a new publication because its object key differs. Successful
deletion means metadata is absent, not that physical cleanup is durable. Failed
cleanup and uncertain publication can leave orphan objects; they are logged,
but there is no durable orphan reconciliation job. A client must not infer a
physical erasure guarantee or durable operation replay from these methods.

All subtitle writers must use the immutable object implementation before relying
on these publication guarantees. The revision trigger invalidates guards for
older writers, but cannot make an older binary's object moves or shared-key
cleanup safe.

AI job cancellation attempts the guarded terminal job-state transition before
canceling a local worker context. A database error is returned even when local
work can be asked to stop. Already-terminal rows remain unchanged. A successful
cancel request can race with successful completion; callers must read the job
state to distinguish those outcomes.

AI output uploads to a private candidate object before opening a publication
transaction. The transaction locks the active job row, checks the exact media
file and requesting account, and publishes or reuses subtitle metadata. Final
output and job completion commit together. Cancellation and stale-job recovery
compete for that same row lock. If a terminal transition wins, the candidate
cannot become published metadata. If final publication wins, a later guarded
cancel leaves the completed job unchanged. Intermediate transcripts also pass
the active-job fence; transcripts committed before later cancellation remain
available. Reused tracks are locked against deletion or metadata edits until
the publication transaction completes. Legacy reuse requires full byte-hash
verification and a transactional recheck of the immutable key and identity.

Confirmed refusal or duplicate reuse cleans only the unpublished candidate.
An uncertain transaction reply retains the candidate because publication may
have committed. Ready/completed notifications require a confirmed publication
result. When publication fails because the job is inactive or the commit
outcome is uncertain, the worker leaves the row unchanged. For a live track
it checks the stored status. Only a confirmed cancellation triggers the
existing `subtitle_translation_failed` event so the player can restore its
previous selection. A lost commit reply alone cannot establish failure.
Notifications remain best effort. There is no durable request replay receipt
or orphan cleanup guarantee.

Subtitle heartbeats signal confirmed terminal or missing rows to the shared
runner without updating terminal timestamps. The runner stops local contexts
only for that explicit signal; transient database failures retain previous
behavior. The existing 30-second heartbeat interval, provider cooperation, and
already-streamed transient cues limit how quickly work stops. The database
publication fence does not depend on prompt provider cancellation and does not
undo provider compute or previously committed output. All AI workers must use
this fenced publication path before relying on these guarantees; an older
worker can still bypass it.
