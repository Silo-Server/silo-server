# Restart-resilient playback (TR-lease)

How Silo keeps playback alive across a server restart, reconnect, or partial
stream — and how the design arrived at **TR-lease** (token-carried
reconstruction + a server-side session-deny marker for revocation).

> **Status: both halves are implemented.** Token-carried reconstruction shipped
> first; the session-deny marker now ships alongside it. The Redis key
> `silo:streamauth:<session_id>` carries a TTL equal to the stream token
> lifetime (`playback.MaxTokenTTL`, 24h) and is written by a user stop, by
> session expiry and stream abort, and by admin stop and terminate. The
> API checks it before it serves or reconstructs a session (the
> `loadTranscodeServeSession` and `LoadOrReconstructSession` callers, which
> cover the stream and subtitle handlers), and the proxy checks it on every
> token-verified serve. A transcode node reads neither Redis nor tokens: every
> relay that signs a request to it checks the marker first, and the API's
> resolve checks it before the node rebuilds a lost session or serves a
> progressive remux. A denied session is never reconstructed. The API
> answers it `410 playback_session_ended` when an administrator, the paused
> timeout or the lack of playback progress ended it, and `404` for any other end, as progress and replan do
> ([Playback API](../playback-api.md#revocation)). When Redis is
> unavailable the check fails open with a rate-limited warning; lookups are
> cached in process for two seconds (§7, lookup cache).

This document is the consolidated design record. It folds together four earlier
working notes so a future engineer can see the full evolution, the options
weighed, the issues raised across review rounds, the variables traded off, and
why the final shape was chosen. The superseded notes were:

- *unified-playback-reconstruct* — the reconstruct core, with the recipe card in Postgres, "RC".
- *token-carried-playback-reconstruct* — the storage evolution, "TR".
- *async-recipe-card-playback* — a monitoring-preserving middle path, "RC-async".
- *playback-reconstruct-options-comparison* — the goals/options matrix.

Paths are repository-relative; assume the repository root is the cwd.

---

## 1. The problem

Before this work, a missing in-memory playback session was a `404`. A server
restart (deploy, crash, OOM) wiped the in-memory session map, so every in-flight
stream died: the client's next manifest/segment/byte-range request hit a session
that no longer existed and playback stopped hard. The same gap appeared on any
front-end that had never held the session (horizontal scale) and on a dedicated
transcode node reboot.

Core priorities for the fix (from the repo guidelines): **performance first,
reliability first, predictable behavior under load and during failures**. The
hot path (per-segment serve) must stay off central/Postgres; bytes must stay
offloaded to nodes; correctness and robustness win over convenience.

---

## 2. The core insight: reconstruct, don't rehydrate

A missing session is a **reconstruct trigger, not a 404**. The client always
re-requests the next chunk after an outage, and its request already states where
it is (an HTTP `Range`, a `?seek=`, or a `seg_NNNNN` number). So the server
rebuilds the session just-in-time from two things:

1. a small **durable descriptor** (identity, ownership, and the byte-affecting
   encode parameters — the "recipe"), and
2. the **position the client supplies** on the triggering request.

Nothing live is serialized (no ffmpeg process, context, channels, or log sink).
This is the contribution of the reconstruct core ("RC"), which also unified the native and
Jellyfin-compat paths behind one `playback.TranscodeManager` so the
card-lifetime rules, the reconstruct concurrency cap, and the node-affinity rule
live in exactly one place. The reconstruct skeleton —
`LoadOrReconstructSession`, `ReconstructSession` / `ReconstructTranscode`, the
single-flight + `reconstructSem` cap that paces the post-restart thundering
herd, `RegisterReconstructed`, the `CloseProcess`/`Close` split — is the
foundation every later option reused. **It was kept; only the descriptor storage
and the revocation model evolved.**

The six routes that must survive a restart:

| # | Route | Tier | How it is rebuilt |
|---|-------|:----:|-------------------|
| 1 | native direct | 1 | client `Range` re-serve; descriptor = identity |
| 2 | native remux | 1 | re-spawn ffmpeg at `?seek`; descriptor = id + audio |
| 3 | native transcode | 2 | rebuild `Session` + ffmpeg seeked to the requested segment; descriptor = full encode opts |
| 4 | jellycompat direct | 1 | compat store + `Range` re-serve |
| 5 | jellycompat remux | 1 | compat store + `?seek` |
| 6 | jellycompat transcode | 2 | compat store + shared-manager reconstruct |

Tier 1 = stateless re-serve (client re-supplies position). Tier 2 = rebuild
ffmpeg. Routes 4–6 always retain a durable central compat store
(`jellycompat_playback_sessions`): third-party Jellyfin clients cannot
round-trip a native descriptor, so the compat layer keeps the full
`PlaybackSession` (route + media source resolved before native reconstruct
runs).

---

## 3. The two axes the options differ on

Every option is a point on a 2-D grid: **where the descriptor lives** (vertical)
× **how revocation is bounded** (horizontal).

```text
                    AUTHORITY / REVOCATION MODEL  ----------------------->
                    re-resolve at      long token       short TTL +
                    reconstruct        (24h, expire)    refresh checkpoint
  D  central        +----------------+----------------+----------------+
  E  Postgres row   |  RC            |   (n/a)        |  RC-async      |
  S                 +----------------+----------------+----------------+
  C  client/node-   |   (n/a)        |  TR-24h        |  TR + re-mint  |
  R  carried token  |                |                |                |
  I                 +----------------+----------------+----------------+
  P
  T  top row    = descriptor stays central (node serves bytes but cannot
     |            self-reconstruct → node-restart gap)
     | bottom   = recipe travels to the node (node self-sufficient, no central record)
```

**TR-lease is a fourth point off this grid:** bottom row (token-carried, 24h),
but the revocation column is replaced by a *server-side deny marker* — on an
admin kill, central would write a per-session deny to Redis that the node
enforces by withholding bytes. Revocation is decoupled from the token TTL and
needs no client refresh. (An earlier iteration polled and re-resolved every
stream on a timer; that was cut to the event-driven session-deny — see §7 and
the §8 design note.)

> **Status: implemented.** The deny-marker column describes the shipped
> behavior. A stop, expiry, abort, or admin terminate writes
> `silo:streamauth:<session_id>`, and the node withholds bytes on the next
> serve rather than waiting out the 24h token TTL.

---

## 4. Goals weighed

| ID | Goal |
|----|------|
| G1 | Hot path (per-segment serve) stays off central/Postgres |
| G2 | Bytes offloaded to nodes (served from disk, signature-verified, never central) |
| G3 | Restart resiliency across all 6 routes |
| G4 | Two-factor ownership (auth caller + ownership rebind; refuse `userID==0`/mismatch) |
| G5 | Revocation latency (how fast a banned user / pulled access stops playing) |
| G6 | Single-box: zero external store required for reconstruction |
| G7 | Restart runway (descriptor stays valid longer than the outage) |
| G8 | Multi-front-end / verify-anywhere (no integrated-transcode split-brain) |
| G9 | Observability — durable, identity-rich active-stream record |
| G10 | Low operational surface (tables, migrations, stores, endpoints) |
| G11 | Node-restart recovery |
| G12 | No new client coordination required |
| G13 | Small signing-key blast radius |
| G14 | Cleanup correctness (never wipe a live session's segment dir) |

A note on G9 (observability): the *live* "who is streaming now" view does **not**
depend on the descriptor strategy. A proxy calls its node-session tracker
(`internal/nodesessions/tracker.go`) on every serve, a transcode node keeps the
same records, and both report them to the API every second
([transcode nodes](transcode-nodes.md#reports)), tied to actual byte-serving (so a non-cooperative client or replayed token still shows
up) and surviving a central restart. Neither makes a request wait on the
report: a serve changes the node's own count at once, and the next report
carries it. The first report that no longer lists a session makes the API
delete its record. G9 scores only the *durable, identity-rich*
(who + what + recipe) slice on top of that.

---

## 5. The options, and the comparison

Legend: ✓ meets · ✓\* minor asterisk · ~ partial · ✗ fails · ✓✓ best-in-class

| Goal | `main` | RC | TR-24h | TR + re-mint | RC-async | **TR-lease** |
|------|:------:|:-------:|:------:|:------------:|:--------:|:------------:|
| G1 hot path free of central DB | ✓ | ✓\* | ✓ | ✓ | ✓ | ✓ |
| G2 bytes offloaded | ✓ | ✓ | ✓✓ | ✓✓ | ✓✓ | ✓✓ |
| G3 restart resiliency (6/6) | ✗ | ✓ | ✓ | ✓ | ✓ | ✓ |
| G4 two-factor ownership | ✓ | ✓ | ~ | ~ | ~ | ✓~ |
| G5 revocation latency | ~ | ~ | ✗ (≤24h) | ✓ (≤TTL) | ✓✓ | ✓✓ |
| G6 single-box, no external store | ✓ | ✗ | ✓✓ | ~ | ~ | ~ |
| G7 restart runway | n/a | ✓ (30m) | ✓✓ (24h) | ~ | ~ | ✓✓ (24h) |
| G8 multi-front-end | ✗ | ~ | ✓~ | ✓~ | ✓~ | ✓~ |
| G9 durable identity-rich record | ✗ | ✓✓ | ✗ | ✗ | ✓ | ~ |
| G10 low operational surface | ✓✓ | ~ | ✓ | ~ | ✗ | ~ |
| G11 node-restart recovery | ✗ | ✗ | ✓ | ✓ | ✓ | ✓ |
| G12 no new client coordination | ✓ | ✓ | ✓ | ✗ | ✗ | ✓ |
| G13 small signing-key blast radius | ✓ | ✓ | ✗ | ✗ | ✗ | ✗ |
| G14 cleanup correctness | ✓ | ✓✓ | ~ | ~ | ~ | ~ |

The table records the comparison as it was made. G13 has since been fixed for
nodes (§9).

The TTL/revocation strategies head-to-head. The session-deny row is the shipped
behavior — see §7.

| Strategy | Revocation latency | Restart runway | Client refresh? | Central on refresh? |
|----------|--------------------|----------------|-----------------|---------------------|
| Re-resolve at reconstruct (RC) | on reconstruct; node hop ≤24h | 30 min | no | only on reconstruct |
| Leave 24h, expire only (TR-24h) | up to 24h | 24h | no | never |
| Short TTL + refresh + denylist (RC-async / TR item B) | ≤~5 min | ~90 s grace | **yes** | every ~3.5 min/session |
| 24h token + session-deny marker (TR-lease — **shipped**) | stop, expiry, abort, or admin kill cuts node bytes on the next serve; passive ban = next-play / ≤24h | 24h | **no** | one cached Redis GET per session per 2s window on the serve path; one write per revocation event |

---

## 6. Why each non-final option was set aside

- **RC (the recipe card in Postgres).** Correct and the basis of
  everything here, but it couples reconstruction to a shared per-session Postgres
  store: a write on every start, per audio/quality change, and a ≤1/min refresh,
  with resilience tied to the DB being reachable. It does not give the single-box
  zero-dependency property, and the node hop's 24h token stays unrevocable
  anyway. RC's reconstruct *core* was kept; its *storage* was the thing to evolve.

- **TR-24h (token-carried, leave the token to expire).** Wins the single-box case
  (zero external dependency) and removes the per-start DB write, but revocation is
  bounded by *nothing tighter than the 24h token TTL* on the node path — a banned
  user keeps node-served direct/remux for up to 24h. This is actually the
  *status quo* for the node path even before this work (the proxy verifies by signature
  alone, no DB), so TR-24h only adds identity claims to the token without
  improving revocation. Not acceptable as the endpoint.

- **TR + re-mint (short TTL + authenticated playlist refresh + denylist), and
  RC-async (the same revocation idea but keeping an async-written Postgres mirror
  for observability).** Both bound revocation to ~5 min by having the client
  refetch a stable `RequireAuth` playlist that re-checks access and re-mints
  short-lived segment URLs. The cost: a **hard client-coordination requirement**
  (silo-android / silo-apple / Jellyfin clients must implement the refresh flow),
  a shrunken restart runway (~90 s grace instead of 30 min — if central is down
  past the grace, playback stalls), and a new authenticated re-mint transport
  that does not exist on the supported proxy/node topology. RC-async additionally
  keeps a write pipeline + denylist + the central row (the highest operational
  surface of all). They solved revocation by pushing work onto the client and
  shortening the runway — the opposite of the reliability priorities.

The open item across TR and RC-async was always **revocation enforcement** ("item
B"): bounding revocation needs *either* a per-segment token check on the hot path
*or* an authenticated re-mint checkpoint the client drives. TR-lease removes that
dilemma.

---

## 7. TR-lease: the chosen design

TR-lease keeps TR's 24h token (so the restart runway is untouched and no client
refresh flow is needed) and adds a server-side **session-deny marker** for the
one revocation case the node path cannot otherwise cover — no client
participation, no steady-state cost.

**Reconstruction (token-carried).** The signed stream token *is* the durable
descriptor. Its claims carry the full byte-affecting recipe plus `uid/pid/mfid`
ownership lookup keys. A front-end that lost its in-memory session rebuilds
ffmpeg from the token the client re-presents — no shared per-session store, zero
external dependency for reconstruction on a single box. `HWAccel`/`HWDevice` are
deliberately *not* carried; they are re-resolved from live config so an operator
config change applies to reconstructed sessions too. The admin pages still name
an encoder. The session takes the encoder from its live row (or, after a clean
shutdown, its start row) if no replan has replaced that row's plan. The name
holds for a transcode that kept running on a node. A rebuild on this server
replaces that name with the chosen encoder. A node transcode that was replanned
and then rebuilt twice shows no encoder. A node that also restarts and picks
another encoder does not report the change, so the old name stays. Under
`hw_accel=auto` a
reconstruct walks the same fallback as a fresh start (GPU decode and encode, CPU
decode with GPU encode, then software) in the existing output directory: a
failed attempt that has a successor stops only its process, and a slow process
is kept. A recipe that recorded CPU decode starts at the CPU-decode stage.
Under an explicit hardware backend a reconstruct has no fallback order, with
one exception. The recipe may come from hardware whose GPU decodes the source,
so when this GPU's decoder rejects it (FFmpeg's `Hardware is lacking required
capabilities` from NVDEC, its AV1 decoder's `doesn't support hardware
accelerated AV1 decoding`, or `Impossible to convert between the formats
supported by the filter`, which a QSV or VAAPI graph prints when no GPU decoder
took the source; any filter-format failure with that line counts) a
reconstruct that decoded on the GPU without tone mapping moves to CPU decode
with GPU encode, then software, in the same directory. A tone-mapped recipe
names its executor in its filter graph, so it gets no such retry.
FFmpeg is stopped as soon as it prints the AV1 line, because that decoder has
no software path and would otherwise read the whole input before exiting.
Ownership re-binds to the live authenticated caller and refuses `userID==0` /
mismatch — the token's `uid`
is never trusted alone (a leaked URL is useless without the owner's auth session
on the native path).

<a id="control-requests-after-a-restart"></a>
**Control requests after a restart.** A control ticket or handshake carries no
stream token, and it can be the only request that reaches the API when a proxy
serves the media or the player already holds the whole file. To recover those
sessions, the API stores a session recipe in Redis for every native session when
its plan commits (`playback_session_recipe.go`) and restores a **control-only
copy** (`Session.ControlOnly`) of the owner's session from it. The deny marker must
be absent, and a live attempt of the same account and profile must still name the
recipe's plan. The copy takes its position and pause state from the attempt's last
accepted sample.

A control-only copy serves the control connection and the player's progress
reports. The server keeps it apart from the sessions it plays
(`internal/playback/control_copy.go`):

- Media requests, replans, start replays and stream-limit checks do not see it: they
  behave as they would without the copy, so a media request still needs a stream
  token, or a header-authenticated session, to rebuild the session. That rebuild
  replaces the copy and keeps its control connection, position and pause state. If
  the rebuild fails, the copy returns.
- It holds no stream slot, runs no transcode and is not synced as a live session.
  Idle cleanup drops the copy without ending the play unless the player's control
  connection is open and the player has said hello. If the session is removed
  another way while the connection is open (for example, when a rebuilt session is
  dropped as stale), the control connection's 15-second check restores a copy as
  long as the attempt is live. The [lifecycle sweep](playback-lifecycle.md) ends an
  idle or stalled play as it does for any play that no server holds.
- A stop on another server does not remove the copy immediately, so every control
  ticket and handshake admitted through a control-only copy checks the durable
  attempt last, and the sweep drops the copy once the attempt has stopped.
- The administrator session lists look up its control connection in Redis, where the
  server holding that connection records whether the player has said hello. Pause,
  resume and message stay available, and an open administrator page is told to
  refresh once a player starts or stops taking commands. The record also decides for a session that has a
  live row, because a newer connection on another server can have replaced the one
  the row knows. Without a record, the row decides.
- A play that ends on a server holding only a copy is recorded in play history from
  its durable attempt, never from the copy, which may have missed a replan or
  progress handled by another server.

Without Redis, no recipe is stored, and control requests still rely on a media
request to rebuild the session.

**Revocation (session-deny marker).**

> **Status: implemented** (`internal/playback/streamdeny.go`). The marker, the
> write on every session-ending event, and the node-side check all ship.

The revocation surface was deliberately
kept to the *one* case the offloaded topology cannot otherwise cover, rather than
a periodic re-check of every stream. Every event that ends a session — a user
stop, session expiry, a stream abort, and an admin stop or terminate
— writes `silo:streamauth:<session_id> = deny` with a TTL equal to the stream
token lifetime (`playback.MaxTokenTTL`, 24h). The API reads it before it serves
or reconstructs a session (a Redis GET, sub-ms, cached in process; see the
lookup cache below). A proxy reads no Redis: it reconciles the sessions it
serves with the API about once a second
([revocation sync](proxy-nodes.md#revocation-sync)) and answers `410` with no
media bytes for a denied one. A transcode node reads no Redis either: every relay that signs a
request to it checks the marker first, and the API's resolve checks it before
the node rebuilds a session ([transcode nodes](transcode-nodes.md#relays)). The
token routes on the proxy and transcode node send a plain-text body; the proxy's media-grant
routes send JSON with the `playback_session_ended` code. The API answers `410
playback_session_ended` only for a session an administrator, the paused
timeout or the lack of playback progress ended, and `404` for any other end ([Playback API](../playback-api.md#revocation)). Enforcement is
**byte-withholding, not client cooperation** — a revoked client that ignores the
410 keeps hitting a wall.

Why this would be sufficient, and what it deliberately does *not* do:

- **New playback is already blocked at central** — `/playback/start` is
  `RequireAuth` + access check, so a ban/scope change always takes effect on the
  next play, everywhere, with no marker needed.
- **Cooperative clients already stop** — central holds the realtime WebSocket and
  can drop it + send a stop on a ban.
- **The only thing needing a hard node-side cut** is the *explicit, session-scoped
  admin kill* of a *non-cooperative* client holding a valid token on a
  node-served direct/remux stream (no producer to kill). That is exactly what the
  session-deny marker covers, for the next request and, as described below,
  for the response already in flight.
- **Not covered (accepted limitation):** a *passive* ban or *partial* access
  change (lost one library, lowered rating) does NOT hard-revoke an
  already-running, non-cooperative node stream. It is enforced at next play and
  otherwise bounded by the ≤24h token. Closing this would require either a
  periodic re-resolver (a poll over every active stream — rejected as constant
  DB load for a rare case) or per-content deny enumeration; both were judged not
  worth the machinery for a self-hosted server. A user-scoped deny was rejected
  too: it over-blocks content the viewer still legitimately has access to.
  The periodic check of login sessions below is not that re-resolver: it is
  one query per process every 30 seconds, asks only whether a login session
  is still signed in, and resolves no access.

**Responses already in flight.** The marker is read when a request arrives. A
direct-play response can be one request for the rest of the file, and a
progressive remux always is, so neither meets the marker again. Each process
that serves media therefore keeps a registry of the responses it is still
writing (`playback.OpenStreams`), keyed by playback session and transport id.
A deny ends the registered responses of its id: the write is interrupted, and
the response ends short of its declared length (or without its final chunk),
which a player reads as a network error. Its retry meets the marker.

- The server that writes the marker ends its own responses in the same call.
- A proxy ends its responses for a denied id when its
  [revocation sync](proxy-nodes.md#revocation-sync) reports it, within about
  a second.
- Every other API server rereads the markers of the ids it has open
  responses for every two seconds, in one `MGET` per 512 ids, and ends the
  denied ones, so its responses outlive a deny by about two seconds. A process
  with no open response reads nothing. Its next request for the session is
  refused once its cached answer lapses (two seconds at most).
- A request that passed its entry check just before the deny landed registers
  after the cut. The registry remembers a cut for 30 seconds and ends such a
  response as it registers.
- A response relayed from a transcode node is registered by the relay, which
  is where the client's connection ends. The proxy registers its direct-play
  and progressive remux responses and every body it relays; the API registers
  its native and Jellyfin-compatible direct-play and progressive remux
  responses. HLS segments served by the API are short and are refused at
  their next request.
- A response that a login session's own credential authorized is also
  registered under that login session. That is the native API stream route
  when the request carries an access token, and the proxy's `/stream/v3`
  routes. No other response is: one a stream token or a signed stream
  reference authorized (the proxy's token routes, a Cast receiver), one an
  API key authorized, and every Jellyfin-compatible response, whose
  credential is a Jellyfin session and not a login session. When login sessions of an account
  end, an event on `silo:admin` makes each process check the login sessions
  behind that account's open responses again and end the responses of those
  that are gone. A session that stays signed in keeps its streams. The event
  is `user_sessions_revoked` when the account is signed out (everywhere, or
  everywhere but the session that changed the password) and
  `login_sessions_ended` when single sessions end: a sign-out, a session the
  account or an administrator ends, the end of a View as user, an ownership
  transfer. The second event exists because the first also empties the
  account's cached Jellyfin-compatible sessions and the cached Insights tabs.
  A login session that only expires, or that an app key change ends,
  publishes neither.
- As the safety net under those events, each process also asks every 30
  seconds, in one query, whether the login sessions behind its open responses
  are still signed in (not revoked, not expired, and the account's own), and
  ends the responses of those that are not. That covers an event that never
  arrived, a check that failed when it did, and the sessions that publish
  none. A process with no such response open asks nothing, and a query that
  fails ends nothing.
- Without Redis there is no marker: only a revoked login session ends a
  response in flight.

**Lookup cache.** Each process caches a "not denied" answer per id for two
seconds. That bounds Redis load to one GET per session per window, and is the
longest a deny written on another server can lag on a process that has just
checked the same session. HLS segments are two seconds long by default, so
most segment requests read Redis; a GET is sub-millisecond.

- A lookup that failed is kept as "not denied" for the same two seconds, so a
  broken Redis costs one attempt per id per window.
- A denial is final, so a process that wrote or read one keeps it for the token
  lifetime and refuses the session without asking Redis again. Past 8,192
  entries it keeps new denials for 32 seconds only.
- The cache is swept of expired answers once it holds 1,024, and past 16,384
  it stops caching "not denied" answers for ids it does not hold.

**Fail-open on absence.** The normal case is *no* marker, which serves; a Redis
error or a lookup past the one-second wait also serves, with a warning logged
at most once a minute; only a present deny withholds bytes. The read itself runs
for up to 30 seconds, so a marker that arrives after the wait refuses the next
request, and one read per session is in flight at a time. The recheck of open
responses has the same 30 seconds. A proxy's revocation sync and relay permits,
and a transcode move, need the answer and wait up to five; a proxy that gave up
still gets the answer at a later sync. This is a deliberate
reliability-first choice: availability over revocation latency. A deployment
without Redis keeps the token TTL as its only bound.

**A stop while Redis stalls.** The server that ends a session refuses it at
once. The stop waits up to two seconds for the marker, and the write is retried for
up to 30, through a graceful shutdown too. Until it lands, the other servers
can serve the session.

**A marker that never lands.** The server can die before its write does. The end
is still in PostgreSQL: a native stop is recorded on its attempt row, or, if that
write fails, an administrator's end on its lifecycle row. So every API server
compares recent ends with their markers every 15 seconds
(`playback_stop_markers.go`): stopped native attempts, and native and Jellyfin
plays an administrator ended. For each missing marker it refuses the session and writes
the marker again. While Redis cannot be read, it refuses them from the database
alone. One pass refuses at most the newest 4,096 and writes at most 512. Once
those are written, the next pass takes older ones; while Redis fails, it takes the
same ones again. A pass covers the ends since the last one that found every
marker; the first pass after a start covers a token's whole life.

Three gaps remain:

- A Jellyfin play that an administrator ended is found only if its end reached
  the admin history. One ended before it made any progress records none.
- Markers that Redis loses after a complete pass come back only when an API
  server restarts.
- While Redis cannot be read, a proxy's revocation sync still fails, so only the
  API servers refuse these sessions.

**Why this shape.** It keeps token-carried reconstruction's single-box and
verify-anywhere properties and adds revocation with no client coordination (G12)
and essentially no steady-state cost — the marker is written only on a
session-ending event, or when one is found missing, and the periodic reads are
each API server's two-second recheck of the markers behind its open responses,
which reads nothing while none is open, and its 15-second look at recent stops. It is, in effect, **TR-24 plus a single
session-scoped kill switch**.

---

## 8. What was implemented, and where

Both halves ship. **Commit 1** is token-carried reconstruction; **commit 2** is
the session-deny marker, which landed as `playback.StreamDeny`
(`internal/playback/streamdeny.go`) rather than a separate `internal/streamauth`
package.

**Commit 1 — token-carried reconstruction; retire `transcode_recipes`. (shipped)**
- `streamtoken.Claims` gains the recipe + `uid/pid/mfid`
  (`internal/streamtoken/token.go`).
- `playback.RecipeCard` projects to/from claims (`ToClaims` /
  `RecipeCardFromClaims`); the `Reconstruct*` front door takes the decoded recipe
  instead of reading Postgres (`internal/playback/recipecard.go`,
  `transcode_manager.go`).
- Native serve URLs carry the token as `?st=`; the manifest rewriter already
  appends `RawQuery` to segment URIs, so segments inherit it with no route change
  (`internal/api/handlers/playback.go`, `stream.go`). The integrated server is
  hit directly, so the query-stripping-proxy concern that motivates a path
  segment does not apply there; the proxy/node path keeps the token in the URL
  path as before. Later, HLS URLs moved the token into the path too
  (`/playback/transcode/{sid}/st/{st}/master.m3u8`, `transcodeManifestURL`):
  repeated on every segment line, the ~1 KB token pushed long titles' playlists
  past the 4 MiB a Roku accepts. Relative URIs inherit the path, so segments
  still carry it; `?st=` HLS URLs keep working, and an attempt that listed
  `hls_variable_substitution_v1` still gets one, since its playlist names the
  token once. So does an attempt whose output `sink_type` is `cast`: the Cast
  sender signs sidecar subtitle URLs with the token from the plan URL's query.
- Jellycompat folds the recipe into its durable compat store
  (`PlaybackSession.Recipe`) since Jellyfin clients cannot round-trip a native
  token (`internal/jellycompat/...`).
- Segment-dir cleanup switches from the card index to in-memory liveness (live
  map + in-flight reconstruct set + age past the max token TTL); a dedicated node
  removes dirs older than the max token TTL at start and hourly, sparing its
  live jobs (`internal/playback/transcode_cleanup.go`, `transcode_manager.go`,
  `internal/transcodenode/server.go`).
- `PostgresRecipeStore`, the `RecipeStore` interface, and the unmerged
  `transcode_recipes` migration are deleted.

**Commit 2 — session-deny marker. (shipped)**

- `playback.StreamDeny` (`internal/playback/streamdeny.go`): a deny-only Redis
  store — `Deny(sessionID)` writes `silo:streamauth:<session_id>` with a TTL of
  `MaxTokenTTL`, and `Denied(sessionID)` is a fail-open reader with a ~2s
  in-process cache of "not denied" answers and a one-second wait. No poller, no allow-leases,
  no access re-resolver. A nil `*StreamDeny` (no Redis configured) is a no-op.
- The write happens on every session-ending event: user stop
  (`stopPlaybackSessionWithResult`, `finishStopV2`), session expiry
  and stream abort (`markAttemptStoppedServerSide`), and admin stop
  (`endPlaybackSessionAuthority` once the player confirms the stop command, or
  the `endSessionForAdmin` fallback in
  `internal/api/handlers/admin_playback_control.go` when it does not) and
  terminate (`internal/api/handlers/admin_playback_terminate.go`). The abort path
  writes the marker as well as deleting the recipe card.
- The API check runs before a serve or a reconstruct:
  `loadTranscodeServeSession` for the transcode manifest and segment routes, and
  the stream and subtitle handlers (`HandleStream`, `handleSubtitle`,
  `SubtitleFonts`). No reconstruct is attempted on a hit. It answers
  `410 playback_session_ended` when the session's attempt row records an
  administrator's, the paused timeout's or a no-progress stop for the requesting account (and
  its profile, when the request selects one and the attempt has one), and
  `404` otherwise (`writeDeniedPlaybackSession`), which lets a player resuming
  an expired session start over instead of leaving; whether it does is up to
  the client. A failed attempt read answers
  a retryable `503`. A request authorized only by the plan URL's `st`
  reference is refused before these handlers run, by
  `RequireStreamReferenceAuth`, and answers `410` for every
  end ([Playback API](../playback-api.md#revocation)).
- The node guards: `internal/proxy/server.go` consults the same marker on every
  token-verified serve and answers a plain-text `410` with no media bytes. A
  transcode node reads no marker: every relay that signs a request to it checks
  the marker first, and the API's resolve checks it before the node rebuilds a
  lost session or serves a progressive remux (`internal/nodecontrol`).
- `nodesessions.SessionInfo` carries the numeric ownership keys
  (`auth_user_id`/`profile_id`/`media_file_id`), populated by the proxy from the
  verified token and by a transcode node from its start request or the API's
  resolution, to enrich the live admin "active streams" view (who/what, not
  just session id) — see §10 monitoring.
- A single integrated box still stops through the producer-kill + session
  removal; the marker additionally stops a still-valid token from reconstructing
  the session there.

> Design note: an earlier iteration added a central
> *revalidator* that re-resolved access for every active stream every ~2 min and
> wrote allow/deny leases. It was dropped in favour of the event-driven
> session-deny above: the poll re-derived, at a constant all-streams DB cost,
> signals the
> system already emits (new playback is gated at `/playback/start`; admin kill is
> an explicit event), and its only unique coverage — sub-24h *passive* revocation
> of an in-flight node stream — was judged not worth the machinery (see §7).

---

## 9. Issues raised across review, and their disposition

From two adversarial review rounds on the reconstruct core and the storage
evolution:

- **Integrated-transcode split-brain across front-ends (P-1 / A).** The
  `SessionManager` + reconstruct single-flight are per-process and the descriptor
  carries no owning-node id, so without sticky affinity two front-ends can run
  divergent ffmpeg. **Disposition: deferred (owner-identity claim).** Supported
  topology is dedicated `MODE=transcode` nodes (routed via `tnode`, no
  split-brain) + single-box / LB-session-affinity integrated transcode. The
  caveat is documented, not silently assumed.
- **24h node-path token is unrevocable (P-2). Fixed.** The session-deny marker
  (§7–§8) lets a stop, expiry, abort, or explicit admin kill cut node bytes on
  the next serve. Passive bans and partial access changes are still bounded by
  next-play + the ≤24h token; only the session-scoped events write a marker.
- **Dedicated transcode-node restart (P-3 / tr-10). Fixed for both paths.**
  *Native:* the proxy forwards the verified stream token to the transcode node
  (`X-Silo-Stream-Token`); on a manifest/segment miss the node passes it unread
  to the API's resolve, which verifies it and answers the recipe and a source
  grant, and the node self-reconstructs ffmpeg seeked to the requested segment —
  single-flighted and concurrency-capped exactly like the integrated
  reconstruct. *Jellycompat:* the node-hop token is server-minted and *could* carry the
  recipe like native, but it deliberately does not — the recipe is mutated in
  place under a stable session id (a Jellyfin audio/subtitle switch can arrive as
  a `/Sessions/Playing/Progress` report that restarts ffmpeg without re-minting
  the client's token), and a third-party Jellyfin client cannot be driven to
  refresh a stale token, so a token *snapshot* could reconstruct a stale
  rendition. Central instead writes the recipe to a shared Redis recipe store
  (`internal/noderecipe`) keyed by upstream session id and overwrites it on every
  switch, and the API's resolve answers the node with the *current* recipe on the
  reconstruct miss; the node holds no Redis or database. A node restart does not wipe
  segment dirs: the startup and hourly sweeps remove only dirs older than
  `MaxTokenTTL` that no live job owns, so reconstruct serves any surviving
  segments and re-transcodes from the requested segment otherwise. See §10 for the
  full rationale (and why this is *not* a token-carryable case).
- **`userID==0` tolerance / "auth optional" (P-5).** Reconstruct hard-rejects
  `userID==0` and a card whose session id does not match the URL.
- **Mutable recipe under a stable id (D).** A parameter change re-mints a new
  manifest + token and the client reloads, so the common case self-heals. The
  only residual is a restart *during* the brief switch transition with a prior
  token in flight: it reconstructs the prior *rendition* (access is re-resolved,
  only the rendition can be stale). TTL-bounded, self-healing on reload; minor,
  accepted.
- **Cleanup liveness (F / tr-9).** Each process owns its `TranscodeDir`, so the
  liveness signal is the in-process live map + the in-flight reconstruct set +
  age-past-max-TTL; a dir is reaped only when absent from both and older than any
  surviving token. No cross-process enumeration-failure mode for the supported
  topology.
- **Signing-key blast radius (E / tr-7, G13). Fixed for nodes.** No node holds
  `JWTSecret`, so a compromised node cannot forge a native login. The stream
  tokens clients present to a proxy's token routes are signed with an Ed25519
  key only the API servers hold: a proxy can check one but not mint it
  ([stream tokens](proxy-nodes.md#stream-tokens)). A `/stream/v3` request
  carries the viewer's own API access token instead, so whoever controls a proxy
  can replay the access tokens sent to it and call the API as those viewers
  ([residual risk](proxy-nodes.md#known-limits-and-residual-risk)). A transcode node verifies no
  token and passes the one it receives to the API's resolve. The API signs its
  calls to a node with that node's own key
  ([worker authentication](worker-http-protocol.md#authentication)). What a stolen
  node key still allows is listed for [proxies](proxy-nodes.md#what-a-proxy-key-allows)
  and [transcode nodes](transcode-nodes.md#security-properties). On the API servers
  `JWTSecret` still signs both native logins and the HS256 stream tokens for media
  they serve themselves.

---

## 10. Residuals and follow-ups

- **Revocation of an in-flight node stream (passive cases).** The session-deny
  marker (§7–§8) hard-cuts a stopped, expired, aborted, or admin-killed session
  on the node's next serve. A *passive* ban or partial access change writes no
  marker, so it does not cut an already-running, non-cooperative node-served
  stream: it is enforced at next play and otherwise bounded by the ≤24h token.
  Closing that would need a per-content deny enumeration on the access-change
  event, or accepting it. See §7.
- **Monitoring.** Two distinct questions:
  - *Live "who is watching what right now"* — covered. Every node serve writes a
    record to the Redis tracker (`silo:sessions:*`), now enriched with
    `auth_user_id` / `media_file_id` from the verified token, so the admin
    active-streams view answers who/what/where, tied to real byte-serving and
    surviving a central restart. Integrated (no-node) sessions show in central's
    in-memory session list.
  - *Durable historical/audit ("who watched what last week")* — NOT provided by
    this subsystem (the stored session recipe expires with the session, by
    design — G9 was the deliberate trade for token-carried reconstruction). That
    history lives in the separate watch-progress / scrobble system.
- **Multiple viewers on one stream token.** The token is per playback session, so
  a shared/leaked stream URL lets several clients pull bytes under one session id.
  They **collapse to a single entry** in the tracker (one `sid`) — monitoring
  cannot distinguish or count them — and the session-deny marker cuts them as a
  group, not individually. Detecting/limiting this needs a per-account
  concurrency cap or per-device session ids (device binding); deferred. Do not bind to client IP
  (mobile / CGNAT).
- **Token in logs (tr-1).** Keep the `?st=` token and path tokens out of
  request loggers. The native logger omits the query and redacts secret path
  parameters (`token`, `secret`, and the HLS routes' `st`); it finds the `st` segment by
  path shape too, so a request no route matched is redacted as well. The jellycompat logger masks credential-named query keys
  (`logredact.SanitizeQuery`); jellycompat stream tokens travel in the path of
  node routes, not in requests that logger sees. A Jellyfin `PlaySessionId`
  authorizes its play's media requests on its own, so the jellycompat loggers
  mask it as a query key and as the `{playlistId}` segment of HLS paths, and
  other jellycompat log lines record a truncated SHA-256 of it instead. The
  signature only stops a forged or altered token: anyone who reads a logged
  token can replay it until it expires (24h at most), so log retention is an
  exposure of its own.
- **Owner-identity (A).** Required before multi-front-end *integrated* transcode
  without sticky affinity; defines owner election, self-URL discovery, a
  peer-forward endpoint, and failover.
- **Node-side reconstruct (P-3). Done** for native (token-forwarded) and
  jellycompat (Redis recipe handoff via `internal/noderecipe`: central writes the
  recipe at remote-transcode start, and the API's resolve answers the node with
  it on a reconstruct miss; the node holds no Redis). Residual: a rebuild that needs
  the stored recipe (jellycompat, a header-authenticated session, a moved
  transport) depends on the recipe key surviving (24h TTL, ≥ token lifetime).
  - *Why a server-side store and not the token here (the real rationale).* It is
    tempting to delete `internal/noderecipe` and let the jellycompat node-hop
    token carry the recipe like native — the token is server-minted and opaque to
    the Jellyfin client (it follows it only as a redirect target), so it *could*.
    That does **not** work, and the reason is **not** the often-stated "a Jellyfin
    client can't round-trip a token." The reason is that the recipe is **mutated
    in place under a stable session id**: a Jellyfin audio/subtitle switch can
    arrive as a `/Sessions/Playing/Progress` report
    (`restartCompatTranscodeForAudioSelection`) that restarts ffmpeg in place
    **without re-minting the client's token**. A third-party Jellyfin client
    cannot be driven to refresh the now-stale token — its VOD/`ENDLIST` manifest
    is fetched once, and the compat WebSocket (`NewSocketHandlerWithUserData`)
    runs Jellyfin's KeepAlive and pushes `UserDataChanged` but has no
    server-to-client command to force a manifest re-fetch. A
    token is a snapshot at mint time, so after such a switch it would reconstruct
    the **stale** rendition (old audio/subtitle) until the client happens to
    re-fetch the manifest (e.g. on a seek), which for a VOD stream may be never.
    Because the node also cannot reach Postgres (where the authoritative compat
    recipe lives), the only way the node rebuilds the *current* recipe is a
    node-reachable, server-authoritative store that central overwrites on every
    switch — i.e. `internal/noderecipe`. Native has no equivalent path: every
    native audio switch re-mints the manifest + token, so the native client's
    token is never stale, which is exactly why native needs no such store. The
    store is **load-bearing, not redundant**.
- **Key split (E).** Asymmetric signing and per-node keys mean a node cannot
  forge a login or a stream token. A compromised proxy can still replay the
  access tokens viewers send it (§9). Native logins and the stream tokens
  the API serves itself still share `JWTSecret`.

---

## 11. Preconditions

- **Persistent `TranscodeDir` (recommended).** With persistence, reconstruct
  serves surviving segments; with an ephemeral dir it re-transcodes from the
  descriptor (which survives a wiped dir). A transcode node *restart* rebuilds
  the same way, from the forwarded token or the stored recipe while it still
  exists (P-3, §13).
- **Re-transcode of one segment beats the buffer runway** on worst-case hardware
  (software decode, subtitle burn-in). Measure.
- **Client retry/backoff exists.** Clients retry segment/manifest GETs on
  5xx/connection error and reconnect the WebSocket. The token rides the URL, so no
  extra client logic is needed to carry it; a client that does not retry sees the
  failed request as fatal.

---

## 12. Diagrams

The `mermaid` blocks render in GitHub / VS Code / most Markdown viewers; the
ASCII blocks render anywhere.

### 12.1 Topology — where state lives

> Everything in the diagram is shipped: the `silo:streamauth:<session_id> = deny`
> marker, the "Admin Stop/Terminate → write session-deny marker" arrow (stop,
> expiry, and abort write it too), the node's "deny GET", the tracker
> (`silo:sessions:*`), and the recipe handoff.

```text
                         ┌─────────────────────── CENTRAL (mode=integrated/api) ───────────────────────┐
   Client                │  RequireAuth  /playback/start  /playback/{sid}/replan  (mint token)         │
  (web / android /       │  native serve: /playback/transcode/{sid}/st/{st}/…        /stream/{sid}?st=  │
   apple / jellyfin)     │  Admin Stop/Terminate → write session-deny marker (event, not a timer)      │
                         └───────────┬──────────────────────────┬───────────────────────┬──────────────┘
                                     │ Postgres                  │ Redis                 │
                                     ▼                           ▼                       │ (multi-node only)
                         ┌───────────────────────┐   ┌──────────────────────────┐       ▼
                         │ catalog / access       │   │ silo:sessions:*  (tracker)│  ┌────────────────────────┐
                         │ jellycompat_playback_  │   │ silo:streamauth:<sid>     │  │ Proxy node (mode=proxy) │
                         │   sessions (compat      │   │   = deny  (session kill)  │◀─│ verifyToken + deny GET  │
                         │   store, carries Recipe)│   └──────────────────────────┘  │ serves direct/remux     │
                         └───────────────────────┘                ▲                  │ proxies transcode ──────┼──▶ Transcode node
   ✗ NO transcode_recipes table                                   │ node-local GET   └────────────────────────┘    (mode=transcode)
                                                                  └── sub-ms, off Postgres                          ffmpeg /transcode/{sid}/…
```

Descriptor location by route (the core change):

| route family | descriptor (how it reconstructs) | revocation |
|--------------|----------------------------------|------------|
| native (1–3) | the signed token the client re-presents | producer-kill (integrated) + deny marker (API and node); ≤24h token for a passive ban |
| jellycompat (4–6) | `jellycompat_playback_sessions.data.Recipe` (token can't round-trip) | transcode and remux: producer-kill + retired compat row (API, §12.7); deny marker (node and proxy), the only revocation for direct play; ≤24h token for a passive ban |
| ~~all~~ | ~~`transcode_recipes` Postgres row~~ — removed | — |

### 12.2 Where the token rides

```text
NATIVE  (HLS → path segment, so relative segment URIs inherit it; direct → query param)
   manifest : GET /playback/transcode/{sid}/st/<JWT>/master.m3u8
   segment  : GET /playback/transcode/{sid}/st/<JWT>/segment/seg_00042.m4s   ← relative URI resolved by the player
   direct   : GET /stream/{sid}?st=<JWT>
   (an attempt that listed hls_variable_substitution_v1, or whose output sink_type is cast,
    keeps ?st= on its HLS URL, and an older
    ?st= HLS URL still works: its manifest echoes RawQuery onto every segment URI)

PROXY/NODE  (capability URL → path segment; survives a query-stripping hop)
   GET {proxy}/stream/transcode/{JWT}/master.m3u8     → relative segment URIs inherit {JWT}
   GET {proxy}/stream/direct/{JWT}     GET {proxy}/stream/remux/{JWT}

JELLYCOMPAT  → recipe is NOT in the token; it lives in the compat store.
              the path token is used only for the node hop.
```

### 12.3 Normal playback — native, integrated box (no nodes)

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Central server (integrated)
    participant PG as Postgres (access)
    Note over C,S: start — the plan decides this is a transcode
    C->>S: POST /playback/start  (RequireAuth, protocol_version 3)
    S->>PG: resolve file + access
    S->>S: PlanPlaybackV3 → delivery = server_transcode_hls
    S->>S: StartTranscode (ffmpeg) + RegisterTranscodeSession
    S->>S: card = NewRecipeCard(opts); token = Sign(card.ToClaims(), 24h)
    S-->>C: 201  playback_plan.stream.url = /playback/transcode/{sid}/st/TOKEN/master.m3u8
    Note over C,S: hot path — NO Postgres, NO lease (live session in memory)
    C->>S: GET .../st/TOKEN/master.m3u8
    S->>S: LoadOrReconstructSession → live hit → BuildPlaybackManifest (relative segment URIs)
    S-->>C: manifest
    loop every segment
        C->>S: GET .../st/TOKEN/segment/seg_N.m4s
        S->>S: live session → GetSegment → ServeFile
        S-->>C: bytes
    end
```

A client that listed `hls_variable_substitution_v1` gets
`/playback/transcode/{sid}/master.m3u8?st=TOKEN` instead; its media playlist
defines the token once (`EXT-X-DEFINE`) and each segment URI's `?st=` refers to
that variable. An attempt whose output `sink_type` is `cast` gets the same URL,
so the Cast sender can sign sidecar subtitle URLs with the token in its query.

The hot path touches neither Postgres nor the lease — it is an in-memory map
hit. `st` is verified only to decode a card if reconstruct is needed; a live
session ignores it.

### 12.4 Normal playback — native, multi-node (offloaded)

> The `GET silo:streamauth:{sid}` guard below is shipped. A denied session
> answers `410` with the plain-text body `playback session ended` and no
> media bytes; an absent marker or a
> Redis error serves.

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Central server
    participant N as Proxy node
    participant T as Transcode node
    participant R as Redis
    C->>S: POST /playback/start (RequireAuth, protocol_version 3)
    S->>S: card(full recipe, tnode=T); token = Sign(card.ToClaims())
    S-->>C: playback_plan.stream.url = {N}/stream/transcode/TOKEN/master.m3u8
    loop manifest + segments
        C->>N: GET /stream/transcode/TOKEN/...
        N->>N: verifyToken(TOKEN)
        N->>R: GET silo:streamauth:{sid}   (deny marker, cached)
        alt deny
            N-->>C: 410 (no media bytes)
        else allow / absent
            N--)R: Track silo:sessions:{node}:{sid}  (uid, mfid from claims; queued, not awaited)
            N->>T: proxy /transcode/{sid}/...
            T-->>N: bytes
            N-->>C: bytes
        end
    end
```

The proxy copies `uid`/`mfid` from the verified token into its session tracker —
that is what enriches the live admin "active streams" view (who/what per node).
Neither node holds Redis: each keeps its sessions in memory (a transcode node
filed under the playback identity its start request named) and reports them to
the API every second, which stores them under `silo:sessions:n<id>:`.

### 12.5 Restart → reconstruct (native transcode)

```mermaid
sequenceDiagram
    participant C as Client
    participant S as Central server (just restarted — session map empty)
    Note over S: in-memory session GONE; NO transcode_recipes table to read
    C->>S: GET /playback/transcode/{sid}/st/TOKEN/segment/seg_42.m4s
    S->>S: card = verifiedStreamCardFromToken(st) (verify + decode recipe)
    S->>S: LoadOrReconstructSession → GetSession = NotFound, card != nil
    S->>S: ReconstructSession (re-bind: refuse userID==0 / != card.uid; card.sid == {sid})
    S->>S: ReconstructTranscode(seg=42) → single-flight, mark in-flight, respawn ffmpeg SEEKED to seg 42
    S-->>C: bytes (resumes near where the client was)
```

- direct/remux restart is the same but Tier-1: reconstruct the `Session` from the
  identity token, then `Range` / `?seek` re-serve — no ffmpeg rebuild.
- multi-node restart: the integrated front-end reconstructs only the `Session`
  (to learn `tnode`) and re-proxies; the transcode node keeps serving. If the
  transcode *node* itself reboots, the proxy forwards the stream token
  (`X-Silo-Stream-Token`); the node passes it unread to the API's resolve
  (`POST /api/internal/nodes/self/resolve`), which verifies it, checks the deny
  markers, picks the recipe and grants the source, and the node respawns ffmpeg
  seeked to the requested segment (native path, P-3). A jellycompat session on a
  rebooted node reconstructs too: resolve answers with the recipe central wrote
  to the recipe store (`internal/noderecipe`) at transcode start, since the
  Jellyfin client's token cannot carry it. If the node dies and stays down while the API
  relays a native session, the API moves the transcode to another executor
  instead (see
  [Transcode node lost under the API relay](#transcode-node-lost-under-the-api-relay)).
- cleanup race: a segment dir is reaped only if absent from the live map AND the
  in-flight set AND older than 24h (max token TTL), so a token that can still
  reconstruct never gets its dir wiped.

### 12.6 Auth deny — the session-deny marker

> **Status: implemented.** Both branches ship: the session-ending event writes
> the marker and tears down the realtime lane and the producer, and every serve
> path checks the marker: the API itself, a proxy through its revocation sync,
> a transcode node through the relay that forwards to it and the API's resolve
> when it rebuilds. User stop, session
> expiry, and stream abort write it on the same path as an admin kill.

```mermaid
flowchart TD
    subgraph New["New playback (any topology)"]
        P["/playback/start — RequireAuth + access check"] --> PB{allowed?}
        PB -- no --> PR[refused — ban takes effect at next play]
        PB -- yes --> PM[mint token]
    end
    subgraph Admin["Stop / expiry / abort / admin terminate (event, not a timer)"]
        K[StreamDeny.Deny] --> WD[SET silo:streamauth:session_id = deny<br/>TTL = MaxTokenTTL 24h]
        K --> WS[realtime WS stop + producer teardown]
    end
    subgraph Node["API, relay to a transcode node, resolve — every serve"]
        G[verifyToken OK] --> L{GET silo:streamauth:session_id}
        L -- present deny --> F["no media bytes<br/>API, including its relays: 410, 404 or 503"]
        L -- absent / redis-err --> SV[serve bytes  fail-open]
    end
```

Invariants:
- No steady-state writes: the marker is set only when a session ends, never on a
  timer. The normal serve path finds *no* key and serves.
- Fail-open: absent key, Redis error, or a lookup past its one-second wait →
  serve. The only hard stop is a present deny.
- The integrated box tears the session down with the producer-kill + session
  removal; the marker is what additionally stops a still-valid token from
  reconstructing it, there and on every other replica.
- A deny also ends the direct-play and progressive responses already being
  written for the session, on every API server and proxy (§7).
- Not covered here (by design): a *passive* ban / partial access change of an
  in-flight non-cooperative node stream — enforced at next play, bounded by the
  ≤24h token (§7).

### 12.7 Jellycompat — what differs

```mermaid
sequenceDiagram
    participant J as Jellyfin client
    participant S as Central (jellycompat)
    participant PG as Postgres compat store
    J->>S: negotiate → PlaybackSession{UpstreamSessionID, MediaSources}
    S->>PG: Put (jellycompat_playback_sessions)
    Note over S: transcode start
    S->>S: StartTranscode; recipe = NewRecipeCard(opts)
    S->>PG: Update(ps): TranscodeStarted=true, Recipe=recipe  (same write)
    Note over J,S: restart → reconstruct from the COMPAT STORE, not a token
    J->>S: GET HLS segment
    S->>PG: Get(playSessionID) → ps.Recipe
    S->>S: LoadOrReconstructSession(UpstreamSessionID, card = ps.Recipe) → ReconstructTranscode(*ps.Recipe)
    S-->>J: bytes
```

Jellyfin clients cannot carry a native `?st` token, so the recipe is folded into
the durable compat row (`PlaybackSession.Recipe`, persisted in the `data` JSONB)
and written in the same `Update` that flips `TranscodeStarted`. The node hop
(multi-node jellycompat) still uses a path token exactly like native, and the
node checks the deny marker on that path too.

#### Administrator end

The compat serve paths on the API reconstruct from the row, not from a token, so
the deny marker gates them only where they check it themselves (the relays to a
transcode node, and the direct-play and progressive remux path below), and a
Jellyfin play has no attempt row to stop. An administrator's terminate, or the stop fallback, therefore ends a play
whose stream the server produces through the row. Before it stops the native
session, the admin end path (`endSessionAsAdmin`) has jellycompat set the
play's row `Terminal`, the state the client's own stop and the expiry claim
already set, and close the transcode in jellycompat's own manager. After that:

- A stream, manifest or segment request finds no row and answers `404`. One
  that carries only its `PlaySessionId`, as HLS child requests usually do, is
  refused earlier with `401`: `PlaybackSessionAuth` authenticates it from the
  row.
- A progress report finds no play, answers `204`, and rebuilds nothing.
- An in-flight progressive remux is aborted through `WatchTransportStop` on
  the replica that stopped the session. One that another replica serves is
  ended by that replica's two-second recheck of the deny marker.

Which plays this ends is decided by the row's `UpstreamPlayMethod`
(`adminEndRetiresPlay`):

- `transcode` and `remux` are retired.
- `direct` keeps its row, and the deny marker of its upstream session ends
  it. Retiring the row would let a `Static=true` client start a new play
  under a new session ID that no marker covers. The deny ends the direct-play
  response in flight on either surface (§7, responses already in flight).
  The play's next request would rebuild the session under the same ID: a
  proxy node refuses it on the marker, and so does the API's own
  direct-play and progressive remux path (`HandleVideoStream`), which checks
  the marker before it reuses the play's upstream session and answers `410`.
  Without that check the API would serve the request, register the response
  and cut it again, for as long as the marker lives.
- Only an administrator's end leaves a routable play on a denied upstream
  session. An upstream session that *expires* is denied too, but its play
  was ended by nobody: the client was silent for a while. The expiry retires
  the play, so the refusal above never meets it. With a database the shared
  store's expiry claim retires the row in the transaction that lets the
  session expire (`ClaimNativeSessionExpiry`). The expiry hook
  (`ExpireUpstreamSession`) evicts a stale binding if the play moved.
  The next request loads the new binding. If the cache still records
  which binding the claim retired, the hook keeps a non-routable copy
  for the owner's final report. A concurrent cache update or a reset
  of the generation maps can clear that record before the hook runs.
  In that case the final report depends on reading the retired row from
  Postgres. Memory-only plays become terminal locally.
  For a retired play, a `Static=true` request starts a new one. A request
  that names the retired play answers `404`, on which the client negotiates
  again. Left routable, an expired play would be refused at every attempt,
  because a `Static=true` request that names no play is matched to the same
  row again.
- A request that switches play method or version starts a new upstream
  session, as before.
- The method is the row's current one. A play that switched method is judged
  by the stream it serves now; a switch already stopped the old upstream
  session and attached a new one, so an end for the old ID finds no row.
- A client whose transcode or remux play was retired can still ask for the
  file with `Static=true`. That starts a new direct play under a new session
  ID, as the method switch did before for a play that was not retired.

The retirement is one statement keyed on the upstream session and the play
method, so it works from a replica that does not hold the session and does not
depend on Redis. A row is retired only by a write that checks it still names
this upstream session with a retired method: a play that another replica has
moved to a new upstream session, or to direct play, matches nothing and stays
routable, whatever a stale cached copy says. When the statement matches
nothing and the replica's cached copy owes the row earlier writes, those are
sent through the store's update path and the statement runs once more; in
between, the row can be routable under the ended session. A cached copy is
hidden without a row write in two cases only: the play never reached
Postgres, or the statement or that replay failed. A write
that fails is retried with backoff (`scheduleCompatAdminEndRetry`); until it
lands, the play is hidden only on the replica that received the end, and only
if that replica had a copy of the row; without one, that terminate answers
`404`. A copy hidden by a failure keeps the writes it owes the row. If the row
never received the upstream session because its attach failed in the same
outage, the retry replays those writes and retires the row in one transaction
(`retireHiddenCopy`). Before that retry, a request that was already past its
lookup can still update the hidden copy by play ID; that loads the row over
the copy and commits the owed attach, so the row is routable under the ended
session until the retry retires it. When the end lands on a replica that does
not hold the session:

- The terminate succeeds. An administrator's stop command does not reach this
  path there: it looks the session up first and answers `404`.
- The holder serves the play's HLS from its cached row until it next reads the
  row. It tries every `compatCacheRevalidationInterval` (5 seconds), and a
  read that fails keeps the cached row until the next try.
- The holder's idle session copy and transcode stay until the stale-session
  sweep reaps the copy, which closes both. The sweep waits out the session's
  idle window: `DefaultActiveSessionGrace`, or the longer window of a paused
  play, of a play still inside `StartupSessionGrace`, or of a session whose
  media another node serves (`remoteTransportIdleGrace`). The play is then
  recorded as expired, not as ended by an administrator.
- A progressive remux response already in flight on the holder counts as an
  active transport, which the sweep skips. It runs until the response ends.

#### Transcode node lost mid-stream

A Jellyfin client fetches a VOD playlist once, never replans, and the protocol
has no server-to-client command that makes it fetch new URLs. When the transcode
node of a remote jellycompat transcode dies and stays down, the transcode moves
to another executor under the same transport id and every client URL keeps
working (`internal/jellycompat/transcode_failover.go`):

- **Trigger.** A relay could not reach the node (`nodepool.IsConnectFailure`:
  refused, unroutable, dial timeout, failed name lookup; through a proxy also a
  hung node, `nodepool.ErrNodeNotAnswering` from `transcodeproxy.DoNode`). A
  node that answers, even with an error, is alive; its answer is relayed and
  nothing moves, except that a `401` is answered as the node being
  unavailable. A node the relay cannot sign for moves nothing either (see
  **Node refusals** below).
- **Move.** Central resolves a new executor with the session's frozen recipe
  requirements (the tone-map mode it runs, audio and HEVC capabilities; this
  process only when it can run that tone-map mode and audio downmix), the dead node and any node
  the same request already failed on excluded, and without changing the egress
  the client sees: an API-egress
  transcode may move to another node or to this process, a proxy-egress one only
  to another transcode node behind the same proxy. Under the session lifecycle
  lock, and only while the transport still runs on the dead node, it first
  swaps the compat row's recipe and route to the new executor, then rewrites the
  `noderecipe` record to name the new node (or deletes it for a local move), then
  the upstream session. A failed record write puts the compat row back. Moves
  are single-flighted per session. A move skips an ended play, and a stop
  deletes the record under the same lock, so a stop that races a move still
  leaves no record behind.
- **Two API servers.** The lock and the single-flight are per process, so two
  API servers that both hold the play can each run a move. The durable compat
  store's update is a compare-and-swap on the shared row, and it settles the
  race: the server whose swap loses leaves the record alone, points its own
  upstream session at the winner's executor, and relays there.
- **Rebuild.** Nothing is started eagerly. The new node rebuilds the transcode
  from the rewritten record on the next request, seeked to the requested
  segment, exactly as after its own restart; a local move goes through the
  ordinary compat reconstruction from `PlaybackSession.Recipe`.
- **API egress.** The API relay that hit the dead node runs the move and serves
  the same request from the new executor.
- **Proxy egress.** The proxy holds no session state, no Redis and cannot plan,
  so when it cannot reach the node for a transport whose token carries no
  recipe, it asks the API for a new [relay permit](proxy-nodes.md#issuing-a-permit)
  naming the nodes it could not reach (`failed_nodes`). The API that answers
  publishes `transcode_move_requested` (`noderecipe.MoveRequest`) on
  `silo:transcode-move`, follows the record until it names another node
  (bounded at 7 seconds), and answers a permit for that node; the move leaves
  out every listed node. The API process that owns the session
  (`FindByUpstreamSessionID` is process-local) runs the move; other processes
  ignore the request. For every such transport the proxy asks for a fresh
  permit every 5 seconds, and the API names the node the record names then, so
  later moves are followed too and a proxy that starts after a move never
  relays to the old node once it answers again. Native tokens carry their
  recipe; the proxy does not follow them, because native clients replan.
- **Old node.** Central asks the dead node to release the transport in the
  background (a stop with `fence=0`), in case it is only unreachable from the
  relay (for example, a split between the proxy and the node). A release leaves
  the transport id rebuildable on that node, so a later move back to it works.
  The record naming the new node is written at commit, before this release
  starts. A release deletes no record, and a node never touches the recipe
  store, so that record stays. The release names no start, so the node ends
  the job it holds when the release arrives, or a rebuild that publishes while
  the release waits for the transport's lifecycle lock (that rebuild resolved
  before the move committed); a job a start publishes while it waits stays.
  A release that arrives after a later move put the transport back on the
  released node and its job was already running there (rebuilt, or the old
  job reused) still ends that job; the record still names that node, so the
  next request rebuilds it.
- **Card binding.** The record binds the node it names by its row id, the one
  the core's resolve checks. A start writes the id of the node it started on,
  not the play's routing assignment, which is recorded only after the start
  succeeds and can still name the previous executor or none.

Limits: the moved route lives in the owning API process, like any compat
session; a proxy-egress transcode whose proxy has no other usable transcode node
fails until the client starts again; the API relay does not use the hung-node
watch yet, so a hung node moves an API-egress transcode only once its
connections fail.

### 12.8 Hot-path cost per request

A deny GET is at most one Redis round trip per session per ~2s window on each
replica; inside that window it is a map hit:

| request | Postgres | Redis | central CPU | reconstruct |
|---------|----------|-------|-------------|-------------|
| native segment, live, integrated | — | ≤1 deny GET / 2s | map hit | — |
| native segment, live, node | — | 1 track + ≤1 deny GET / 2s | — | — |
| native segment, after restart, integrated | — | ≤1 deny GET / 2s | verify JWT + ffmpeg respawn (once, single-flight) | yes |
| jellycompat segment, live | — | track + ≤1 deny GET / 2s | map hit | — |
| jellycompat segment, after restart | 1 Get (compat row) | track + ≤1 deny GET / 2s | respawn | yes |
| stop / expiry / abort / admin terminate (event, not per-request) | — | 1 SET deny | one write | — |

---

## 13. Restart-resiliency behavior matrix (role × path)

The observable reconstruction behavior of every playback path under a restart of
each server role. **✅** = the path reconstructs and resumes on the client's next
request; **—** = the path never executes on that role (nothing to reconstruct);
**⚠️** = reconstructs only while a stated precondition holds.

| path | integrated restart | proxy-node restart | transcode-node restart |
|------|--------------------|--------------------|------------------------|
| native · direct | ✅ rebuild `Session` from `?st` token → `Range` re-serve | ✅ stateless re-serve from `claims.MediaPath` | — not served on a transcode node |
| native · remux | ✅ token + `?seek`, or relay/reconstruct remote HLS | ✅ stateless per-request pipe or HLS relay | ✅ for remote HLS, using the same recipe carrier as native transcode |
| native · transcode | ✅ token (full recipe) → respawn ffmpeg seeked to segment | ✅ same-node restart + token forward | ✅ self-contained — token is recipe-complete |
| native · header-authenticated (any method) | ⚠️ API-origin transports: rebuild `Session` from the API's Redis recovery card for the authenticated owner, while the card exists and the durable attempt still names its plan; then as the token rows | ✅ proxy grant (`authorized_media_origins_v1`) | ✅ node recipe under the transport id |
| jellycompat · direct | ✅ re-resolve from durable compat row → `Range` re-serve | ✅ stateless re-serve from token `MediaPath` | — |
| jellycompat · remux | ✅ compat row + `?seek`, or relay remote HLS | ✅ stateless per-request pipe or HLS relay | ⚠️ for remote HLS, while the shared Redis recipe still exists |
| jellycompat · transcode | ✅ `ReconstructTranscode(*ps.Recipe)` from compat row | ✅ same-node restart + token forward | ⚠️ reconstructs **iff** the shared Redis recipe (`internal/noderecipe`, ≤24h TTL) still exists; fails closed (404) otherwise |

**What carries the recovery state, per role**

| role | native carrier | jellycompat carrier |
|------|----------------|---------------------|
| integrated | `?st` stream token — identity for direct/remux, full recipe for transcode | durable compat row `PlaybackSession.Recipe` |
| proxy node | self-describing path token, re-derived per request — the proxy holds no per-session state | same path token (identity); the recipe is not needed at the proxy |
| transcode node | forwarded `X-Silo-Stream-Token`, recipe-complete | identity token + Redis `noderecipe` recipe (the Jellyfin token cannot carry it) |

A native attempt that negotiated `header_authenticated_media_v1` has no token on
any URL, so its carriers are all server-side: the API's session recipe
(`noderecipe.NewSessionRecipeStore`, keyed by playback session id), the proxy
grant, and the node recipe. The session recipe is written when a transport
commits, and re-recorded when a sidecar-only replan keeps the transport. Media
requests use it only for a transport served from the API origin, while every
native session stores one for [control requests](#control-requests-after-a-restart).
A user's stop and an abort drop it on the replica that ends the
session; a system teardown that leaves the attempt live keeps it for a
transcode the API runs itself, so the next request rebuilds as a token would.
A local FFmpeg error exit is not a teardown: unless the exit monitor restarts
the transcode on CPU decode, it drops only the dead transcode and keeps the
playback session and its recipe, so the next segment request or replan
rebuilds the transcode, and a client that never returns lets the session
expire. A remote transcode's teardown drops it,
since the node job and node recipe go with it. It is
only a reconstruction aid: the durable v3 attempt row decides whether it may be
used (same plan, same account and selected profile, not expired, not stopped),
and the rebuilt session keeps refusing unauthenticated requests. Without Redis
the session answers `404` after a restart and the client starts a new attempt.

**Reading the matrix**

- **Integrated restarts and restarts of the selected logical proxy node are
  unconditional** for every applicable path but one: an integrated restart of a
  header-authenticated attempt depends on the API's Redis recovery card (the
  ⚠️ in that row). The proxy holds no authoritative
  per-session state — direct/remux are re-served from the token's `MediaPath`,
  transcode is reverse-proxied — and the artifact remains bound to the same
  `stream_nodes.id` across a process restart. A sibling proxy must not consume
  that artifact: failover to another node requires replanning and reminting so
  capacity, group affinity, and the client-visible origin move together. The
  one exception is a transcode node that dies under an API-relayed transcode,
  where the client-visible origin is the API and does not move (see
  [Transcode node lost under the API relay](#transcode-node-lost-under-the-api-relay)).
- **The two direct-play `—` cells are structural, not gaps.** Direct play has no
  executor. Remux is different: progressive remux can run on a proxy, while HLS
  remux can run on a transcode node and leave through either the API relay or a
  proxy according to the committed node-routing assignment.
- **The two jellycompat conditionals (⚠️)** are remote-HLS paths after a
  *transcode-node* restart, and they share one cause. The node-hop token is
  identity-only — not because a Jellyfin client
  cannot round-trip it (the token is server-minted and opaque to the client), but
  because the recipe is mutated in place under a stable session id and a
  third-party Jellyfin client cannot be driven to refresh a stale token, so a
  token snapshot could reconstruct a stale rendition (see §10). The node therefore
  rebuilds from the Redis `noderecipe` entry central overwrites on every switch
  rather than from the token. Native remote HLS has no such dependency: its
  node-hop token is recipe-complete, and every native audio switch re-mints it,
  so the recipe stays current. This is the only native-vs-jellycompat asymmetry
  in reconstruction (see §10).

Each live playback session stores its committed routing workload, executor
kind/node, and egress kind/node separately from the active transcode recipe.
A start or replan prepares a complete legal route before replacing those
fields. Reconstruction keeps using the committed generation's internal node
URL; a reconnect or replan resolves current routing policy again and may retain
the healthy executor while changing only egress. A hard `worker_only`,
`api_only`, or `proxy_only` boundary is never crossed during recovery.

**Out of scope of this matrix** (accepted behaviors, not restart-reconstruction
holes — see §7, §10):

- Passive ban / partial access change of an in-flight node stream — enforced at
  next play, bounded by the ≤24h token, not by reconstruction.
- Integrated transcode behind a non-sticky load balancer can split-brain into
  divergent segment dirs (P-1); safe single-front-end or with LB affinity. Remote
  (node) sessions are immune while their node lives — node affinity routes every
  front-end to the same transcode node. Once the API moves a transcode off a dead
  node (below), the moved route lives only in that API process, so the same
  limit applies to moved sessions.

### Transcode node lost under the API relay

The matrix covers a transcode node that *restarts*. A node that dies and stays
down is a different event: nothing comes back to self-reconstruct, so before
this rule every relayed request for the session failed until the client
replanned. Now, when the API relays a remote HLS transcode (native protocol,
API egress) and cannot reach the session's node, it moves the transcode itself:

- **Trigger.** The relay got no HTTP response: the connection could not be
  opened (refused, unroutable, DNS failure, dial timeout), the node left the
  relay waiting and then did not answer a health probe either (a hung node; see
  [node failure detection](node-failure-detection.md#hung-nodes)), or any
  transport error occurred while the pool already lists the node as unhealthy
  or no longer pools it. A node that answers with an HTTP error is alive; its answer
  is relayed and nothing moves. A dial that failed on this host's own resources
  (out of file descriptors or socket buffers, no local address) says nothing
  about the node and does not count.
- **Mark.** The relay marks the node unhealthy in this process's pool at once
  (`Planner.MarkTranscodeNodeUnreachable`), so neither new sessions nor other
  moves select it. The health checker rechecks it at once and announces it to
  the other API servers; the first recheck or sweep that finds it answering
  clears the mark (see
  [node failure detection](node-failure-detection.md#marking-a-node-unreachable)).
- **Body failure.** If the node hangs after headers, the same liveness watch
  runs only while a body read is pending. It ends that read after two missed
  health probes, or one if the node is already remembered as hung. The relay
  logs the node and playback session and aborts the partial response, so a
  chunked client does not mistake it for a complete one. It cannot move a
  response already sent to the client.
  On the client's next request, the header watch probes the remembered hung
  node at once; one missed probe triggers the move described here.
- **Recipe.** The same recipe the restart paths use: the client's `?st` token
  when it names the session's current transport, otherwise the
  `internal/noderecipe` card stored under the transport id for tokenless
  (header-authenticated) sessions. The API's own session recipe never stands
  in for a token here; a move points the session recipe at the new executor at
  once. Every move to another node,
  whether or not the session's URLs carry a token, writes the node recipe
  naming the new node as soon as the move commits, before the old node is
  released (see **Commit and accounting**): the client keeps presenting the token minted for the node it
  left, and the core's resolve (`nodecontrol.Server.HandleResolve`) binds a
  token to that node only, so the stored card is what lets the new node
  rebuild the transport after its own restart. A move to this API process
  deletes the node recipe instead. With
  neither, nothing moves and the relay answers `502` as before.
- **Executor.** `noderouting.Resolve` with the current policy, restricted to
  API-egress shapes and excluding the dead node: another pooled transcode node
  per the normal selection rules, or this process when policy lets the API
  execute. A hard `worker_only` boundary is still never crossed; with no other
  node, that session's relay keeps failing until the client replans. Candidates
  pass the same capability filter as a fresh start of the session's current v3
  plan (advertised transformation recipe versions and tone-map support), and
  the selected node is re-checked against a fresh inventory; a local move checks
  this process's capabilities the same way. A node is started with the ordinary
  `POST /transcode/start` contract and the same attestations as a fresh start;
  a local move uses `ReconstructTranscode`. An executor that refuses is excluded
  and the next one is tried; one that cannot be reached is also marked
  unhealthy. A tone-map refusal about the source file itself
  (`source_revision_changed`, `source_preflight_rejected`) ends the move, and
  the client gets the documented terminal `422` with
  `X-Silo-Tone-Map-Execution-Error` instead of a `502`.
- **Continuity.** The transport id, the session id, and every client URL stay
  the same. The new executor starts where a reconstruction would
  (`playback.ReconstructResumePoint`): an encoded recipe at the requested
  segment, a copy-video recipe at its recorded start with segment recovery
  seeking forward. A manifest request carries no segment and starts at the
  recorded position.
- **Commit and accounting.** The session's route moves with a compare-and-swap
  on the dead route (`SessionManager.MoveTranscodeExecutor`), taken under the
  session lifecycle lock. A replan reads the route it replaces under that same
  lock, so whichever commits second sees the first: a replan stops the moved
  transport, and a move that loses stops what it started and releases its
  planner reservation. The planner reservation otherwise moves to the new node
  (or is released for a local move), and the dead node's job is asked to stop
  in case it is only unreachable from here; a failed stop is logged as a
  warning, and the node's idle reaper ends a job that still runs. A stored node
  recipe follows the transport to its new node, written at commit, before that
  stop starts, so a session whose URLs carry a token can rebuild on the new
  node while a hung old node delays the stop. A release deletes no card, and a force reload of the old node revokes only the
  cards bound to that node (by its row id, or by its registered URL for a card
  without one), so the new node's card stays. A move never lands on the dead node's row, which an operator may have
  repointed at a replacement process. A candidate that refuses or fails the
  start is released in the background and the card is left as it was. A user
  or admin stop on another
  API replica does not touch this replica's copy of the session, so these
  writes also read the session's stream deny marker, uncached, before and
  after writing. That stop sets the marker before it deletes the card: a write
  that finds the marker skips, and one that finds it only afterwards deletes
  the card itself, because the stop's delete already ran. While Redis stalls,
  the stop can delete the card before its marker lands; a card written then
  serves nothing once it does. A marker that cannot
  be read skips a write but never undoes one. The move also reads the session's
  and the transport's deny markers just before it commits and again before it
  serves from the new executor: a stop that lands while the new node starts
  makes the move stop what it started and answer `410`.
- **Stops, deny checks and refusals.** The API's remote stop deletes the
  transport's node recipe before it tells the node, unless the card names
  another node URL; a release (`ReleaseRemoteTranscode`, used by moves) deletes
  nothing, and a node deletes nothing itself. Every relay that signs a request
  to a transcode node checks the deny marker first. A node's `401`, and a node
  the relay cannot sign for, are answered as the node being unavailable and
  move nothing. [Transcode nodes](transcode-nodes.md) describes all three:
  [recipe lifecycle](transcode-nodes.md#recipe-lifecycle) and
  [relays](transcode-nodes.md#relays).
- **Pacing.** Moves are single-flighted per session
  (`TranscodeManager.RehomeTranscode`), so every request that finds the node
  dead waits on one move, and each remote start holds a `reconstructSem` slot
  like a local reconstruct. A dead node with many sessions is replaced at the
  same pace as a restart wave. A move whose deadline passes stops at once
  rather than counting as another executor's refusal.
- **Per-process scope.** The health mark, the single-flight, the lifecycle lock
  and the moved route all live in one API process. The client's stream token
  still names the dead node, so a session rebuilt from that token after an API
  restart, or served by another API replica without load-balancer affinity,
  can run a second move of the same transport. On one front-end that costs at
  most an encode on the first move's node that nobody fetches, which the
  node's idle reaper ends after 10 minutes; playback continues from the second
  move, or from the old node if it came back. Several API replicas need
  load-balancer affinity for moved sessions, as for integrated transcode
  (P-1). A cluster-wide record of the moved route belongs with multi-front-end
  support (G8).

Out of scope: a session whose media URLs point at a proxy origin keeps the
replan-and-remint rule above, and Jellyfin compatibility relays remote HLS
through its own compat-store recipe, which this path does not rewrite.
