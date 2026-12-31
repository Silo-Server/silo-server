# Watch Companion

Watch Companion helps a viewer who comes back to a series, pauses and has lost the thread, or
missed a line. In the player it offers "Previously on", "So far" and "Just said". On the title page
it offers "Catch me up". "Previously on" and "Last season" recap earlier episodes. "So far" recaps the
file up to a point. "Just said" shows the last lines spoken. Ask answers a typed question about the
story up to the playhead. The recaps and the answers are written by the server's AI text provider from
subtitle text; "Just said" reads a stored transcript and sends nothing.

Understory covers Watch Companion in the player and Catch me up on title pages. Admin settings use
that name, and their keys start with `understory.`. The code and API operations still use Watch
Companion.

The code is in `internal/dialogue/companion` (plan, prompts, worker, store, and Ask in the `ask*.go`
files), the handlers in `internal/api/handlers/watch_companion.go` and `watch_companion_target.go`, and
the operations in `internal/apiv2/watch_recaps.go` and `watch_ask.go`. The operations are documented in
[playback-api.md](../playback-api.md#watch-companion).

## The Gate

Three conditions switch on the AI parts, and there is no other switch:

- The `understory.enabled` server setting (default off) turns on everything dialogue, including
  the [dialogue transcripts](dialogue-transcripts.md) recaps read. It is the Understory switch
  under Admin > AI Services, applies to every node, and takes effect without a restart.
- A library's `dialogue_processing_enabled` field (default off) lets that library's subtitle text go
  to the AI provider. It is the admin's consent.
- A configured AI text provider (`llm.Config.TextConfigured`).

With the setting on and the library off, or no provider set, a viewer gets "Just said" and a section
state of `off`. A paid request answers `409 capability_disabled` or `409 capability_not_configured`.
A selected ChatGPT account that is usage-paused, needs sign-in or is plan-ineligible answers like no
provider set, and stored rows are kept.

The capability's `text_provider` member (`none`, `set` or `unknown`) feeds the library switch's
disclosure. The server reads the provider settings once per request (`companion.Service.Provider`).
`none` is reported only after a successful read that finds no usable provider (none selected, or the
selected one lacks a model or endpoint), and only then may the admin UI say that no subtitle text
leaves the server. A selected ChatGPT account that is usage-paused, needs sign-in or is
plan-ineligible reports `set`, because recaps and questions send as soon as it works. A failed or timed-out read
reports `unknown`, which the UI treats as `set`. `recaps` and `ask` come from the same
read and are `true` only while a provider is set and working, so they can be `false` while
`text_provider` is `set`.

### Its Own Model

`understory.chat_model` lets an admin set a separate model for recaps and Ask, with its own
reasoning effort and service tier. The provider stays the shared text provider, so the library
switch's disclosure still names the one place subtitle text goes. The three values are read in the
same snapshot as the provider (`chatgpt.Service.UnderstoryTextConfig`), so a call never pairs one
provider with a model picked for another. When `understory.chat_model` is empty, recaps and Ask
use the shared model, effort and tier.

Changing the model stops runs in progress like any other destination change. Stored recaps stay: the
model that wrote one is recorded with it but is not part of its fingerprint.

### The Consent Gate

Consent is checked at every send, not only when the request arrives. After the recap takes its AI
slot, the worker pins the call to the live text provider and checks before every HTTP attempt,
retries included, that the server setting is still on, the playing file's library is still enabled and opted in, a provider is set,
its live destination still matches the pinned one, every source file still exists, is not rejected
and is still in that library, and the recap's claim is still held. The setting, the library and the files
are read from the database each time, because a server's loaded settings can trail a save by up to a
minute. For the provider, the gate reads the live config
from the outer context, not the pinned one, and compares five `llm.Config` destination fields:
provider (`ProviderID`), auth mode, base URL (endpoint), chat model and service tier. Changing an
API key or reasoning effort does not stop the recap. Switching the signed-in ChatGPT subscription
account is not seen as a destination change. The episode digests of one recap share the destination
the recap set out with, so one still waiting for its slot stops too. The check runs once the attempt's request is built and
right before it is sent, because building a ChatGPT-subscription request can wait up to a minute for
a token refresh. If any check fails, the recap stops and nothing more is sent. A provider
switch (`ErrProviderChanged`) is handled as a consent stop: the worker releases the recap's claim,
leaving no row, no `failed` status and no 15-minute cooldown, so the next request starts over. If
releasing the claim fails, the row stays claimed until its 2-minute lease ends; it still gets no
`failed` status and no cooldown, and the next request can claim it then. A call already in flight
finishes. A recap accepted while the setting and the library were on therefore sends nothing once an
admin turns either off, wherever the run is.

Each AI call of an Ask passes the same gate before every HTTP attempt. The gate checks the playing file
and every earlier file of the Ask's plan, whether or not the call reads them. An Ask holds no claim, so
there is none to check or release. When the gate stops it, the request ends: with the two 409s above
when the library is off or no provider is set, and with 503 when the destination changed or a file is
gone.

The AI chat client follows no HTTP redirect, for any caller. A 307 or 308 would resend the request
body, which holds subtitle text, to an address that no setting or consent check has seen. The client
returns the 3xx as a provider error and does not retry it.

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
returned set answers 404. The recap plan, the Ask plan and the earlier-episode pages take their files
from the same set for the episode's series, never from a separate file query. For a movie, the Ask plan
takes them from the movie's own set.

A recap is served only to a viewer whose own plan matches it (see the two keys). No read takes a row
ID, source key or file list from the client.

## The Plan

A pure function turns the playing file and the viewer's access into a `RecapPlan`. The recap prompt
builders accept only a `RecapPlan`, so no other code can hand them an input. A question has a plan of
its own; see [Ask](#ask).

- **Previously on.** The nearest 6 earlier episodes of the current season, in the applied episode
  order. Unlisted rows and specials are left out. "Earlier" is measured from the first episode the
  playing file contains, so a file holding two episodes starts from the one before its first.
- **Last season.** On a season's first episode, the last 3 episodes of the nearest earlier season, as
  a separate group that holds bullets only when opened.
- **One file per episode.** The file is in the playing file's library, playable by this viewer and
  not rejected. A file that also holds the current episode, a later one, a special or an episode
  outside the window is left out. Among several versions the plan prefers one with text in the
  recap language, then one with the playing file's edition label, then the lowest file ID.
- **One language.** English when the playing file has English text, else the title's original
  language, else the first the file has of a fixed list of languages that translate well
  (`translatableLanguages`), else the first in alphabetical order. An earlier episode is read in
  that language or not at all.
- **Synopsis fallback.** An episode with an eligible file but no usable text in the recap language
  contributes its provider synopsis, marked as one. An episode with no eligible file contributes
  nothing.
- **Synopsis as background.** A digest also reads the synopsis of each episode its file holds, and
  the combining call reads each episode's synopsis beside its events. The synopses show which people
  and storylines matter. An event still cites a subtitle line, and a bullet still cites an event or a
  fallback synopsis. "So far" reads no synopsis, because the playing episode's synopsis can reveal
  what comes next.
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

Recap results live in Postgres: `dialogue_digests` (one per file and language), `dialogue_recaps` (one
per kind, typed anchor, language and source set), `dialogue_digest_translations` (one per digest and
app language) and `dialogue_recap_translations` (one per recap and
app language). A row is claimed under a lease; a node that dies leaves its lease to expire.

- The **intent key** exists before any transcript: the kind, the anchor, the language and the source
  set key (the ordered episode and file IDs of the plan). A row is claimed under it.
- The **fingerprint** exists once the plan's transcripts settle: each transcript's file identity,
  source descriptor and payload version, every cut span, any synopsis text and the prompt version.
  A source can change while a transcript builds, so a fingerprint cannot be computed earlier. A
  digest fingerprint covers its own file and the synopses of the episodes that file holds. Ask finds
  stored digests by the same fingerprint, and its plan holds only a hash of those synopses. The
  model is recorded on the row and is not in the fingerprint.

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
- The per-account limiter runs before any plan. A recap request that finds a stored result spends
  nothing but still counts. Ask has two allowances of its own; see
  [Order and Cost](#order-and-cost).
- A player request carries a playback attempt that is the viewer's own, live and playing this file,
  with an accepted progress sample. A "So far" point must be within 30 seconds of that sample. A
  question's playhead must not be ahead of it, nor more than 30 seconds behind it.
- A node holds at most 8 waiting recaps; the 9th answers `503 dependency_unavailable` with
  `Retry-After`. It holds 8 Asks apart from those, with the same answer to the 9th.
- Each call takes one slot of the shared AI semaphore (`ai.max_concurrent_jobs`); a recap takes
  slots only after its transcripts settle. A recap runs its digest calls side by side, so one recap
  can hold every free slot until they finish. "So far", translation and Ask calls go before digests
  and combining calls. After three of them have passed a waiting digest or combining call, the next
  slot goes to the first of those in line, so a run of questions cannot hold recaps back for good.
- The first failed provider call stops that recap's remaining calls, and the recap row cools down
  for 15 minutes. Digests stopped by that failure have no cooldown of their own. During the cooldown
  a read returns `failed` with `retry_after`. A failed Ask starts no cooldown.

Only the web player sends player requests. Native clients spend nothing until they offer recaps or
Ask.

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
| "So far" point binding | within 30 s of the attempt's last accepted progress sample |
| Recaps waiting per node | 8 |
| Recap provider failure cooldown | 15 minutes |
| Recap limit per account | 30 a minute, 5 a second, burst 10, key `dialogue-recap:<user id>` |
| Binge rule | the previous episode in applied order was finished less than 12 hours ago, across a season boundary |
| Catch-up offer | started, and not watched for 3 days |
| "Just said" | the last 3 lines that ended in the 30 s before the playhead, repeats collapsed |
| "Just said" language | the asked language, else the profile's subtitle language, else the file's recap language (English first); `fallback` is set when the answer is not the first choice |
| "Earlier episodes" page | 6 episodes, default and maximum |
| Slots in a row for "So far", translation and Ask calls | 3 while a digest or combining call waits |
| Ask playhead | at most 30 s behind the attempt's last accepted progress sample, never ahead of it |
| Ask lines per call | 80,000 characters |
| Ask recent lines | last 20,000 characters of the playing file before the playhead, offered first in every call |
| Ask map of earlier episodes | 45,000 characters |
| Ask look-up | 3 episodes or parts and 4 search terms |
| Ask lines of looked-up episodes | 40,000 characters before the search results get room |
| Ask search window | 60 s |
| Ask reads | 2 s and 100 MB of unpacked transcripts per question |
| Ask answer | at most 4 claims, each at most 300 characters |
| Model reply | 64 KiB |
| Ask calls | 2 per question |
| Ask deadline | 60 s per request |
| Asks per node | 8, apart from recaps |
| Ask limit per account | 10 a minute, 2 a second, burst 3, key `dialogue-ask:<user id>` |
| Ask limit while subtitles are read | 30 a minute, 5 a second, burst 10, key `dialogue-ask-poll:<user id>` |

## Model Output

Model output is untrusted. A reply is JSON only and is rendered as plain text. A recap bullet citing no
offered line or synopsis is dropped, and a reply with no usable bullet is a failed call and is not
stored. The text and time of a cited line are copied by the server from an offered line of the
viewer's plan; a reply supplies only the line index and its own text.

An answer's claim that cites no line its call offered is dropped, and so is one over the length limit.
The server numbers the cited lines in the order they are first cited and writes the pins itself; a pin
or line ID the model wrote into its text is removed, so every pin in an answer stands for a listed
source. When no claim is left the answer is null, which is not a failure.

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

## Ask

Ask answers one typed question from subtitle lines up to the playhead and cites the lines it used. Each
question stands alone. The server stores neither the question nor the answer. Its log lines never hold
their text or a provider's error text; the line for a finished Ask has the question's length, the
route, the time taken and, for a failure, its class.

### What a Question Can Read

What the server sends keeps later plot out, not an instruction to the model. `BuildAskPlan` chooses the
sources from the playhead and the viewer's access, and Ask's prompt builders accept only the `AskPlan`
it returns.

- **The playing file.** Only lines that end by the playhead. The playhead is bound to the attempt's
  last progress sample, so a question cannot read past what the player has reported.
- **Earlier episodes.** Every regular episode before the first one the playing file contains, from
  every season. Each contributes one file, chosen by the recap plan's rules: in the playing file's
  library, playable by this viewer, and holding no current, later, special or unlisted episode. A file
  named for a range of more than 11 episodes is not read, because Silo lists only its first 11.
- **Earlier parts.** For a movie split across files, the parts before the playing one, in the same
  edition. A movie in one file has no earlier source.
- **One language.** Chosen as for a recap. An earlier file with no subtitles in it is not read. Its
  episode still counts in `coverage`, as does one whose only file also holds a later episode.
- **Cuts.** Marked `recap` and `preview` spans are cut from every file, and repeated lines collapse, as
  for a recap.

A call holds the subtitle language, labels such as `S01E03`, subtitle lines, the events of stored
digests and the question. The plan has no field for a title, a synopsis or a profile, so none of
those can reach a prompt. A digest event can still include a name from its episode's synopsis.

### One Call or Two

- **Direct.** When every readable line fits in one call, that call gets them all, in story order.
- **Planned.** Otherwise the first call gets the recent lines of the playing file and a map: the label
  of each earlier episode or part with the events of its stored digest. The newest digests are kept,
  and older episodes keep only their label. The call answers from the recent lines, says the story so
  far does not answer, or names episodes and search terms to look up. A second call then answers from
  the recent lines, the named episodes and the windows around the lines that match a term.
- **Fallback.** When the first reply cannot be parsed, the server searches for the words of the question
  and the words the recent lines repeat, and makes the second call.

The map only helps the first call choose. A digest event cannot be cited, because it is the model's own
earlier sentence. An Ask writes no digest, so where no recap has been asked for the map is labels alone.

An Ask queues the playing file's transcript when it is missing, and answers `preparing`. For earlier
files it uses the transcripts already stored and queues nothing, because a long series would fill the
queue for one question.

The read limits cover the earlier files' transcripts and digests, the search and the freshness check.
The playing file's transcript and the time spent waiting on the provider do not count. When a limit is
reached, the Ask answers from what it has read, and the rest counts as not read. The byte limit is not
exact: it is checked between files, and a search that starts always reads its first batch of 50 files.

### Freshness

Before a call offers lines of an earlier file, the server compares the file's subtitle source as it is
now with the one the stored transcript was read from. A file that changed, or that cannot be checked in
the read time left, is dropped and counts as not read, and the prompt is built again without it. The
map is not checked this way. Its digests match the stored transcript, which can be older than the file's
subtitles.

### Order and Cost

The handler checks in this order and stops at the first refusal:

1. The access rule (404).
2. The library and the provider (409).
3. The playback attempt and the playhead (422).
4. One read of the playing file's transcript. If it is still being built, the request is charged to the
   allowance for that case and answers `preparing`. Nothing is sent.
5. One of the node's Ask places (503).
6. The question allowance (429).

Only then does it read the series' files, build the plan and call the provider. The Ask place comes
before the charge so that a full node costs the viewer nothing. Waiting for subtitles has its own
allowance so that it does not use up questions. A request is charged to at most one of the two. A
question that was charged stays charged when it fails or finds no line.

An Ask takes an AI slot for each call and holds none between them. The chat client can send a call up to
6 times when the provider fails. The deadline covers the whole request, slot waits and retries included,
and sits inside the server's 120-second write timeout so the client gets a 503 instead of a cut
connection. Other AI jobs take the same slots, and a transcription keeps its slot until the job ends.
While transcriptions hold every slot, an Ask that has to call the provider waits out its 60 seconds
and answers 503. AI usage records the calls under `dialogue_ask`.

### Rejected Approaches

- **Whole transcripts with a "do not spoil" instruction.** Text after the playhead would reach the
  provider, and only the model would keep it from the viewer.
- **A whole season in one long prompt.** Silo does not know a model's context size, so small self-hosted
  models would fail, and every question would pay for the whole season.
- **Always two calls.** A question about the last few minutes would wait for a second round trip it does
  not need.
- **Word search with one call.** It misses a paraphrase and a question in another language than the
  subtitles. It remains as the fallback.
- **An agent loop.** It would have to work over every provider transport, small local models do it
  badly, and each turn adds time and cost.
- **A stored index of scenes and characters, or citing digests.** The index would duplicate
  `dialogue_digests`. An answer built on a digest repeats its mistakes, such as a wrong speaker.
- **Suggested questions or quotes only.** Neither answers "why" or "who".
- **Video frames.** The library's consent covers subtitle text only.
- **A stored answer, on the server or in the browser.** The server would have to look after private
  questions, one profile could see another's, and after a rewind an answer from a later point could
  show.
- **An interface for retrieval.** One caller in one package would use it.

## Residuals

A check does not remove these. Each is accepted.

- **A file holding another series.** The plan trusts the library. A file that holds another series
  than the one it is filed under is a library-matching problem, and its recap reports what the file
  says. There is no check for it.
- **Synopsis and memory.** An earlier synopsis can hint at later events, and the model remembers
  what it learned of a famous show. A recap or an answer can therefore hold later plot that the server
  never sent.
- **A wrong sentence on a valid line.** A grounded sentence can still be wrong. The server checks
  that a claim cites a line it offered, not that the line supports the claim. Most subtitle lines
  have no speaker label. Ask names a speaker only from an explicit label such as "MARLOW:". A recap
  may infer who speaks from surrounding lines, so it can name the wrong person. Tapping a bullet
  shows the line it cites.
- **An unmarked preview.** Only marked spans are cut. When the preview at the end of an earlier episode
  has no marker, its lines reach the provider and can show something after the playhead.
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
  apply to the transcripts a recap or an answer reads.
- **The title page's version.** The server mirrors the web player's choice of version. A change to
  how the player picks a version needs the same change here.
- **Titles in several parts.** The title page offers no "So far" for them, also while the viewer is
  partway through. The player's "So far" reads the playing part alone, so a later part's recap says
  nothing of the earlier parts. Ask reads the earlier parts of a split movie, but not of a split
  episode: on a later part it reads that part and the earlier episodes.
