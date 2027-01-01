# Subtitle API

## Provider administration inspection

GET `/api/v2/admin/subtitle-providers` returns `providers[]` with provider name,
enabled state, credential-presence flags and an optional `updated_at` UTC instant.
Built-in providers without saved settings remain visible; their update time is
omitted. Credentials never appear in this response.

POST `/api/v2/admin/subtitle-providers/{provider}/test` accepts a JSON draft with
optional `enabled`, `api_key`, `username` and `password`. Blank credentials retain
stored values for the test. It performs one search with a 15-second deadline and
returns `success` plus a safe `error` on failure. The draft is not persisted.
Send this command once; a lost response does not authorize automatic retries or
authentication replay because the provider may already have processed the search.

Both operations require the acting administrator. The POST test is declared
demo-restricted, but demo mode refuses only non-admin accounts, so it never
blocks an administrator.
The web settings use these typed inspection operations and save
through the guarded `PUT` described under
[Guarded provider configuration transport](#guarded-provider-configuration-transport);
a save applies only on the server that handled it. No native provider-administration
consumer or Jellyfin counterpart is changed by these inspection operations.

## Profile header on media-file operations

`X-Profile-Id` is optional on the subtitle operations, with one narrowing. The operations that act on one media file or stored
subtitle (stored-track listing, search, download, upload, AI job creation,
reads and cancellation, sync and timing, and the stored-subtitle metadata read
and delete) refuse a request without the header when any profile on the account
is PIN-protected or access-restricted. The refusal is `422 validation_failed`
with an error at `header.x-profile-id`, as on profile-required operations. An
empty header counts as absent; API keys are exempt. The capability probes, the
account quota and language detection keep account scope.

## Subtitle AI state

GET `/api/v2/subtitles/ai/jobs?media_file_id=<string ID>` returns `jobs[]` for up to
50 recent jobs on an accessible media file, a bounded recent-activity view. GET `/api/v2/subtitles/ai/jobs/{job_id}` returns `job` after
checking access to that job's media file. Job, media-file and result-subtitle IDs
are strings; `result_subtitle_id` is null until a result exists. Track indices
remain numbers. Creation and update times are UTC instants with millisecond
precision. A failed job's `error_message` is a viewer-facing reason that names
the cause: the provider is unreachable, unavailable, timed out, rejected the
credentials or the request, is rate limiting, needs billing, does not know the
model, refused oversized audio or subtitle text, or returned unusable output; the
connected ChatGPT account can't share its plan usage; or the audio has no speech,
the file has no audio, the source track is not text, has no lines, has too much
text, or is no longer available. Only provider requests are classified this way; storage,
database and ffmpeg failures report a generic server reason. Provider responses
and file details stay in the server log. Jobs that failed before reasons were
classified report a generic reason or the billing notice. The live
`subtitle_translation_failed` event carries the same reason. Players show it as-is.

GET `/api/v2/subtitles/ai/quota` returns `limited`, `limit`, `used`, `remaining` and
`period`. The budget belongs to the account. An admin account acting through a
non-primary household profile still has a budget; profile lookup failures do not
grant an exemption. The shared legacy policy also exempts an admin acting without
a profile, or when no profile store is configured. The web translation modal reads
this typed quota operation through its captured player configuration.

These operations read persisted state and do not enqueue or cancel jobs. Job
creation and cancellation are the separate operations described under
[AI creation and live delivery](#ai-creation-and-live-delivery) and
[AI job cancellation](#ai-job-cancellation). Native consumers must
retain string identifiers and the captured account/profile when following jobs.

The subtitle capability probes are always registered. They require an
authenticated account. A supplied profile must belong to that account and pass
viewer-access checks; a profile header is optional.

| Operation | Method and path | Response |
| --- | --- | --- |
| Provider status | GET `/api/v2/subtitles/providers/status` | `schema_version`, `enabled`, `providers` |
| AI status | GET `/api/v2/subtitles/ai/status` | `enabled`, `transcribe_enabled` |

Both return 200 with `Cache-Control: private, no-cache` and an `ETag`. Clients may send `If-None-Match` and receive `304 Not Modified` when the capability representation is unchanged. When providers are absent,
`enabled` is false and `providers` is an empty array. Registered provider names
are sorted and contain no credentials. `schema_version` remains 1. When the AI
service is absent, both AI flags are false. These reads do not search providers,
start jobs, or contact an external engine.

The web subtitle menu uses the typed AI probe with the player's credentials.
Jellyfin compatibility uses its existing subtitle
protocol and needs no equivalent native capability route.

## OpenRouter transcription configuration

In Admin Settings → AI Services, connect an OpenRouter provider (base URL
`https://openrouter.ai/api/v1` and an OpenRouter API key), then choose it for
speech-to-text with model `openai/whisper-large-v3-turbo`. The same provider can
also serve text, but the speech model must still be a transcription model. Test
it before enabling "Create subtitles from audio".

Silo sends multipart audio to `/audio/transcriptions` with `verbose_json` and
both segment and word timestamp granularities. OpenRouter receives only the
standard transcription fields; Silo omits the faster-whisper `vad_filter`
extension. Missing or invalid timestamps on speech segments fail transcription. Empty
segments are ignored because Whisper can emit them at chunk boundaries. An empty
segment array is accepted for speech-free chunks only when no transcript text
was returned.

The connection check uploads a short bundled synthetic speech sample and
requires nonempty speech with usable segment timestamps. It does not persist
settings or guarantee that every future request will succeed. A completed check
returns HTTP 200; inspect `success` for the provider outcome. Authentication
failures ask the administrator to replace the provider's API key in AI Services.
Other recognized provider failures return fixed
diagnostics without exposing credentials or provider response bodies.

OpenRouter's [speech-to-text guide](https://openrouter.ai/docs/guides/overview/multimodal/stt)
documents model-dependent timestamp support, a 25 MB multipart upload cap, and a
60-second upstream processing timeout. Silo extracts 16 kHz mono WAV chunks of
at most 600 seconds (about 19 MB). If a provider times out, lower "Audio per
request" in Advanced settings, for example to 60. Processing time and audio
length are different limits. OpenRouter's chat provider-routing preferences do
not apply to transcription requests.

Generated tracks use the existing subtitle delivery path for Apple, Android,
and Jellyfin clients. Clients discover configured transcription support through
GET `/api/v2/subtitles/ai/status`: `transcribe_enabled` reflects the existing
subtitle service's configuration and engine availability, including OpenRouter.
`enabled` and `transcribe_enabled` apply server-wide; there is no per-file AI
probe. These existing capability responses cover this provider configuration;
Apple, Android, and Jellyfin subtitle delivery require no new fields or operations.

## Stored tracks and provider search

GET `/api/v2/subtitles/{media_file_id}` lists stored subtitle metadata under
`subtitles`. POST `/api/v2/subtitles/search` accepts `media_file_id` as an opaque
string and `languages` as an array, and returns `results` and `warnings`. Search
is read-only and can be retried; a retry makes a fresh query and can return
different provider results. The request allows at most 100 languages.

Both operations require an authenticated account and follow the profile-header
rule above. They authorize the file and its parent item before accessing
stored tracks or contacting providers. Missing and inaccessible files return
404. Missing subtitle dependencies return 503. Invalid identifiers return 422.

Stored subtitle IDs and file IDs are strings. Search result IDs remain opaque
provider identifiers. Timestamps use UTC with millisecond precision; an unknown
search upload date is omitted. Arrays are empty rather than null. Stored object
keys and uploader identities are not exposed. Provider failures preserve partial
results with a generic warning; their raw error details are not part of the
response. The server log keeps the cause with credentials masked.

Search accepts compatibility inputs including ISO 639-2 aliases (`ara`), case
and underscore variants, and legacy English display names (`Arabic`). The
server normalizes and de-duplicates these values before contacting providers;
`ar`, `ara`, and `Arabic` therefore select the same provider coverage. Invalid
language filters return a validation error and never become English. Responses
always expose canonical BCP 47 tags. Empty and null preference values retain
their settings semantics and are not language tags.

The web detail dialog and player search use typed requests. The existing web
track selector still needs numeric stored IDs; its adapter rejects IDs that it
cannot represent safely. Native consumers need the string-ID models and new
paths. Provider download and multipart uploads are described below. Viewer deletion and AI-job mutations are described below; their retry limitations still apply.

## Provider download

`POST /api/v2/subtitles/download` downloads a selected provider search result for
an accessible media file. It requires account authentication and applies the
current profile's file and parent-item access rules before contacting the
provider. Demo mode refuses the mutation. Provider availability is exposed by
`GET /api/v2/subtitles/providers/status`.

The JSON body contains `media_file_id`, `provider`, `subtitle_id`, `language`,
`release_name`, `score`, and `hearing_impaired`. Media-file IDs and opaque provider
result IDs are strings. The provider determines the downloaded format; clients
do not supply it. Uploader attribution comes from the authenticated account.

Success returns `200` with `subtitle`, using the same public stored-track fields
as `GET /api/v2/subtitles/{media_file_id}`. Stored IDs are strings and timestamps
are canonical instants. Object keys, uploader identity, and upstream failure
diagnostics are not returned. Failures use the standard native Problem Details
contract. A `subtitle_id` that is not in the shape the provider's search returns
is refused with `422` `validation_failed` at `body.subtitle_id` before the
provider is contacted. SubSource and OpenSubtitles API requests do not follow
redirects to another host, so the SubSource API key and the OpenSubtitles login
are sent only to the provider. SubDL result files are fetched only from the SubDL
download host, and SubDL requests do not follow redirects to another host.
OpenSubtitles result files are fetched only from public addresses, including
every redirect; a file link on the server's own network fails the download like
any other provider error (see
[outbound address guard](architecture/outbound-address-guard.md#subtitle-downloads)).

This operation is `non_retryable`. Each request contacts the provider before
stored-content deduplication. Deduplication can reuse identical content but does
not replay a provider response or suppress repeated upstream requests. An
uncertain response must not trigger automatic retry or authentication replay.
The immutable object publication rules and best-effort cleanup limits are
specified in [subtitle storage](architecture/subtitle-storage.md).

### Announcing an added subtitle

After a provider download or an upload succeeds, every playback session of the
file on any API server receives the playback-socket `subtitle_ready` event that
generated tracks already use. Its payload carries
`file_id`, `subtitle_id`, `language`, `label` (the release name), and, when the
server can resolve it, the new `track` at its frozen combined ordinal; without
`track` the player refetches its plan. Players add the track to their list and
must not select it. Only the session that requested the download may select the
track it asked for, so another viewer's current subtitle never changes. The
event is also sent when deduplication returned an existing row. API servers
that predate the event ignore it on the cluster bus.

No event announces a deleted subtitle, and deleting one moves every later
stored subtitle down an ordinal, so `track.combined_index` can name a
different track in the player's plan. A player folds `track` in only when its
ordinal is the next free one in the plan's inventory or holds the same
`stored_subtitle_id`; otherwise it refetches the plan with a `track_change`
replan that carries its current selection over. The server keeps that
selection on the same stored subtitle at its new ordinal, or turns subtitles
off when that stored subtitle was deleted and reports it with the
`subtitle_track_unavailable` degradation warning. The server reads a replan
whose subtitle ordinal equals the playing plan's as carrying that selection
over, so a player picks an announced track only once its plan lists it at
that ordinal. A pick queued behind a replan in flight names an ordinal in the
older inventory; the player moves it to the ordinal its stored subtitle holds
in the newer plan before sending it.

This operation does not change Jellyfin subtitle delivery. Multipart uploads
and AI job creation and cancellation have their own operations, described
below.


## Multipart upload and language detection

`POST /api/v2/subtitles/upload` takes a `multipart/form-data` request with `file`
and string `media_file_id`. Optional fields are `language`, `language_override`,
`release_name`, and `hearing_impaired`. Boolean fields use `true` or `false` text.
The file is limited to 5 MiB; the whole form is limited to 5 MiB plus 256 KiB for
framing and other fields. Supported filename extensions are SRT, VTT, ASS, SSA,
and SUB. The filename determines format; the file part can use
`application/octet-stream`.

The file must hold at least one cue the format can carry: an SRT or WebVTT
timing line with text, a displayed ASS/SSA `Dialogue` event, or a MicroDVD or
SubViewer cue for SUB. A renamed document, binary data, or plain text is
refused with `400` and the detail "This file doesn't contain readable
subtitles. Upload an SRT, VTT, ASS, SSA or SUB subtitle file." before anything
is stored. Legacy single-byte encodings and UTF-16 with a byte-order mark pass
the check. UTF-16 files are stored converted to UTF-8, and the 5 MiB limit
also applies to the converted file; other bytes are stored as uploaded.

Authentication and profile gates precede multipart parsing. The shared service
checks file and parent-item access before storage and derives uploader identity
from the authenticated account. Demo mode refuses uploads. Language selection
retains filename, metadata and content detection with a manual fallback;
`language_override=true` explicitly selects the supplied valid language. Success
returns the same `200` public `subtitle` projection as provider download.

Uploads are `non_retryable`. A full-content match may reuse a stored row, but it
is not a durable receipt across later edits or deletion. Clients must not repeat
an uncertain upload automatically or replay it after authentication refresh.
The storage foundation's all-writer rollout and best-effort cleanup limitations
still apply. Missing upload dependencies return a dependency-unavailable problem.

Subtitle language values are BCP 47 tags. ISO 639 aliases collapse to the
shortest code (`eng` becomes `en`), while a script or region that names a
distinct variant is kept: `pt-BR` and `pt-PT` are separate languages from `pt`,
as are `zh-Hant` and `zh-Hans` from `zh`. Provider searches translate these tags
into each provider's own codes (SubDL `BR_PT`, SubSource "Brazillian
Portuguese") and results carry the canonical tag back.

Settings writes accept only well-formed canonicalizable BCP 47 tags; display
names remain compatibility inputs for search and legacy migration. Provider
codes never cross the native API boundary because each adapter owns its mapping.

`POST /api/v2/subtitles/detect-language` takes `file` and optional `language`, under
the same byte limits. It returns `language` and `source` (`filename`, `metadata`,
`content`, or `manual`) and never stores the file. It requires account/profile
authority but works without subtitle storage. This read-only POST is naturally
idempotent. Detection uses the supplied language only as fallback, not override.
Each server runs at most four detections at once, and an account at most two of
them. A request beyond either limit gets `429 rate_limited` with `Retry-After`
before its body is read, so a client can send it again.

Web detail and player callers use these forms with captured authority and suppress
stale completions. Jellyfin subtitle delivery is unchanged.

## Administrator stored-subtitle list

`GET /api/v2/admin/subtitles` requires an acting administrator. It returns `{items, page, total, uploads,
provider_downloads}`. Subtitle, media-file and uploader identifiers are decimal
strings; `created_at` is a canonical UTC instant. Missing uploader/content
identifiers are omitted. Source file paths remain administrator-only inspection
data; storage object keys are not exposed.

The optional filters are `provider`, `language`, `user_id`, `media_file_id` and
`q`. IDs must be positive decimal strings. String filters are trimmed; `q`
retains the existing case-insensitive release-name search, including `%` and `_`
wildcards. `limit` defaults to 50 and accepts 1–200. Offset pagination is rejected.
Rows sort by `created_at DESC, id DESC`; pass `page.next_cursor` unchanged when
`page.has_more` is true. Cursors are signed and bound to the administrator,
declared profile, filters, page size and ordering.

Each page's rows and filtered counts use one read-only database snapshot. Later
requests read the live collection: additions before the cursor do not appear on
later pages, and deletions do not invalidate its ordering position. Counts may
change between requests. `uploads` counts provider `upload`; `provider_downloads`
counts every other provider, preserving the existing administration statistics.
An unavailable service returns `503 dependency_unavailable`; database failures
return a redacted `500 internal_error`.

The bundled administrator page uses cursor history and authority-scoped read
caches, discards stale account/profile/PIN replies and preserves string IDs in
its existing controls. Metadata edits, deletion and byte downloads use the
operations described below. This list does not add a native client screen or a
Jellyfin counterpart.

### AI job cancellation

`POST /api/v2/subtitles/ai/jobs/{job_id}/cancel` takes a positive string job
identifier in the path and no body. It returns an empty `204` after the
guarded cancellation request succeeds. Authentication and the selected
profile's media-file access are required; the existing shared-file rule is
preserved, so cancellation is not restricted to the account that requested
the job. Hidden or missing jobs return `404`, unavailable service returns
`503`, and an uncertain database outcome returns a problem response rather
than success. Demo-mode writes remain blocked.

Cancellation is naturally idempotent for the same immutable job ID. A terminal
job remains unchanged, and completion can win a concurrent cancellation. Read
`GET /api/v2/subtitles/ai/jobs/{job_id}` to determine the actual outcome. A `204`
does not promise immediate provider shutdown, removal of previously committed
transcripts, or revocation of cues already delivered. The publication and
all-worker rollout limits in `docs/architecture/subtitle-storage.md` apply.
No new enqueue or durable request-replay receipt is implied.

When a worker observes a canceled live request, it sends the existing
`subtitle_translation_failed` event even if the job never started. The Web
player also checks the job once after acceptance to catch an earlier
cancellation. Closing the creation modal does not cancel a job. Native
callers adopt this operation separately, retaining the exact job ID and
captured account/profile/PIN authority for requests and UI updates.

### AI creation and live delivery

`POST /api/v2/subtitles/ai/translate` accepts a string `media_file_id`, explicit
`kind` (`translate`, `transcribe`, or `transcribe_translate`), `source_index`,
`source_language`, `target_language`, and nonnegative `start_position` in seconds.
`source_index` preserves the combined subtitle ordinal for translation and the
audio ordinal for transcription (`-1` selects the default audio track).
Plain transcription may use an empty target language. A target language must be
a registered `language[-script][-region]` tag (`de`, `pt-BR`, `zh-Hant`,
`es-419`, `ar-001`), where the region is a country or a numeric UN M.49 region.
Private-use, extension, variant and extlang forms, and `und`, `mul`, `zxx` and
`mis`, are refused with `400`; a `source_language` in those forms counts as
empty, so the language is detected. A `translate` or `transcribe_translate` job
stores its target in the form the prompt uses: region and script variants of a
language the server names fold onto it (`en-GB`, `fr-CA` and `ar-001` become
`en`, `fr` and `ar`), while `pt-BR`, `pt-PT`, `zh-Hans`, `zh-Hant`, `es-419`,
`sr-Latn`, `sr-Cyrl`, and variants of other languages (`az-Cyrl`) stay as sent,
minus a script the language is always written in (`hy-Armn` becomes `hy`). The
returned job's `target_language` can therefore differ from the request. Optional `session_id`
requests live cues for the caller's local playback session. File authorization
and account/profile/session matching precede enqueue; account and quota
attribution come from authentication, never request fields.

The response is `202` with `job` in the existing job projection (string IDs)
and `live_delivery_attached`. That boolean reports whether this request attached
its live notifier to a newly created job. It does not acknowledge socket delivery.
An existing active job is returned without attaching another viewer's stream.
A `translate` request for the same file, source track, target language and model
as a completed job whose track is still stored returns that completed job, with
its `result_subtitle_id`, and does not call the provider again. The source track
is matched by its content, not by `source_index`, which shifts when sidecars or
stored subtitles change: a sidecar or stored subtitle by its bytes with any saved
timing correction applied, an embedded track by its container stream and the media
file's hash, size and modification time. Editing a sidecar, correcting its timing or
replacing the media file starts a new translation. The returned job's
`source_index` is the one the request sent. Deleting the track allows a fresh
translation. A transcription request never reuses a completed job; one with the
same file, kind, `source_index`, target language and model as an active job
returns that job.

A `translate` job leaves out cues that hold only ASS vector drawing commands,
which converted anime subtitles contain by the thousand and players show as
text. A track with nothing but drawings fails as a track with no lines.

Jobs that translate send a text that repeats within 5 seconds of its previous
appearance to the model once and use the translation for each of those cues,
which keep their own timing. A repeat further apart is translated again, because
a short line can need another wording later. A live `transcribe_translate` job
translates one audio chunk at a time and merges repeats only within a chunk.
`total_cues` and `total` in the live events of a `translate` job count the cues
of the translated track, without the drawings. One event carries at most 200
cues. A repeated text can deliver cues ahead of their turn, so clients place
live cues by time, not by arrival.

One job translates at most 10,000 texts and 500,000 characters of source text,
counted once repeats are merged. Context lines and retries of an unusable reply
come on top. A feature film has about 2,000 lines. A larger subtitle track fails
before the first model request, with a reason that tells the viewer to choose
another track. A `transcribe_translate` job over the limit fails with the same
reason and keeps the transcript.

Clients should poll the returned job or refresh the file's subtitle inventory.

Creation is `non_retryable`: send once, with no automatic authentication replay
or offline queue. Active-job deduplication ends when a job becomes terminal and
is not a durable request receipt. An uncertain response requires reconciliation
through job reads; resubmission may create another job. Persisted job state and
atomic subtitle publication do not turn process-local execution dispatch into a
durable worker queue. Missing engine/live-delivery dependencies return `503`,
hidden files or foreign/missing playback sessions return `404`, and transcription
quota rejection returns a `429` `rate_limited` Problem. Jobs that call the chat
model have a separate fixed budget: an account that the transcription quota does
not exempt may create 20 new `translate` jobs in a rolling hour. When no
transcription quota is set, `transcribe_translate` jobs share that budget; when
one is set, they count only against the transcription quota.
Completed, failed and canceled jobs count because model calls can incur charges
even at zero progress. Silo releases the slot when it confirms a cancellation
before work starts or records that the worker could not mark the job running
and stopped before calling the provider. During an upgrade, older workers may
still start queued jobs after cancellation, so those requests can still count.
After a rollback, older servers count failed starts until the jobs leave the
hourly window. Upgraded servers recognize the recorded failure again even
if the rollback removed the start guard column.
Once the account reaches the limit, new requests return `429`. Returning an
active or completed job costs nothing.
`GET /api/v2/subtitles/ai/quota` does not report this budget.

Live notifications capture account, profile, effective/requested file and
session start. A check before sending suppresses events when the local runtime
no longer matches. This check does not hold session-manager locks over socket
writes, validate a new media grant, or revoke cues already queued or written.
Socket delivery remains best effort; reconnect does not replay missed cues.
The web player matches live cues and terminal events to the current file,
playback session, job and track. Events from a superseded job cannot append to
or replace the selected live track.
Fetched cues remain cached in source time independently of the browser's native
text track, so an HLS stream reload cannot erase the saved track during the live
handoff. Rebuilding the track applies the current timeline origin and sync delay.
Finished-track notification retains the existing file broadcast. Atomic
publication, cancellation races, worker adoption and uncertain commit behavior
retain the limits described above.

The player sends the typed request once, rejects stale decoded responses after
modal/media/session/config/account/profile/PIN changes, checks returned job/file
identity, and reports background progress when no live notifier was attached.
Apple and Android must adopt the explicit kind, string file ID, single-send
semantics and returned job projection.
There is no Jellyfin AI creation counterpart. Production activation and account
enrollment are unchanged.

Speech-provider credit or spend-limit failures end the job without retrying a
permanent quota error. Job reads and the live failure event expose an
actionable billing notice without provider response details. Temporary rate limits retain bounded retries, and
cancellation during backoff preserves the provider failure for diagnosis.
Incremental transcription retries extraction from the beginning only when the
initial seek produced no audio; a provider failure after audio extraction does
not restart transcription at another position.

## Administrator subtitle metadata edits

`GET /api/v2/admin/subtitles/{id}` returns canonical metadata and a strong `ETag`.
It requires the acting administrator, supports conditional reads, and exposes
string IDs and canonical instants without storage object keys or content hashes.
The validator binds the administrator, declared profile, subtitle and durable
revision. The collection list is not the canonical edit document.

`PATCH /api/v2/admin/subtitles/{id}` requires `If-Match` and accepts only optional
`language`, `release_name` and `hearing_impaired` fields. At least one field must
be supplied; explicit null is rejected. Omission preserves a field; empty release
name clears it and false clears the hearing-impaired flag. Language is normalized
through the existing subtitle service and release names are trimmed. Content is
immutable: changing a language label never moves the object. A legacy record
without a content digest may read its existing bytes to backfill that identity.

The captured revision is checked again in the database update. Missing validators
return `428`; stale validators return `412` with the current ETag. Identical
content conflicting at the target language returns `409`. An explicit
`If-Match: *` requests an existence-only update; the bundled editor always sends
its captured strong validator. Successful writes return canonical metadata and
its updated ETag. Service unavailability returns `503`; unexpected failures are
redacted. A lost successful reply remains uncertain: the operation is declared
non-retryable, with no durable request receipt or automatic rebase/replay.

The existing edit sheet captures authority at the edit gesture, loads canonical
metadata before editing, and sends only changed fields. It retains the original
validator through save. A failed or uncertain save leaves the draft visible and
blocks another submission until the user closes and reopens to review current
metadata. A late result cannot close a replacement editor or publish across an
authority change. Deletion, provider configuration and byte downloads have their
own operations, described below. No native administration UI or Jellyfin
metadata endpoint is introduced here.

### Administrator subtitle attachment

`GET /api/v2/admin/subtitles/{id}/download` (`downloadAdminStoredSubtitle`) requires the acting administrator. The ID is a canonical positive decimal string. It returns the complete stored object with the format's MIME type, a sanitized attachment filename, `Content-Length`, `Cache-Control: no-store`, and `X-Content-Type-Options: nosniff`. Range and conditional headers are ignored; this operation does not advertise HEAD, partial responses, or validators.

Metadata is captured before the object read; this is not a transaction spanning Postgres and object storage. Concurrent deletion can make the object unavailable. Both server and bundled web buffer the complete subtitle; this is not a bounded streaming implementation. Missing metadata returns 404, an unavailable service 503, invalid IDs 422, and other storage failures a redacted 500 problem before attachment headers. The bundled web saves a deterministic subtitle-ID filename only while the original list authority remains active after body consumption. It does not replay authentication. Jellyfin has no administrator attachment counterpart.

### Administrator subtitle deletion

`DELETE /api/v2/admin/subtitles/{id}` (`deleteAdminStoredSubtitle`) requires the acting administrator and `If-Match`. Obtain the strong validator from the canonical administrator metadata GET and retain it through confirmation. Missing validators return 428; a stale validator or revision race returns 412 with the current validator when available. The actual SQL DELETE enforces the captured revision. Explicit `If-Match: *` requests an existence-only deletion; the bundled confirmation always uses its captured strong tag. Missing metadata returns 404.

A 204 confirms removal of metadata. Object deletion follows and is best effort; failure can leave an orphaned object. A database error, including a lost successful reply, never triggers object cleanup and does not prove the row survived. No durable deletion receipt, automatic retry, physical-erasure guarantee, or reconciliation worker is supplied. After an uncertain response, explicitly inspect the resource before another attempt. The bundled confirmation reads canonical metadata before enabling Delete, consumes one attempt, retains errors, and requires closing and reopening for a fresh observation. It never rereads on confirmation, rebases, or refresh-replays. Viewer deletion and Jellyfin remain separate.

### Provider-configuration revision foundation

Migration `20260906152948_subtitle_provider_config_revision.sql` must precede any caller of the optional `ProviderConfigRevisionRepository`. A non-cycling bigint sequence and INSERT/UPDATE trigger assign fresh positive revisions to every writer, including unguarded upserts, credential clears and direct SQL. Existing provider names, encrypted credential bytes, extra configuration and timestamps remain unchanged during backfill. Revisions are not timestamps; gaps from failed writes are expected. Positive revisions cannot match a deleted/recreated provider while this sequence and trigger remain intact. Sequence exhaustion rejects the write.

`GetProviderConfigWithRevision` returns a canonical internal configuration plus its revision, or nil when absent. It requires the encryption key and preserves provider-name-bound AAD; never expose its internal secret fields through a new transport projection. `SaveProviderConfigWithRevision` applies the revision condition in the actual SQL write: zero permits create-if-absent, positive updates only that exact version, and nil explicitly updates an existing row without matching a revision and never creates one. Blank API key/username/password preserve their current columns. Explicit `ClearCredentials` overrides other input, disables the provider and clears all three credential columns atomically. Stale writes return a conflict containing only the currently observed revision (zero if absent), never credentials. That conflict hint can itself be superseded by another writer.

A successful save returns the durable new revision. SQL errors do not prove that a write failed to commit and must not cause automatic replay or live reload. These repository methods neither validate credentials with a remote provider nor apply them to any running manager. The existing reload mechanism is local-process-only; cluster convergence is not supplied by this foundation. A later guarded transport must retain the original edit revision, validate preserved credentials against that version, and report save versus local-apply outcomes truthfully.

The migration adds a column and updates existing rows under PostgreSQL migration locks; the isolated test does not establish populated deployment lock timing. Apply it before enabling the new methods. Rollback preserves configuration but removes the guard and sequence. Trigger bypass, sequence reset, divergent restore, or rollback/reapplication requires invalidating previously issued validators before resuming revision-aware service. No deployment or HTTP/client adoption is implied by the repository foundation.

### Provider-configuration application outcomes

`AdminSubtitleHandler.GetAdminSubtitleProviderConfiguration` projects only the provider name, revision, enabled flag and credential-presence flags. An absent row has revision zero and disabled/empty flags. The application requires the optional revision repository; it does not fall back to legacy unguarded writes. Administrator/demo gates and strong validator encoding remain the transport's responsibility.

`SaveAdminSubtitleProviderConfiguration` validates enabled built-in provider construction against credentials from the captured revision. Blank input is preserved for the actual SQL write rather than replaced with a stale copy of a secret. Explicit clearing bypasses enabled-provider validation and follows the storage clear contract. API keys/passwords are limited to 8192 bytes, usernames to 1024, and provider names to 128. Construction does not test credentials through a remote search. Unknown provider names retain storage-only compatibility and do not create a live built-in provider.

The result separates `SavedRevision` from `LocalApply` and optional `LocalAppliedRevision`. Local statuses are `applied`, `not_configured`, `unsupported`, and `failed`. An applied revision can differ from the saved revision if another writer commits before local application; zero denotes a missing row that removed the local provider. Read/application runs under the same handler-instance mutex as other provider reloads and reads durable state after acquiring that mutex. No request-local stale credentials are applied afterward. This does not synchronize other handler instances, processes or nodes, and a subsequent writer can supersede the observed state.

A SQL error, including an uncertain successful commit reply, causes no reload and returns a redacted error. A confirmed save followed by local read/construction failure returns a successful saved result with `LocalApply: failed`; the previous local registration is retained. A caller must distinguish those outcomes and must not automatically replay the save. Request cancellation after save can prevent local application without undoing the database change. This application seam adds no HTTP route, durable replay receipt, remote credential verification or cluster convergence guarantee.

### Guarded provider configuration transport

`GET /api/v2/admin/subtitle-providers/{provider}` returns only provider name,
enabled state and credential-presence flags, with a strong `ETag` bound to the
acting account, declared profile, provider and durable revision. Both this read
and `PUT` require acting-administrator authorization, so demo mode, which refuses
only non-admin accounts, blocks neither. A missing
stored row has a canonical disabled representation; its exact validator permits
create-if-absent. `If-Match: *` instead requires an existing stored row and never
creates one. The configuration revision migration must be applied first.

`PUT` requires `enabled`; optional `api_key`, `username` and `password` preserve
stored values when blank. `clear_credentials: true` overrides other inputs,
disables the provider and clears all credentials. The original validator guards
the actual database mutation. Missing preconditions return `428`, stale validators
or a lost compare-and-swap return `412`, and invalid input returns `422`.

A confirmed save returns `saved_revision` as a decimal string, `local_apply`
(`applied`, `not_configured`, `unsupported` or `failed`), and optional decimal-string
`local_applied_revision`. The response `ETag` identifies the saved revision; it
can already be superseded. Local application may observe a different revision,
including `0` for a now-absent configuration. Neither local application nor
provider construction proves external credential validity or cluster convergence.
A local application failure after saving is a successful durable save with a
separate failed local outcome. Internal errors can mean a successful commit whose
reply was lost; they do not prove that nothing changed.

The settings editor and setup provider card capture canonical state and its
validator before enabling edits. Each save is sent once without authentication
replay. Failed or uncertain saves retain the draft; another save requires explicit
reload and review, discarding that draft. The editor never adopts a conflict tag
or the saved-result validator automatically. Reload establishes current durable
configuration only, not which revision every server is using. Existing provider
test transport remains separate. There is no Jellyfin provider-administration
counterpart.

### Viewer stored subtitle deletion

`GET /api/v2/subtitles/stored/{id}/metadata` (`getViewerSubtitleMetadata`) supplies the safe stored-subtitle representation and a strong validator bound to the account, optional profile, subtitle ID and revision. This is distinct from the file-scoped list at `GET /api/v2/subtitles/{media_file_id}`. Both the metadata read and `DELETE /api/v2/subtitles/stored/{id}` (`deleteStoredSubtitle`) require file/parent access plus either the original downloading account or the acting admin (see [api-contract.md](architecture/api-contract.md)): an admin account acting through its primary profile, an admin API key, or an admin login session with no profile while no profile on the account has a PIN or an access limit. A primary household profile alone grants no administrator permission, and another profile on an admin's account has none either. Storage keys and downloading-account identities are omitted.

DELETE requires `If-Match`: missing validators return 428, stale validators or a revision race return 412, and absent metadata returns 404. Authority is checked again before deletion. Even explicit `If-Match: *` retains the freshly authorized revision in the SQL comparison; a concurrent replacement requires a fresh authorized observation. Reads support `If-Match` and `If-None-Match` with 304 for an unchanged representation.

A 204 confirms metadata removal only. Object cleanup is best effort using the accepted immutable-object deletion service. An uncertain database response never triggers cleanup or proves that metadata survived. This operation is non-retryable: there is no durable receipt, automatic replay, physical-erasure guarantee, or orphan reconciler. Inspect current metadata after uncertainty before deciding on another attempt; even absence is not proof of physical cleanup. Missing dependencies return 503 and unexpected errors are redacted.

The bundled viewer subtitle search dialogs and track selector have no stored-subtitle deletion action. Administrator deletion and subtitle-preference removal are separate caller families. Native viewer-deletion inventories remain a coordination prerequisite; no new viewer deletion UI or Jellyfin behavior is introduced.

## Text encoding

Text subtitles are decoded to UTF-8, wherever the server can place their code
page, before a client receives them: the playback subtitle routes, the Jellyfin
subtitle stream, offline downloads, and the source of an AI translation. SRT, WebVTT and ASS/SSA responses declare `charset=utf-8`
(original SRT bytes requested with `original=1` declare it only when they are
valid UTF-8); offline downloads serve a SUB subtitle as
`application/octet-stream`, with no charset. Sidecars and stored subtitles
saved in a legacy code page (Windows-1251 Russian, Windows-1250 Polish,
UTF-16, and so on) are decoded on delivery, with the code page chosen from the
subtitle's language and, among a language's common code pages, from the bytes
(`subtitles.DecodeText`). Untagged text is decoded when it reads as Latin
(Windows-1252) or when enough of its words can only be Hebrew (Windows-1255).
UTF-8 is delivered unchanged. Text the server cannot place safely, such as
Chinese tagged without a script or region, or other untagged text that is not
Latin, is delivered as stored. The administrator attachment
returns the stored bytes unchanged.

## Subtitle sync

Sync aligns a subtitle to its file's audio and stores a timing correction that
every delivery path applies; the subtitle's bytes never change. It works on
stored subtitles and on subtitle files next to the media (sidecars), which
Silo never writes. See [subtitle sync](architecture/subtitle-sync.md) for the
algorithm and job model. Anyone with access to the file may sync a subtitle or
set its timing; demo mode refuses both.

### Finding a subtitle to sync

Downloaded, uploaded and generated playback inventory tracks carry
`stored_subtitle_id`, matching the `subtitle_ready` event's `subtitle_id`.
This identifies the stored row even when the track has no sidecar URL or
supports no timing correction. Clients still select by `combined_index`;
`stored_subtitle_id` correlates announcements with refreshed inventory entries.
Older plans may omit it. The web player uses it to keep newly announced tracks
out of automatic selection and falls back to the timing key on older servers.
When this viewer completes a provider download in the web player, its response's
stored subtitle ID selects the matching inventory entry, even if the event
arrived first. Other viewers' additions and uploads only update the menu.
A file or session change, or a newer subtitle choice, cancels a pending selection.

Each playback inventory track that can be synced carries a `sync_key`
(external and downloaded SRT, WebVTT, ASS, and SSA tracks): `stored-{id}` for a
stored subtitle, `external-{hash}` for a sidecar. Treat it as opaque. The
operations below take the media file and the key.

`GET /api/v2/subtitles/sync/status` (`getSubtitleSyncStatus`) is the capability
probe: `state` says whether sync is available, `auto_sync` whether subtitles
are synced automatically (server setting `subtitles.auto_sync`, on by
default), and `external` whether sidecars can be synced.

With `auto_sync` on, nobody has to ask. A downloaded or uploaded subtitle is
synced when it is added. Any other subtitle that was never synced, a sidecar or
a stored one, is synced the first time a player is served it, through any
playback or Jellyfin subtitle route. Its job has `trigger: auto` and no
requester. A subtitle someone already synced or retimed is left as it is.

### Operations

| Operation | Route | Notes |
|---|---|---|
| `listSubtitleSync` | `GET /api/v2/subtitles/{media_file_id}/sync` | Every syncable subtitle of the file: stored ones, then sidecars. A sidecar that cannot be read is left out. |
| `getSubtitleSync` | `GET /api/v2/subtitles/{media_file_id}/sync/{key}` | One subtitle, and the `ETag` that `setSubtitleTiming` takes. The validator follows the timing, not job progress, so the read does not answer `If-None-Match`. |
| `startSubtitleSync` | `POST /api/v2/subtitles/{media_file_id}/sync/{key}` | `202` with the subtitle and its job: a new one, or the active one (coalescing). A request after the job finished starts another, which reaches the same timing. |
| `setSubtitleTiming` | `PUT /api/v2/subtitles/{media_file_id}/sync/{key}/timing` | Replaces the correction; `{offset_ms: 0, scale: 1}` restores the original timing. Needs `If-Match` (`428` without, `412` when stale). |

Each returns `SubtitleSyncState`: `key`, `media_file_id`, `source`
(`downloaded` or `external`), `stored_subtitle_id` for a stored subtitle,
`language`, `format`, `label` (the release name, or for a sidecar its file
name; a viewer who may not see file names gets the label the catalog and the
playback inventory give it instead, see
[File paths and names](catalog-api.md#file-paths-and-names)),
`timing` (`{offset_ms, scale}`: original time `t` plays at `t * scale +
offset_ms`), and `sync`, the latest job, when it has one. A key the file does
not have returns `404`.

### Jobs

A job (`SubtitleSyncJobState`) has `id`, `status`, `trigger` (`auto` or
`manual`), `created_at`, `finished_at` (null until the job finishes) and
`confidence` (0..1, the share of sampled audio windows that agree; null until
the alignment finishes). `result` (the correction found) is present once the
alignment found one. While it is active it also has `phase` and `progress`
(0..1); a failed job has `failure`.

| Status | Meaning |
|---|---|
| `pending`, `running` | Queued or aligning; see `phase`. |
| `synced` | Applied `result` to the subtitle. |
| `already_synced` | The current timing is right; nothing changed. |
| `no_match` | No correction lines the subtitle up with the audio, on any audio track tried; it most likely belongs to another release or title. Timing unchanged. |
| `failed` | The job could not finish. Timing unchanged. |

| Phase | Meaning |
|---|---|
| `queued` | Waiting for a free worker. |
| `analyzing` | Reading the file's speech; most of a job's time. Skipped when the speech is cached. When the first audio track finds no match or is damaged, the job reads up to three more, reporting `analyzing` from 0 for each and then `matching` if that track could be read. |
| `matching` | Aligning the subtitle's cues with the speech; under a second. |

| Failure | Meaning |
|---|---|
| `subtitle_changed` | The subtitle, its file on disk, or its timing changed while the job ran. |
| `no_audio` | The file has no audio track, every track the server tried is damaged, or the file's duration is unknown. |
| `unavailable` | No server or node could analyze the audio now; try again later. |
| `error` | Anything else. |

### Following a sync

Playback sessions of the file receive two realtime events, on every API server
when an event bus is configured. Both are best effort; the operations above are
authoritative.

- `subtitle_sync_updated` (`session_id`, `file_id`, `sync_key`, `subtitle_id`
  for a stored subtitle, `timing`, `job`) at each step of a job: queued, every
  progress update, and the outcome. `job` has the `SubtitleSyncJobState`
  shape. `timing` is the subtitle's correction when the update is sent,
  including one another viewer set while the job ran.
- `subtitle_timing_changed` (`session_id`, `file_id`, `sync_key`,
  `subtitle_id` for a stored subtitle, optional `track`) whenever a subtitle's
  timing changed: an applied sync, or a timing set or reset.

A synced job has applied its result by the time it reports `synced`: the
track's URL already serves the new timing. A client shows the change as applied
once it has fetched the track again and its new cues are on screen. A suggested
flow:

1. `startSubtitleSync`, and show the job as in progress.
2. Update the progress from `subtitle_sync_updated`; without realtime, poll
   `getSubtitleSync` every few seconds while the job is `pending` or `running`.
3. On `synced`, fetch the track again if it is on screen, then say it is
   synced, with the correction. On `already_synced`, `no_match`, or `failed`,
   say so; the timing did not change.
4. On `subtitle_timing_changed` for the track on screen, fetch it again.

An automatic sync of the track on screen should go unnoticed: show no progress
for an `auto` job the viewer did not start, keep the current cues on screen
until the refetched ones are loaded, and say nothing when they swap in. The
subtitle menu can still show the result and offer a reset.

Corrected bytes reach every delivery path: playback subtitle routes, the
Jellyfin subtitle stream, offline downloads (see [downloads](downloads-api.md)),
and AI translation sources. Those responses are `Cache-Control: private,
no-cache`, since the bytes change behind the same URL. The player's subtitle
offset (`player.subtitle_sync_ms`, a profile value a device can override from
settings manifest revision 19) still applies on top.

Replacing the media file (a new file hash or size at the same path) resets the
timing of every stored subtitle of that file, removes its sidecar corrections,
and removes its sync history: a correction measured against one release's
audio does not fit another.

## Stored subtitle sync

The stored-subtitle operations below predate sidecar sync and keep working for
stored subtitles; `stored-{id}` with the operations above is equivalent.

Every stored-subtitle projection (`GET /api/v2/subtitles/{media_file_id}`,
provider download, upload, viewer metadata) carries `timing`
(`{offset_ms, scale}`: original time `t` plays at `t * scale + offset_ms`;
`{0, 1}` when uncorrected) and, when the subtitle has one, `sync`: its latest
job (`SubtitleSyncJob`: the job fields above plus `subtitle_id`).
Viewer metadata (`getViewerSubtitleMetadata`) omits `sync`: its validator
follows the subtitle's revision, which job progress does not change.

`POST /api/v2/subtitles/stored/{id}/sync` (`syncStoredSubtitle`) returns `202`
with `job`: a new job, or the subtitle's active one. It requires file access
only: the stored bytes never change, and anyone who can play the file can reset
the timing. Formats other than SRT, WebVTT, ASS, and SSA return `422`.
Demo mode refuses it. It coalesces on the subtitle's active job: a repeated
request returns that job. A request repeated after it finished starts another
job, which aligns the same stored bytes and reaches the same timing.

`GET /api/v2/subtitles/stored/{id}/sync` (`getStoredSubtitleSync`) returns
`subtitle` with `timing` and `sync` and needs file access only. Poll it while a
job is `pending` or `running`. Its `ETag` is the validator for
`setStoredSubtitleTiming`; it follows the subtitle's revision rather than job
progress, so the read does not answer `If-None-Match`.

`PUT /api/v2/subtitles/stored/{id}/timing` (`setStoredSubtitleTiming`) replaces
the correction, for a manual adjustment or a reset to `{offset_ms: 0, scale: 1}`.
It requires file access and `If-Match` with the validator from
`getStoredSubtitleSync` (`getViewerSubtitleMetadata` returns the same one).
`offset_ms` is within ±600000 and `scale` within 0.9..1.1. It returns the
updated `subtitle` and its new `ETag`; a missing validator returns `428` and a
stale one `412`.

The administrator download returns the stored bytes, without the correction.
