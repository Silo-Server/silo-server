# Playback session lifecycle

How Silo decides when a playback session starts, pauses, resumes and ends, across API
servers, and what the admin sessions channel and history promise a monitor. The wire
contract is in [realtime-api.md](../realtime-api.md#playback-session-lifecycle-events).
Commands assume the repository root is the cwd.

## One session, one id

A logical session is one native session id: the key of the in-memory
`playback.Session`, the admin live row (`playback_sessions_sync`), the lifecycle row
(`playback_session_lifecycle`) and the admin history row (`admin_playback_history`).
It starts once and ends once; an id never starts again.

- Ordinary native playback starts when `startPlannedPlaybackV3` commits the
  transport and ends when its attempt row stops. A stopped attempt never
  reconstructs, and reconstruction after a restart announces nothing. A
  reconstruction from a stream token, whose recipe card carries no client, takes
  the client and device from the session's live row, or from its start row once
  no live row is left.
- [Watch Party preparation](../playback-api.md#prepare-a-watch-party-episode)
  holds a stream slot while the player buffers. The attempt stores the selected
  revision until the room releases the attached session and its first moving
  frame reaches the server. A single transaction clears the revision, starts
  the lifecycle and records a pending Watch Sync start for each eligible
  connection. The submission records the provider account that the viewer
  linked at activation. Refreshing its credentials is safe. Linking a different
  account on the same connection cannot redirect the old playback events.
  A failed write leaves the preparation available to retry. A stop that
  wins first releases the stream without recording a play.
  The ordinary start worker dispatches committed submissions. Any API server
  can recover a pending submission or an expired dispatch lease. Recovery
  checks the room, current attachment and attempt before dispatch. A stop or
  a backup restored without its room cannot trigger a stale start.
  The final check takes shared locks on the room and connection and locks
  the submission for update. Changes to sharing, the provider account or
  selection wait for submission. Throttled accounts keep their queued work
  even if the throttle began before the episode. Dispatch checks the current
  selection and sharing preference again when the account becomes eligible.
  An unreadable credential delays only its own submission.
  Title lookup and plugin setup run before locking. Credential updates run
  after release. Each node admits at most four of these sessions and never
  more than its pool size. The server releases the locks within a 1.5 second
  budget. PostgreSQL also ends a transaction that stays idle for two seconds.
  The provider has up to two minutes from the claim to finish its request.
  A Stop arriving during Start saves the terminal position and keeps the
  original lease. A reply releases the Stop for delivery. If the worker dies
  or loses the reply, other workers wait for the 150 second lease to expire.
  They retry Start with the same event ID if the selection is still active,
  or send Stop if playback has ended. Recovery and ordinary confirmed stops
  share one delivery record. Recovery abandons the Stop if the viewer linked
  another account. The host orders dispatches. Event IDs can prevent duplicate
  effects at a provider that honors them. Only the upstream service can
  guarantee ordering if it applies a timed out request after lease expiry.
- Jellyfin: one upstream native session is one logical session, and the PlaySessionId
  is not exposed. It starts when a new upstream id wins the attach CAS in
  `ensureUpstreamPlayback`. It ends on a Stopped report or ActiveEncodings teardown,
  on a claimed expiry (the compat play row becomes terminal and no report revives it),
  or on a method switch, where the new upstream id starts as a new session.
- Audiobookshelf (beta): starts at `startNativePlaybackSession`, ends on `/close` or
  expiry. A session the client cannot play directly is transcoded (`play_method` 2 on
  its `abs_playback_sessions` row) and admitted as a remux that transcodes its audio.
  Its `/hls` playlist and segments are served by any API server: one without a local
  transcode starts one at the requested segment on the same book timeline
  (`internal/audiobooks/abs/hls.go`). A local transcode ends when the session ends on
  that server, when a minute's sweep finds the row closed or expired, or after ten
  minutes without a request; the next request starts another. With transcode nodes
  the row names the node that runs the stream instead, every API server relays to
  it, and a node that cannot serve it loses the stream to another executor
  ([transcode nodes](transcode-nodes.md#audiobook-streams)).
- Audiobookshelf reported play (beta): a play a client reports only through
  `/session/local` (Plappa and Prologue never call `/play`). No server holds it in
  memory: it is its `abs_playback_sessions` row (`client_session_id` set) and its
  lifecycle row, so it never counts toward stream limits and no media route can load
  it; the public track route refuses its id. A live report (client `updatedAt` within a
  minute) starts it, under a new id, when the client session has no open play;
  `ReportPlay` finds or admits that play under a per-account lock, so every server
  applies reports to the same play and the account's ten-play cap holds cluster-wide.
  A report also records the start again while the play has no lifecycle row. It ends
  only through the sweep, once reports stop; the client session's next report starts a
  new play with its own id and history row.

## State and order

`playback_session_lifecycle` holds each session's announced state and the number of
its last transition, taken from one global sequence in the statement that makes the
transition.

- A start inserts the row and announces only if none existed. Its state is the
  attempt's latest accepted pause state, read under a share lock on the attempt row,
  so progress accepted before the row existed is not lost. An end that finds no row
  inserts a stopped tombstone and announces nothing, so a start that arrives later stays
  silent. Tombstones are kept 25 hours, longer than an attempt lives.
- Native v2 pause and resume commit in `ApplyProgress`'s transaction, after the
  attempt's compare-and-set. The attempt row lock orders concurrent samples, every
  applied sample sets the state to its own, and a stale sample is never applied. The
  announced state is therefore always the latest accepted sample's, or a
  confirmation received after it (below), and a lost update is repaired by the next
  sample.
- A pause or resume the player confirms over its control socket moves the row at
  once, before the sync that cues monitors to re-read the list
  (`ConfirmLifecyclePause`). It holds a share lock on the attempt row and applies only
  while the attempt is live and has accepted no progress since the server read the
  attempt on receipt, so progress accepted after that read is never overwritten: that
  sample set its own state. The receipt is ordered by the server, not the player: a
  sample the player sent before it applied the command, but that the server accepts
  after that read, still sets its older state, and the player's next sample sets it
  back. A moved row is synced even when this server's copy already had the state; the
  sync announces `sessions.replaced` when it changes the session's synced row.
- Jellyfin and Audiobookshelf reports carry no sequence. Their pause state
  follows database arrival order and writes only when it changes.
- `stopped` is final.

## Liveness and playback progress

The server that holds a session's in-memory copy (`playback.SessionManager`) keeps two
clocks for it, and the idle reaper (`CleanStale`, every 15 seconds from the reconciler)
acts on both.

- **Contact** (`LastActivityAt`): any report or request for the session. The contact
  graces are unchanged: 45 seconds unpaused, 30 minutes paused, about five minutes for
  proxy-served media, the 90-second startup window, and the 2-minute
  `PausedStreamSlotGrace` on a paused session's stream slot.
- **Playback progress** (`LastPlaybackAt`): when media bytes last reached the client or,
  for a play sent as one response, when playback last moved its position forward,
  whichever is later. It starts when the session does.

One rule covers native, Jellyfin and Audiobookshelf sessions, whoever sends the media.
The 5-minute step applies paused or not. The 30-minute end does not apply to a native
session whose last accepted progress sample was a pause (below):

| No playback progress for | What happens |
|---|---|
| 5 minutes (`NoProgressSlotGrace`) | The session stops counting toward its account's stream limit. It stays held and resumable, keeps its encoder and transcode slot, and counts again once it progresses |
| 30 minutes (`NoProgressSessionGrace`), plus 1 for shared saves (`SharedProgressMargin`) | The session ends, and its encoder and transcode slot are freed |

A confirmed native pause also protects the play until the next state change.
Nothing else resets the progress clock. A repeated position, a larger jump, a resume, a ping, a playlist, a
replan or an open response that sends nothing does not, so reporting alone cannot keep
a ghost stream (#666, #5497). The contact rules can end a session sooner.

A native session whose last accepted sample was a pause is never ended for lack of
progress. The paused timeout below decides when it ends, with its setting and its
exemptions: one set longer than 30 minutes or turned off, and Watch Together, Cast and
audio-only sessions, keep the rules they had. The 30-minute paused contact grace still
ends it once its client stops reporting. Jellyfin sessions have no paused timeout and
end after 30 minutes without progress, paused or not. Audiobookshelf sessions never
report a pause.

A native session ended for lack of progress is stopped under `stalledStopID` and
recorded as `expired`. Its progress, replan and media requests answer
`410 playback_session_ended`, as after an administrator's end, so the player leaves
instead of starting a new attempt that would stall again.

### What counts as media

- Body bytes of a successful (2xx) direct, remux or Audiobookshelf response
  (`httpstream.NotifyDelivery`): the first ones, and about every 10 seconds while more
  flow. A server can record delivery even when it holds no session copy.
- An HLS media segment, once, with its first bytes, served or relayed. A Jellyfin
  segment counts even when the server relaying it holds no copy. A segment whose index
  is among the last four distinct ones sent for the session
  (`httpstream.RecentSegments`) is a repeat and does not count. Each server remembers
  those indices across idle eviction and reconstruction for up to 32 minutes after
  eviction. A process restart clears them. At the default segment
  length that is about 8 seconds. A loop over five or more segments, or repeated
  requests for the same part of a direct-play file or remux, still counts.
- Not a failed response, a `HEAD`, a playlist, an init segment, a subtitle, trickplay or
  a font.

### When a moving position counts

A client can download all of a direct-play file in a few minutes and then play it for
hours without another request, so media alone would end a play that is being watched.
For a play sent as one response, `SessionManager.TouchPosition` also counts a report
that shows playback moving forward:

- It covers direct play (including Audiobookshelf) and progressive remux. HLS plays, copied
  or transcoded, count only media: their clients fetch as they play, and a stuck one can
  hold an encoder (#666).
- `WatchTime` decides what playback can explain: forward, while playing, and at most
  three times real time plus 2 seconds between reports. The progress clock accepts
  the fastest player speed. Watch history still uses twice real time. The first report a server sees,
  a repeated position, movement while paused (up to the report that resumes), a rewind
  and a larger jump do not count. The report of a pause can, for what was played before
  it, and so can a jump small enough to have been played.
- The position must also move at a quarter of real time or faster, judged over at least
  5 seconds of playing, so a stuck player that creeps forward does not count however
  close together its reports are. That time adds up across pauses, for a viewer who
  plays less than that at a time. It must not be past the end of the file or book. With
  no known runtime, no report counts.
- Each server compares only the reports it received, so one that missed a pause can take
  a seek made during it for playback, once.
- A native report counts once, when the attempt accepts it, on whichever server receives
  it. After a restart, a client with all its media sends nothing that rebuilds its
  session, so a server without a copy measures the reports too and saves the time.
  A Jellyfin report rebuilds the session first, and does not count if that is refused,
  such as at the stream limit. An Audiobookshelf sync counts only on a server that holds
  the session.

### Node records

Proxy nodes apply the media rules and note two records per session
(`nodesessions.Tracker.RecordDelivery`): media, and everything else, which is
contact only. They hold no Redis: the records travel in the proxy's report to
the API ([proxy nodes](proxy-nodes.md#reports)), which writes them to Redis and
keeps them for 36 minutes. The
reaper reads them for every session without progress for a minute, and does not end one
for lack of progress while that read fails. The local five minute slot limit still
applies during a read failure.
A server may first check a play with no local copy after 31 minutes, so the records
outlast both the progress and paused contact limits. The server also writes the
legacy record for media, which it reads with its original 6 minute lifetime, so an
older API can still see delivery during an upgrade.
If a proxy's reports stop reaching the server, the API cannot distinguish an
unreported delivery from a stall.

### One shared time per play

A server's own copy can be stale: another server may be sending the play's media or
receiving its reports. So the time is also kept on the play's lifecycle row,
`playback_session_lifecycle.activity_at` (`playback.SharedProgressSQL`).
`StartLifecycle` sets it, and each reaper saves the progress its server saw, or found
in the node records: the first after a gap at the next sweep, then at most every 30
seconds (`saveProgress`). Servers send ages (`SharedProgressStore`), so only the
database's clock matters, and the time never moves back. A rebuilt copy starts from it
(`SharedProgressAt`), so rebuilding a stuck play does not restart its time. Apart from
progress, only the sweep below moves it, to put off retrying an end that could not be
recorded.

A server's copy can only suggest the 30-minute end. While the session is still in
contact, the shared time decides:

- **Native and Audiobookshelf** plays go through `ExpireStalled`. It locks a native
  attempt and takes a shared lock on the lifecycle row before stopping the attempt.
  For Audiobookshelf it closes the book session under the lifecycle lock so a
  later request cannot start another transcode.
  A busy row can wait for the next sweep. One batch query first filters out copies
  that paused or progressed on another server. Recent progress, an unknown time,
  a paused last sample, a confirmed pause or an error keeps the play and the copy.
  A native play gets five minutes after a resume to deliver media or report movement.
  The web player can have two minutes of HLS buffered. Playing that at 0.5× takes
  four minutes, and a delivery can take another minute to reach the shared store.
  The lifecycle transition time marks the resume, so repeated reports cannot extend
  that window. Without a shared store the reaper uses the copy's pause state
  (`pausedLeftToTimeout`) and has no resume window. A server can relay media
  without holding a copy. A stale copy goes when its own contact stops, and until then keeps its encoder
  and transcode slot.
- **Jellyfin** plays go through `ClaimNativeSessionExpiry` with `ByProgress`. It locks
  the play row and then the lifecycle row, whose latest version it judges, so progress
  saved while it waited is seen. It skips a lifecycle row another writer has locked, so one
  cannot time out the whole batch; the next sweep tries again.
- **Plays no server holds** are found by the lifecycle sweep (below), which makes the
  same checks for native and Jellyfin plays after reading the node records.

Without a shared store, the server's own copy decides at 30 minutes. `SaveProgress` and
`saveWatch` lock lifecycle rows in session order. `SaveProgress` skips busy rows and
retries their progress on the next sweep. The sweep also saves node media for
each page of unheld sessions in one query.

### Limits

- A play whose progress time is unknown is never ended for lack of it: its row predates
  these rules and nothing has saved one since, or its start could not be recorded. The
  contact rules still apply.
- A player that needs no media for 31 minutes loses its session although its viewer may
  still be playing, if its position does not count either: it plays faster than three times
  real time, sends no reports, or its runtime is unknown or shorter than the media. An
  HLS play that buffered that far ahead does too. A native client's next report answers
  `410 playback_session_ended`, and it leaves playback; the viewer starts it again.
- A client that reports a steadily advancing position without playing keeps a
  single-response play, and its stream slot, until the end of the file, or longer if it
  jumps back and goes on. It need not have fetched any media. Such a play holds no
  transcode slot. A progressive remux whose
  response has stopped sending is closed by its write timeout.
- Progress that restarts just as the 31 minutes pass can lose to the end, until the next
  sweep saves it.
- Admission counts local copies (`activeCountLocked`, #305). After four minutes
  without local progress, the sweep reads shared progress in batches of up to
  256 plays. This keeps the slot when another server relays the media. Missing or delayed
  saves and failed reads can still leave a copy behind. A play no server holds uses
  no stream slot, and its reports can keep it that way after a restart.
- A remux that is open when its play ends is stopped. An open direct or Audiobookshelf
  response that is sending nothing is closed by its write timeout
  (`httpstream.StallWindow`), and new requests are refused.
- If an end cannot stop its attempt but still records the play as stopped, a copy still
  in contact elsewhere stays until that contact stops or the attempt expires. That
  predates these rules.
- A server from before these rules saves no progress time, so while servers of both
  versions run, a newer server can end a play only the older one is serving. An older
  server's sweep can also save contact as progress. That delays an idle play's end, but
  it also makes an unknown progress time known, so the play can then end for lack of
  progress. A node from before these rules records every playback response, playlists
  included, as media.

## Ending a session

Every end goes through the admin history writer with a reason (`stopped`,
`terminated`, `expired`, `aborted`, `replaced`). For native sessions the end first
stops the attempt row and claims its finalization lease, so only one caller runs the
non-idempotent writers (watch history, provider events). The admin history row and the
lifecycle's stop commit in one transaction (`RecordEnd`): the first end sets the reason
and `lifecycle_seq`, later ends record that reason, and only the first is announced,
with the history entry as stored. A teardown the client recovers from (an encoder
exit) is not an end: it records its stretch and announces nothing.

### Watch Party guests

A guest without an account plays under the host's account with the profile ID
`guest:<guest id>` and no login session. Whether such a stream may run is decided by
the party, in SQL (`watchtogether.GuestStreamAuthoritySQL`), on every media request,
progress report and replan.

`watch_together_guest_streams` has a row for each start. The row is written before the
session exists, gets the session ID before the attempt is saved, and has no foreign keys:
when the host's account or the file is deleted, it is the only record of a session whose
stream token still has to be refused. `revoked_at` takes the authority for good.
`ended_at` closes the row, only after the attempt is stopped or gone and Redis has
confirmed the deny marker.

Everything that starts or ends a guest's stream holds an advisory lock on the guest. A
start revokes the earlier stream when it reserves its row, then takes the lock, ends what
is already revoked, and only then asks for a stream of the host's account. An older start
that resumes late finds its own row revoked and never asks. So two starts of one guest
cannot compete for the host's last stream. A waiting start keeps a slot that replans
share, so each server lets one start per guest wait and answers `503` to any more.

Until its session is bound, a start needs the host connected and watching at every check.
Only a bound stream plays on for two minutes after the host stopped.

Every end is committed to the database first: the seat, the room, the setting, the
permission or the host's login. Each API server sweeps every two seconds: it ends the
seats of ended rooms, revokes streams that lost their authority, and ends the open rows
that are revoked or whose attempt is over. A server that stops halfway through an end
leaves a row the next sweep picks up. An administrator's end of a guest's session ends the
seat first; otherwise the guest's player would start again.

Known limits:

- While Redis is unreachable, only the API server that ended a guest's stream is sure to
  know. A proxy can go on delivering that stream, also to a guest who was removed, until
  Redis returns and holds the marker. API servers refuse the stream from the database.
- A stream token is signed, not encrypted. A guest who decodes theirs can read the host's
  numeric account ID. The ID opens nothing.

## Sessions no server holds

A purge of a live row is not an end: the client may continue on another server.
`StartLifecycleSweep` runs every 15 seconds on each API server while a live row exists
([work queue polling](work-queue-polling.md)). It selects only rows it
can act on now: live lifecycle rows no server has synced for 45 seconds, whose attempt
was stopped, whose native or Jellyfin play has made no progress for 31 minutes (a
native one only when its last accepted sample was not a pause), or
whose last activity is past their grace. A play that turns out to go on, or whose end
cannot be recorded, can stay a candidate. So the sweep takes up to 100 candidates at a time in session id order, each
time after the last one it handled, and starts over after the last page. Ids never
change, so no play can keep it from the others. For each one this server does not hold:

- A native session with a live attempt ends once its client and its media have been
  idle for 5 minutes while playing or 30 minutes while paused. Anything a node served
  counts as activity; media is also remembered on the lifecycle row. Unless its last
  accepted sample was a pause, it also ends after 31 minutes without progress, however
  often its client reports (`ExpireStalled`, above). The idle claim stops the attempt only
  while no progress has landed since the cutoff (`ExpireIdleAttempt`, under the row
  lock `ApplyProgress` takes), and only a session it ended loses its stream tokens.
- A native session whose attempt is stopped but unfinalized is finalized once its
  lease is free; one whose attempt is finalized or gone is ended from the lifecycle row.
- A Jellyfin session ends through the shared compatibility expiry claim
  (`ClaimNativeSessionExpiry`), which re-checks under its lock the play's progress,
  after 31 minutes without any, or else the play row's activity. Media from a node counts.
  For an idle copy, the claim checks shared progress over the idle window or one
  minute, whichever is longer, to cover periodic saves during buffered playback.
  A pause on another server gets the session manager’s default 30-minute grace.
  After a resume the claim allows one minute for the next progress save.
  A locked lifecycle row defers the claim. Without recent progress or a
  state change, contact decides.
  Servers holding the same upstream session keep their local copy when the claim
  fails. The usual stream limits still apply. When a play moves to a different
  upstream session, the old one can expire without retiring the new binding.
  During a rolling upgrade, an older replica can still retire the play from
  the grant timestamp alone, and its expiry hook can retire a play that moved
  to another upstream session, because it hides the play by ID without
  checking the binding.
- An Audiobookshelf session ends after 24 hours without a holder.
- An Audiobookshelf reported play ends 90 seconds after its last report. Closing its
  row is the claim, made only while no report has arrived since the cutoff, so a play
  whose report lands after the sweep looked goes on. The history row takes the row's
  position and the listening its reports credited. A row already closed (an end whose
  history write failed, a sign-out, the stale-row cleaner) ends from what it holds.

A Jellyfin copy that saw no progress records no end, because it cannot tell whether
another server holds the copy that took the play's reports; a Jellyfin play that ends
before reporting any progress is therefore ended by the sweep, as `expired`.

An end the sweep makes records history from the row the session stored when it
started, at the last position the attempt knows; a play whose media file left the
catalog is recorded without the item and duration only the file gave.

A native session that expires while idle, paused or stalled records its play in history.
If it never reported progress, expiry leaves the resume point alone. Startup can
read that position before another device finishes the item and save the attempt
afterward. Attempt creation therefore cannot date the position.

The attempt store stamps each accepted sample with `accepted_at` after locking
the attempt. Replays return the original stamp. A replan does not change it, and
a paused client that repeats its position keeps the earlier stamp.
The stop receipt copies the stamp to `accepted_sample_at` so another server can
finish an interrupted expiry. A sample from before stamping began
can fill a missing position. It cannot replace an existing position because
its order is unknown. Its session ID and the Unix epoch identify its own
write if a later threshold change makes the play complete.

Heartbeats and expiry recovery write the resume point and file hints together.
Both stores compare the original acceptance time with the time of the saved
position (`resume_at` in Postgres, `resume_at_ns` in SQLite). A later seek wins
even if the earlier sample is retried or recovered last. A history reset can
raise `updated_at` to keep the play visible without changing that comparison.
Writers that replace progress without supplying an ordering time invalidate the
old sample. Those rows use `updated_at` as a fallback. SQLite compares fractional
dates when available and keeps an existing position on a whole second tie.
The upgrade that added the ordering time set it to the upgrade time on rows
whose `updated_at` was ahead of the clock. Otherwise such a row would refuse
every new sample until the clock passed its date.

A delayed heartbeat or expiry that reaches the watched threshold still marks
the item watched. A start position alone never signals completion. An explicit
stop counts from the last time its session played, which its receipt carries as
`played_at` ([order between sessions](multipart-progress.md#order-between-sessions)).
Resume clears and watched marks use the attempt database clock for
ordering, including when SQLite stores the profile. SQLite reads that
clock before reserving the writer. If another connection committed during
the lookup or the wait for the writer, SQLite releases the writer and
samples again. After five conflicts the operation returns an error without
changing progress.

If credits or settings changed since the heartbeat, a replay or expiry clears
the position only when the session and sample time match. A later rewatch
keeps its position, timestamp and file hints. The same ordering applies when
an expired play marks the remaining episodes of a combined file watched.

Offline updates still compare device event dates. Webhook writes also keep
their original event dates. If the device clock
runs ahead, the resume ordering time stops at the server write time, so
a new native seek can take effect immediately. SQLite uses the attempt
clock here too. The provider reuses a reading across store lookups for events that
predate it.

If the server cannot confirm that expiry committed,
it leaves the write to a retry or the lifecycle sweep. Writing the local
copy as a fresh stop could otherwise prevent recovery of a newer seek.
If it cannot read the attempt at all, nothing was stopped, and it records
the expiry from the local copy. A play without a lifecycle row has no other
end, so this keeps its history. The local position is dated to the start of
the play, so it never replaces anything saved since.

**Guarantee.** Every session announced by `session.started` (native or Jellyfin) gets
an admin history row with an `end_reason` and `lifecycle_seq` within its idle grace
plus one pass of the sweep after its last activity, while at least one API server runs.
A pass is one sweep interval per 100 candidates, so a larger backlog (a server dying
with many sessions) drains over the following sweeps.
When the history write of an end the sweep makes from the start row fails, the
session stays live and the failure counts as activity: a session selected by its
idleness is tried again after another grace instead of every 15 seconds. The row is
recorded once the cause is fixed.
Lifecycle events themselves are at most once.

## Paused timeout

A native session left paused longer than
`playback.paused_session_timeout_minutes` (default 15, `0` off, read live
through a per-server cache that keeps a value for a minute) is ended, so an
abandoned pause stops holding a stream slot and its transcode. The no-progress end
(above) leaves a session whose last accepted sample was a pause to this timeout,
so the setting and the exemptions below decide how long it lasts. A server that
has not read the setting successfully yet ends nothing, rather than apply the
default an administrator may have turned off. The same sweep
runs it on every API server (`playback_paused_timeout.go`). The attempt's
24-hour lifetime bounds it: a value near the 1440-minute maximum may not fire
before the attempt expires, and the existing expiry then ends the session.

- **Eligible.** A native lifecycle row in `paused` since at least the timeout
  ago, by the database's clock. Its live attempt last accepted a paused sample
  and accepted one within `PausedStreamSlotGrace` (2 minutes): the client
  still reports, so the idle expiry above is not the one to end it. Exempt:
  an attempt whose `output.current_sink` is `cast_receiver` (the sender keeps
  a Cast play going without the viewer), a session that is a member of an open
  Watch Together room (`runtime->'members'`, phase `lobby` or `playing`; a runtime
  whose `members` is not an object lists nobody), and an audio-only effective
  file (`MediaFile.IsAudioOnly`, resolved in Go because it depends on the
  probe). The pause starts when a sample or a confirmed pause
  turns the lifecycle row paused; later paused samples, and seeks while paused, do not restart it.
- **Ownership.** A session this server holds, or one no server has synced for
  45 seconds, is this server's to end. One another server synced recently is
  left to that server's sweep, which ends it from its own copy; the candidate
  query leaves it out by passing the ids this server holds.
- **Paging.** Candidates come oldest pause first in pages of 100, at most
  three pages a sweep, continuing on the next sweep from where the last one
  stopped (keyset on the lifecycle row's `updated_at` and session id) and
  starting over once a page comes back short. Rows the sweep reads and leaves,
  an audio-only file or one it cannot read, therefore never keep eligible
  sessions behind them.
- **Claim.** `ExpirePausedAttempt` locks the attempt row (the lock
  `ApplyProgress` takes), requiring a paused last sample, then reads the
  lifecycle row in a second statement, whose snapshot is taken after the lock
  is held, and requires it to have said paused for the whole timeout. Both
  statements check the selection again: the first that the client accepted a
  sample within `PausedStreamSlotGrace` and that the attempt's sink is not
  `cast_receiver`, the second that no open Watch Together room lists the
  session. Only then does it stop the attempt under `pausedTimeoutStopID`.
  A resume that commits first, or while the claim waits on the lock, keeps
  the session live. A single `UPDATE` that joined the lifecycle row would read that row as
  of the statement's start under `READ COMMITTED`, and could end a session
  that resumed and paused again while it waited.
- **End.** The claim's winner denies the session's stream tokens and finishes
  the end like any stopped attempt (`finishInterruptedNativeEnd`): it tears
  down the copy it holds, or records history from the attempt row. The end
  reason is `expired`. The provider event is a pause marked `SessionEnded`, or
  a stop when the play had already completed. When finishing leaves the copy
  held here (another caller holds the finalization lease, or the writers
  failed), the copy and its live row are dropped at once without history, so
  its transcode and slot go now; the sweep's stopped-attempt recovery above
  then finishes the end from the row under the same lease, once.
- **Stale copies.** Another server claims a session only once no server has
  synced it for 45 seconds, so a holder whose sync stalled can still hold a
  paused copy. Each sweep, a server reads the attempts of the native sessions
  it holds in one query and, for each one stopped under `pausedTimeoutStopID`,
  first finishes the end from its copy when nobody has
  (`finishInterruptedNativeEnd`, so the writers run only under the
  finalization lease), then drops the copy and its live row. This runs even
  while the timeout reads zero, since another server may have claimed before
  the setting changed. Copies stopped by other ends keep their own paths.
- **Resume race.** A resume reaches the server with the client's next report.
  The web player reports on its video element's `play` and `pause` events;
  the native clients report every 10 seconds, so a viewer who resumes within
  one report interval of the timeout can still be ended and sees the
  paused-timeout notice, with the position kept.
- **Answers.** Progress, replan and the control-ticket mint answer `410`:
  `playback_session_paused_timeout` when the attempt's durable client features
  list `paused_timeout_v1` (attempt-sticky), `playback_session_ended`
  otherwise, so every client leaves. Media keeps the deny marker's
  `410 playback_session_ended`. No socket frame announces the end.
  [Protocol v3 §6.3](playback-protocol-v3.md) is the client contract.

## Listing

The native session list (`ReadAdminPlaybackSessions`) joins the lifecycle row: `is_paused`
and `lifecycle_seq` come from it together, ended sessions are excluded, and a native
session whose attempt is live but that no server has a live row for is listed from its
start row at the attempt's position. An open Audiobookshelf reported play is listed the
same way, at its row's position. The events socket's `sessions` subscribe snapshot
and `sessions.replaced` frames carry no rows; monitors re-read this list, as
[the realtime API](../realtime-api.md) describes.

A Watch Party guest's session is listed for administrators under the host's account, with
`watch_party_guest` and the guest's name. The household's list leaves it out, and the
host's own credential does not open it.

`worker.SessionSyncRowJSON` renders a session exactly as a sync stores its row, so a
start event and the start row read through `jsonb_populate_record` match the live list.
