# Watch Companion

Watch Companion helps a viewer who comes back to a series, pauses and has lost the thread, or
missed a line. In the player it offers "Previously on", "So far" and "Just said". On the title page
it offers "Catch me up". "Previously on" and "Last season" recap earlier episodes. "So far" recaps the
file up to a point. "Just said" shows the last lines spoken. The recaps are written by the server's AI
text provider from subtitle text; "Just said" reads a stored transcript and sends nothing.

The code is in `internal/dialogue/companion` (plan, prompts, worker, store), the handlers in
`internal/api/handlers/watch_companion.go` and `watch_companion_target.go`, and the operations in
`internal/apiv2/watch_recaps.go`. The operations are documented in
[playback-api.md](../playback-api.md#watch-companion).

## The Gate

Three conditions switch on the AI parts, and there is no other switch:

- `SILO_DIALOGUE_ENABLED` turns on everything dialogue, including the
  [dialogue transcripts](dialogue-transcripts.md) recaps read.
- A library's `dialogue_processing_enabled` field (default off) lets that library's subtitle text go
  to the AI provider. It is the admin's consent.
- A configured AI text provider (`llm.Config.TextConfigured`).

With the variable on and the library off, or no provider set, a viewer gets "Just said" and a section
state of `off`. A paid request answers `409 capability_disabled` or `409 capability_not_configured`.
A selected ChatGPT account that is usage-paused, needs sign-in or is plan-ineligible answers like no
provider set, and stored rows are kept.

The capability's `text_provider` member (`none`, `set` or `unknown`) feeds the library switch's
disclosure. The server reads the provider settings once per request (`companion.Service.Provider`).
`none` is reported only after a successful read that finds no usable provider (none selected, or the
selected one lacks a model or endpoint), and only then may the admin UI say that no subtitle text
leaves the server. A selected ChatGPT account that is usage-paused, needs sign-in or is
plan-ineligible reports `set`, because recaps send as soon as it works. A failed or timed-out read
reports `unknown`, which the UI treats as `set`. `recaps` stays `true` only while a provider is set
and working, so it can be `false` while `text_provider` is `set`.

### The Consent Gate

Consent is checked at every send, not only when the request arrives. After the recap takes its AI
slot, the worker pins the call to the live text provider and checks before every HTTP attempt,
retries included, that the playing file's library is still enabled and opted in, a provider is set,
its live destination still matches the pinned one, every source file still exists, is not rejected
and is still in that library, and the recap's claim is still held. The gate reads the live config
from the outer context, not the pinned one, and compares five `llm.Config` destination fields:
provider (`ProviderID`), auth mode, base URL (endpoint), chat model and service tier. Changing an
API key or reasoning effort does not stop the recap. Switching the signed-in ChatGPT subscription
account is not seen as a destination change. The check runs once the attempt's request is built and
right before it is sent, because building a ChatGPT-subscription request can wait up to a minute for
a token refresh. `SILO_DIALOGUE_ENABLED` is read once at startup and gates the wiring and admission;
the check does not read it. If any check fails, the recap stops and nothing more is sent. A provider
switch (`ErrProviderChanged`) is handled as a consent stop: the worker releases the recap's claim,
leaving no row, no `failed` status and no 15-minute cooldown, so the next request starts over. If
releasing the claim fails, the row stays claimed until its 2-minute lease ends; it still gets no
`failed` status and no cooldown, and the next request can claim it then. A call already in flight
finishes. A recap accepted while the library was on therefore sends nothing once an admin turns the
library off, wherever the run is.

### The Restore Rule

Consent does not travel with a backup to a server that may use another provider. An admin can turn
the field off with or without a provider. A same-deployment full restore keeps the live server's
value when it is off. A restore with no live server (foreign or separate) sets the field off on every
library. The field is not in the portable restore set. Stored recaps are derived data: they are left
out of backups and removed by cascade with their episode, season or file.

## The Access Rule

Every `/watch/{id}/...` operation is profile-scoped. Before any transcript read, plan, store read,
queue or claim, the handler resolves `{id}` through `DetailService.DialogueFiles` under the viewer's
access filter. That runs full item access (ratings and allowances), then drops files the viewer's
library or quality ceiling forbids, then drops files ffprobe rejected. A `file_id` outside the
returned set answers 404. The plan and the earlier-episode pages take their files from the same set
for the episode's series, never from a separate file query.

A recap is served only to a viewer whose own plan matches it (see the two keys). No read takes a row
ID, source key or file list from the client.

## The Plan

A pure function turns the playing file and the viewer's access into a `RecapPlan`. Prompt builders
accept only a `RecapPlan`, so no other code can hand them an input.

- **Previously on.** The nearest 6 earlier episodes of the current season, in the applied episode
  order. Unlisted rows and specials are left out. "Earlier" is measured from the first episode the
  playing file contains, so a file holding two episodes starts from the one before its first.
- **Last season.** On a season's first episode, the last 3 episodes of the nearest earlier season, as
  a separate group that holds bullets only when opened.
- **One file per episode.** The file is in the playing file's library, playable by this viewer and
  not rejected. A file that also holds the current episode, a later one, a special or an episode
  outside the window is left out. Among several versions the plan prefers one with text in the
  recap language, then one with the playing file's edition label, then the lowest file ID.
- **One language.** English when the playing file has English text, else the file's own transcript
  language. An earlier episode is read in that language or not at all.
- **Synopsis fallback.** An episode with an eligible file but no usable text in the recap language
  contributes its provider synopsis, marked as one. An episode with no eligible file contributes
  nothing.
- **Cuts.** Every `recap` and `preview` marker occurrence is cut from every input. "So far" cuts the
  playing file's occurrences before the pause too.
- **Repeats.** After the cuts and the pause cutoff, consecutive lines with the same text collapse
  into one that keeps the first line's index and time.
- **Size.** Inputs are capped in characters. An over-long digest input is cut from the middle.
  "So far" keeps its last 80,000 characters.
- **Never in a prompt.** The series title, season synopses, file names, profile data and watch
  history.

The point of "So far" is the pause time rounded down to 30 seconds, at most the file's duration
rounded down to 30 seconds. A point below 120 seconds is refused (`companion.MinSoFarPoint`).

## Two Keys

Results live in Postgres: `dialogue_digests` (one per file and language), `dialogue_recaps` (one per
kind, typed anchor, language and source set), `dialogue_digest_translations` (one per digest and
app language) and `dialogue_recap_translations` (one per recap and
app language). A row is claimed under a lease; a node that dies leaves its lease to expire.

- The **intent key** exists before any transcript: the kind, the anchor, the language and the source
  set key (the ordered episode and file IDs of the plan). A row is claimed under it.
- The **fingerprint** exists once the plan's transcripts settle: each transcript's file
  identity, source descriptor and payload version, every cut span, any synopsis text and the prompt version. A source
  can change while a transcript builds, so it cannot be computed earlier. The model is recorded on
  the row and is not in the fingerprint.

A read builds the viewer's own plan and serves a row only when the plan's intent key and the current
fingerprint match it. That match is the authorization: a viewer's plan holds only files that viewer
may play, so viewers with the same files share one recap and a quality-capped viewer never reads the
owner's. A row whose fingerprint does not match, or whose lease expired, reads `not_started`, never
`preparing`, because reads are read-only and a polling client would wait forever.

A rewrite replaces the row under the same intent key and adds one to its `revision`. A translation
names the revision it translated and is served only while that revision is current.

## Spend and Order

Paid work starts only from a request that is admitted:

- A granted app is refused with 403 before any work.
- The per-account limiter runs before any plan. A request that finds a stored result spends nothing
  but still counts.
- A player request carries a playback attempt that is the viewer's own, live and playing this file,
  with an accepted progress sample. A "So far" point must be within 30 seconds of that sample.
- A node holds at most 8 waiting recaps; the 9th answers `503 dependency_unavailable` with
  `Retry-After`.
- Calls take the shared AI semaphore (`ai.max_concurrent_jobs`) one at a time, only after transcripts
  settle. "So far" and translation calls go before digests and combining calls.
- The first failed provider call stops that recap's remaining calls, and the row cools down for 15
  minutes. During the cooldown a read returns `failed` with `retry_after`.

Only the web player sends player requests. Native clients spend nothing until they show recaps.

### Limits

| Limit | Value |
|---|---|
| "Previously on" window | nearest 6 earlier episodes of the current season |
| "Last season" group | last 3 episodes of the nearest earlier season, on a season's first episode only |
| Bullets per recap | 4-6, each at most 300 characters |
| "So far" events | 2-5 |
| Events per digest | 3-6 |
| "So far" input | last 80,000 characters before the point |
| "So far" point | rounded down to 30 s; below 120 s refused |
| Point binding | within 30 s of the attempt's last accepted progress sample |
| Recaps waiting per node | 8 |
| Provider failure cooldown | 15 minutes |
| Per-account limit | 30 a minute, 5 a second, burst 10, key `dialogue-recap:<user id>` |
| Binge rule | the previous episode in applied order was finished less than 12 hours ago, across a season boundary |
| Catch-up offer | started, and not watched for 3 days |
| "Just said" | the last 3 lines that ended in the 30 s before the playhead, repeats collapsed |
| "Just said" language | the asked language, else the profile's subtitle language, else the file's recap language (English first); `fallback` is set when the answer is not the first choice |
| "Earlier episodes" page | 6 episodes, default and maximum |

## Model Output

Model output is untrusted. A reply is JSON only and is rendered as plain text. A bullet citing no
offered line or synopsis is dropped, and a reply with no usable bullet is a failed call and is not
stored. The text and time of a cited line are copied by the server from an offered line of the
viewer's plan; a reply supplies only the line index and its own text.

## Translation

A recap is stored once, in its plan's language. When the viewer's app language differs, the server
translates the recap once per recap and language, stores the translation and reuses it for every
profile in that language. The target is the profile's effective `ui.app_language`, else the
language the client reports, canonicalized the way metadata translation does. An empty or
unsupported target, such as the `en-XA` pseudo-locale, and a target that is the recap's own language
under `dialogue.LanguageKey` (`pt-BR` on a `pt` recap) get the recap as written, with no request and
no error. A request for `original=true` skips the translation. An episode digest is translated
when a viewer opens that episode on the title page, once per digest and language, and is no longer
served if the digest is rewritten. "Just said" lines and the player's earlier pages are never
translated. A translation replaces only `text`; its line fields come from the recap or digest. When a recap
is translated between languages with different scripts, character names are written as usual in the
target language instead of staying in the original script; when both languages share a script, names
keep their exact spelling.

## The Title Page

`GET /api/v2/watch/{id}/companion` with no `file_id`, or with `title_page=true`, is the title page's
read. `{id}` is a movie, an episode or a series. The server answers what the page will play for the
viewer's profile, as `target`:

- **The content.** The movie or episode the way a card's `play_content_id` resolves it: for a
  series, the newest episode in progress, else the first unwatched, else the first.
- **The version.** The `file_id` the request names, else the one Play starts: the one the profile
  last played while it is still listed, else the default version of the recommended edition, as the
  web player chooses it. This reads the same ordered variants the player's watch detail reads. The
  page names its version because it weighs quality, network tier, edition and a manual pick, which
  only the browser knows, so a movie's other cut is recapped as that cut.
- **The resume point.** The profile's position in that content, 0 with none. A client names no
  point. It is 0 for a file that is one of several parts of a movie or episode, because
  [its resume point is saved on the whole title](multipart-progress.md) and would recap past where
  the viewer stopped. It is also 0 for every version, a whole file included, while the saved point
  names a place inside a part, as it can once a scan has left one file. The title page then offers
  no "So far".

A named `file_id` must be a version of the content above that is in the `DialogueFiles` set. A file
of another episode or title, or one the viewer's library, quality ceiling or probe rejection
forbids, answers 404 before the watch detail, a plan, a recap store read, the limiter or a queue.
Play's resolver checks that a file exists, sits in an enabled folder and fits the quality ceiling.
It does not check the probe. The title page keeps the version Play starts only when it is in the
`DialogueFiles` set too, so a version ffprobe rejected is dropped, and the title page answers 404.
It does not fall back to another version, because the resume point belongs to the version Play
starts.

The title page is read on every view, so the read prepares nothing. Play's own watch detail repairs
probe metadata, scans files for copy safety and queues chapter thumbnails; the title page asks for
the same detail with that preparation off.

The page shows the recap as a timeline: the episodes "Previously on" covers, oldest first, then
"So far". Opening an episode shows its stored digest and makes an AI call only when it needs a
translation. Catch Me Up lives in the More menu. The page also offers it in a line under the
buttons when `target.catch_up_suggested` is `true`: the profile started the title and has not
played it, or an episode of its season or the season before, for three days by the database clock.
Every episode page also puts Catch Me Up in the More menu. The line under the buttons appears there
only if the profile stopped partway through that episode, or finished the episode shown just before
it and has not finished this one. That keeps a later episode's recap from revealing unseen events.

The sections are built for the target. "So far" is read at the resume point and is left out while
that point is before 120 seconds. An `at` query on a title page read answers 422 at `query.at`, as
an attempt-less request that names a point does, so a client cannot believe its point was used.

An attempt-less `POST /api/v2/watch/{id}/companion/recaps` is the title page's request ("Catch me
up"). It takes the version its `file_id` names, else Play's, and, for "So far", the server's resume
point. A body that names `at_seconds` without a playback attempt answers 422 at that member, so a
client cannot pass its own point for the server's. "So far" with a resume point below 120 seconds
answers 422 at `kind`.
A request that carries a playback attempt must name its `file_id`. Player requests with an
attempt are unchanged. The access rule, the limiter, the consent gate and the queue apply to a title
page request as to any other.

## Residuals

A check does not remove these. Each is accepted.

- **A file holding another series.** The plan trusts the library. A file that holds another series
  than the one it is filed under is a library-matching problem, and its recap reports what the file
  says. There is no check for it.
- **Synopsis and memory.** An earlier synopsis can hint at later events, and the model remembers
  what it learned of a famous show.
- **A wrong sentence on a valid line.** A grounded sentence can still be wrong. A speaker is named
  only from an explicit label such as "MARLOW:", and a wrong-speaker sentence that matches a later
  scene is possible. Tapping a bullet shows the line it cites.
- **Hearing-impaired tracks** are not handled specially.
- **A call in flight.** A call already sent when an admin turns a library off finishes. A provider
  answer lost after billing, a node dying mid-call, is billed again on the next request.
- **Redis windows.** With Redis the limiter counts fixed windows, which allow a burst at a window
  edge; without Redis each node keeps its own bucket.
- **Last season.** A "Last season" recap can cover a story the new season drops, and a library
  missing a season's closing episodes recaps what it has.
- **Episodic shows.** Every recap gives bullets; the combining call has no "no shared story"
  answer.
- **Transcripts.** The residuals of [dialogue transcripts](dialogue-transcripts.md#residuals)
  apply to the transcripts a recap reads.
- **The title page's version.** The server mirrors the web player's choice of version. A change to
  how the player picks a version needs the same change here.
- **Titles in several parts.** The title page offers no "So far" for them, also while the viewer is
  partway through. The player's "So far" reads the playing part alone, so a later part's recap says
  nothing of the earlier parts.
