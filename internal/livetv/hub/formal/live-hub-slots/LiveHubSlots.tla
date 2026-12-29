---------------------------- MODULE LiveHubSlots ----------------------------
(***************************************************************************)
(* The live TV hub's slot accounting on one server, and the channel switch *)
(* that releases first, for the sources' stream limits and for a transcode *)
(* node with a job cap.                                                    *)
(*                                                                         *)
(* A viewer is one player's live session. Each channel has at most one     *)
(* ingest at a time; its claim (Owners) is one slot of its source's stream *)
(* limit, and its upstream connection is what that limit is about. A       *)
(* channel whose stream must be transcoded also needs a place on the node  *)
(* once its feed is up. The node counts its transcoders itself and refuses *)
(* one past its cap; what the hub does then is modeled here.               *)
(*                                                                         *)
(* silo-server code each action stands for (internal/livetv/hub):          *)
(*   BeginJoin       Hub.Join is called (a start, or a switch)             *)
(*   JoinStep        one pass of Join's loop under Hub.mu: join a running  *)
(*                   ingest, or claimLocked: wait for an ending one, on a  *)
(*                   switch within one source release first               *)
(*                   (switchWithinSourceLocked), claim, or               *)
(*                   freeSlotLocked: end an unwatched ingest, release      *)
(*                   first, or refuse                                      *)
(*   FinishJoin      finishJoin after the start, up to where the session   *)
(*                   service ends the replaced session (TakeOver)          *)
(*   GiveUp          finishJoin's context ends while the start waits (the  *)
(*                   player picked another channel, or stopped), or the     *)
(*                   started session goes unheard: Abandon                 *)
(*   OpenFeed        run's goroutine: Feeder.Feed opens the connection     *)
(*   TranscodeClaim  runner.startPackager: Packager.Start takes it         *)
(*   TranscodeFull   runner.startPackager: Packager.Start has no place for *)
(*                   it; freeTranscodeLocked waits, ends an unwatched      *)
(*                   conversion, releases first, or the start fails        *)
(*   StartOK         runner.start: the rendition is ready, o.started       *)
(*                   closed                                                *)
(*   StartFail       runner.start: fail -> dropLocked, or feedFailed       *)
(*   FeedFail        run: the feed returned for good after the start       *)
(*   Leave           Hub.Leave -> detachLocked; last viewer starts grace   *)
(*   GraceExpire     startGraceLocked's timer -> endLocked                 *)
(*   EndChannel      Hub.EndChannel -> endLocked                           *)
(*   FeedClosed      run: Feed returns once its context is cancelled       *)
(*   Release         finish, deferred in run: rendition stopped,           *)
(*                   Owners.Release, delete(ending)                        *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Viewers,          \* players, one session each at a time
    Channels,
    Sources,
    SourceOf,         \* [Channels -> Sources]
    Playlist,         \* the playlist sources: a tuner's limit is its device's, a playlist's the administrator's
    Limit,            \* [Sources -> Nat]: stream_limit
    Transcoding,      \* the channels whose stream must be transcoded
    TranscodeLimit,   \* the node's job cap
    MaxJoins,         \* joins in all, to bound the model
    ReleaseAfterFeed, \* the claim is given back after the feed returned (run's defer)
    ReleaseFirst,     \* Join ends the replaced session's ingest at a full limit
    WaitForEnding,    \* Join waits for an ending ingest of its channel or its limit
    ReleaseOnStartFail, \* a failed start gives its claim back
    ReleaseOnce,      \* only run's defer releases; FALSE adds a release in endLocked
    TranscodeEviction,    \* a full node ends an unwatched conversion
    TranscodeReleaseFirst, \* ... and on a switch, the replaced session's channel
    SwitchReleasesFirst,  \* a sole viewer's switch within one source releases first at any limit
    ClaimWaits,           \* a claim waits for a channel of its source still closing, a switch that released first for its old one
    IdleGivesWay          \* a channel of a source nobody watches ends before any claim of the source

None == "none"

VARIABLES
    phase,      \* [Channels -> Phases]
    viewers,    \* [Channels -> SUBSET Viewers]: in.viewers
    claims,     \* SUBSET Channels: Owners' claims
    open,       \* SUBSET Channels: upstream connections open
    watching,   \* [Viewers -> Channels \cup {None}]: the session's attachment
    pc,         \* [Viewers -> join in progress]
    joins,      \* joins so far, all viewers together
    rel,        \* [Channels -> Nat]: releases of the channel's current claim
    enc,        \* SUBSET Channels: transcoders on the node, stopping ones included
    starter,    \* [Channels -> Viewers \cup {None}]: whose join claimed the ingest
    startRep,   \* [Channels -> Channels \cup {None}]: the channel that join replaces
    trel,       \* [Channels -> BOOLEAN]: in.releasedFirst
    refusedSole,      \* ghost: a sole viewer's switch refused without releasing first
    selfConflict,     \* ghost: a claim met this server's own unreleased claim
    switchedAtFull,   \* ghost: a switch that released first ended attached
    refusedUnwatched, \* ghost: a transcode refused while an unwatched ingest had one
    refusedSoleT,     \* ghost: a sole viewer's transcoding switch refused without releasing first
    releasedFirstT,   \* ghost: a start released first to make room on the node
    switchOverlap,    \* ghost: a switch claimed beside its old channel's open connection
    idleOverlap       \* ghost: the sources of claims made beside an open connection of the source that nobody watches

hub == <<phase, viewers, claims, open, watching, pc, joins, rel>>
tvars == <<enc, starter, startRep, trel>>
ghosts == <<refusedSole, selfConflict, switchedAtFull, refusedUnwatched, refusedSoleT, releasedFirstT, switchOverlap, idleOverlap>>
vars == <<hub, tvars, ghosts>>

Phases == {"none", "starting", "running", "grace", "ending", "closing"}
\* wait is the channel a switch that released first waits to close.
Idle == [state |-> "idle", target |-> None, replace |-> None, released |-> FALSE, wait |-> None]

\* An ingest a viewer can join: one that is not ending.
Joinable(c) == phase[c] \in {"starting", "running", "grace"}
SourceCount(s) == Cardinality({d \in claims : SourceOf[d] = s})
SourceFull(c) == SourceCount(SourceOf[c]) >= Limit[SourceOf[c]]
\* A stream of c's source would be freed by ending d.
Frees(d, c) == SourceOf[d] = SourceOf[c]
\* An ingest nobody watches or waits for: in its grace period, or starting
\* with every waiter gone (unwatchedLocked).
Unwatched(d) == phase[d] \in {"starting", "grace"} /\ viewers[d] = {}
\* An unwatched ingest, other than c, with a transcoder.
UnwatchedHolder(d, c) == d # c /\ d \in enc /\ viewers[d] = {} /\ phase[d] \in {"starting", "running", "grace"}
\* The channel c's starter switches from, when ending it would make room on
\* the node: the starter is its only viewer.
TranscodeOld(c) ==
    LET old == startRep[c] IN
    IF old # None /\ old # c /\ old \in enc /\ phase[old] \in {"running", "grace"} /\ viewers[old] = {starter[c]}
    THEN old ELSE None

\* endLocked: the ingest ends; its viewers are detached; its goroutine is
\* cancelled.
EndIngest(c) ==
    /\ phase' = [phase EXCEPT ![c] = "ending"]
    /\ viewers' = [viewers EXCEPT ![c] = {}]
    /\ watching' = [v \in Viewers |-> IF watching[v] = c THEN None ELSE watching[v]]

TypeOK ==
    /\ phase \in [Channels -> Phases]
    /\ viewers \in [Channels -> SUBSET Viewers]
    /\ claims \subseteq Channels
    /\ open \subseteq Channels
    /\ watching \in [Viewers -> Channels \cup {None}]
    /\ joins \in 0..MaxJoins
    /\ rel \in [Channels -> 0..3]
    /\ enc \subseteq Transcoding
    /\ starter \in [Channels -> Viewers \cup {None}]
    /\ startRep \in [Channels -> Channels \cup {None}]
    /\ trel \in [Channels -> BOOLEAN]

Init ==
    /\ phase = [c \in Channels |-> "none"]
    /\ viewers = [c \in Channels |-> {}]
    /\ claims = {}
    /\ open = {}
    /\ watching = [v \in Viewers |-> None]
    /\ pc = [v \in Viewers |-> Idle]
    /\ joins = 0
    /\ rel = [c \in Channels |-> 0]
    /\ enc = {}
    /\ starter = [c \in Channels |-> None]
    /\ startRep = [c \in Channels |-> None]
    /\ trel = [c \in Channels |-> FALSE]
    /\ refusedSole = FALSE
    /\ selfConflict = FALSE
    /\ switchedAtFull = FALSE
    /\ refusedUnwatched = FALSE
    /\ refusedSoleT = FALSE
    /\ releasedFirstT = FALSE
    /\ switchOverlap = FALSE
    /\ idleOverlap = {}

\* A start, or a switch when the viewer watches a channel: the session
\* service passes the replaced session to the hub (Sessions.Start).
BeginJoin(v, c) ==
    /\ pc[v].state = "idle"
    /\ joins < MaxJoins
    /\ watching[v] # c
    /\ pc' = [pc EXCEPT ![v] = [state |-> "joining", target |-> c, replace |-> watching[v], released |-> FALSE, wait |-> None]]
    /\ joins' = joins + 1
    /\ UNCHANGED <<phase, viewers, claims, open, watching, rel, tvars, ghosts>>

Refuse(v) ==
    LET t == pc[v].target
        old == pc[v].replace IN
    /\ pc' = [pc EXCEPT ![v] = Idle]
    \* A sole viewer of its channel whose switch is refused by a limit that
    \* giving that channel up would have freed, without giving it up.
    /\ refusedSole' = (refusedSole \/
         (/\ old # None /\ ~pc[v].released /\ viewers[old] = {v}
          /\ SourceFull(t) /\ SourceOf[old] = SourceOf[t]))
    /\ UNCHANGED <<phase, viewers, claims, open, watching, joins, rel, tvars, selfConflict, switchedAtFull, refusedUnwatched, refusedSoleT, releasedFirstT, switchOverlap, idleOverlap>>

\* A switch to c by v, the only viewer of the channel it leaves, within one
\* source: it gives that channel up before it claims (switchWithinSourceLocked).
SwitchFirst(v, c) ==
    LET old == pc[v].replace IN
    /\ SwitchReleasesFirst /\ ~pc[v].released /\ SourceOf[c] \in Playlist
    /\ old # None /\ old # c /\ SourceOf[old] = SourceOf[c]
    /\ viewers[old] = {v} /\ phase[old] \in {"running", "grace"}

\* A channel whose ingest ended and whose upstream connection is still open.
ConnClosing(d) == phase[d] \in {"ending", "closing"} /\ d \in open

\* A claim of c, of a playlist source, while a channel of the source is still
\* closing its connection (on a switch, the one it leaves may have ended on
\* its own just before): it waits for the connection to close
\* (closingConnLocked, feedClosed), not for the claim to be given back.
SourceClosing(c) ==
    /\ ClaimWaits /\ SourceOf[c] \in Playlist
    /\ \E d \in Channels : SourceOf[d] = SourceOf[c] /\ ConnClosing(d)

\* A channel of c's playlist source other than c that nobody watches: it
\* gives way to the claim (graceVictimLocked for the source, at any limit).
IdleOf(c) ==
    /\ IdleGivesWay /\ SourceOf[c] \in Playlist
    /\ \E d \in Channels : d # c /\ SourceOf[d] = SourceOf[c] /\ Unwatched(d)

JoinStep(v) ==
    LET c == pc[v].target
        old == pc[v].replace IN
    /\ pc[v].state = "joining"
    \* A switch that released first waits for its old channel's connection
    \* to close (the claim loop waits on old.feedClosed).
    /\ IF pc[v].wait = None THEN TRUE ELSE ~ConnClosing(pc[v].wait)
    /\ CASE Joinable(c) ->
              \* Join a running ingest: no slot is taken.
              /\ viewers' = [viewers EXCEPT ![c] = @ \cup {v}]
              /\ phase' = [phase EXCEPT ![c] = IF @ = "grace" THEN "running" ELSE @]
              /\ pc' = [pc EXCEPT ![v].state = "waiting"]
              /\ UNCHANGED <<claims, open, watching, joins, rel, tvars, ghosts>>
         [] phase[c] \in {"ending", "closing"} /\ c \in claims /\ ~WaitForEnding ->
              \* The channel's last claim is not given back yet: Owners
              \* answers it as a renewal under another ingest id.
              /\ selfConflict' = TRUE
              /\ pc' = [pc EXCEPT ![v] = Idle]
              /\ UNCHANGED <<phase, viewers, claims, open, watching, joins, rel, tvars, refusedSole, switchedAtFull, refusedUnwatched, refusedSoleT, releasedFirstT, switchOverlap, idleOverlap>>
         [] phase[c] = "none" /\ SourceClosing(c) ->
              \* Wait: this pass does nothing, the next one goes on.
              UNCHANGED vars
         [] phase[c] = "none" /\ ~SourceClosing(c) /\ SwitchFirst(v, c) ->
              \* Release first within the source: the replaced session
              \* leaves and its ingest ends; the claim waits for it.
              /\ EndIngest(old)
              /\ pc' = [pc EXCEPT ![v].released = TRUE, ![v].wait = IF ClaimWaits THEN old ELSE None]
              /\ UNCHANGED <<claims, open, joins, rel, tvars, ghosts>>
         [] phase[c] = "none" /\ ~SourceClosing(c) /\ ~SwitchFirst(v, c) /\ IdleOf(c) ->
              \* An idle channel of the source gives way: it ends, and the
              \* claim waits for it to close (a later pass).
              \E d \in Channels :
                /\ d # c /\ SourceOf[d] = SourceOf[c] /\ Unwatched(d)
                /\ EndIngest(d)
                /\ UNCHANGED <<claims, open, pc, joins, rel, tvars, ghosts>>
         [] phase[c] = "none" /\ ~SourceClosing(c) /\ ~SwitchFirst(v, c) /\ ~IdleOf(c) /\ ~SourceFull(c) ->
              \* Claim, and start the ingest's goroutine with its starter.
              \* A claim beside the open connection of the channel this
              \* switch leaves, while the switching viewer is its only one
              \* or while it is closing, is what the account would see as
              \* two streams.
              /\ idleOverlap' = idleOverlap \cup
                   (IF \E d \in Channels : d # c /\ SourceOf[d] = SourceOf[c] /\ d \in open /\ viewers[d] = {}
                    THEN {SourceOf[c]} ELSE {})
              /\ switchOverlap' = (switchOverlap \/
                   (SourceOf[c] \in Playlist /\ old # None /\ old # c /\ SourceOf[old] = SourceOf[c] /\ old \in open
                    /\ (viewers[old] = {v} \/ phase[old] \in {"ending", "closing"})))
              /\ claims' = claims \cup {c}
              /\ rel' = [rel EXCEPT ![c] = 0]
              /\ phase' = [phase EXCEPT ![c] = "starting"]
              /\ viewers' = [viewers EXCEPT ![c] = {v}]
              /\ pc' = [pc EXCEPT ![v].state = "waiting"]
              /\ starter' = [starter EXCEPT ![c] = v]
              /\ startRep' = [startRep EXCEPT ![c] = old]
              /\ trel' = [trel EXCEPT ![c] = FALSE]
              /\ UNCHANGED <<open, watching, joins, enc, refusedSole, selfConflict, switchedAtFull, refusedUnwatched, refusedSoleT, releasedFirstT>>
         [] phase[c] = "none" /\ ~SourceClosing(c) /\ ~SwitchFirst(v, c) /\ ~IdleOf(c) /\ SourceFull(c) ->
              \* A full source.
              (CASE WaitForEnding /\ \E d \in Channels : phase[d] = "ending" /\ Frees(d, c) ->
                      \* Wait for a slot that is being given back: this
                      \* pass does nothing, the next one claims again.
                      UNCHANGED vars
                [] \E d \in Channels : Unwatched(d) /\ Frees(d, c) ->
                      \E d \in Channels :
                        /\ Unwatched(d) /\ Frees(d, c)
                        /\ EndIngest(d)
                        /\ UNCHANGED <<claims, open, pc, joins, rel, tvars, ghosts>>
                [] ReleaseFirst /\ ~pc[v].released /\ old # None /\ viewers[old] = {v} /\ phase[old] \in {"running", "grace"} /\ Frees(old, c) ->
                      \* Release first: the replaced session leaves and
                      \* its ingest ends before the claim is made again.
                      /\ EndIngest(old)
                      /\ pc' = [pc EXCEPT ![v].released = TRUE]
                      /\ UNCHANGED <<claims, open, joins, rel, tvars, ghosts>>
                [] OTHER -> Refuse(v))
         [] OTHER ->
              \* An ending channel: wait for it.
              UNCHANGED vars

\* finishJoin once the start is done, and on a switch that did not release
\* first the replaced session's end by the session service (TakeOver).
FinishJoin(v) ==
    LET c == pc[v].target
        old == pc[v].replace IN
    /\ pc[v].state = "waiting"
    /\ v \in viewers[c]
    /\ phase[c] \in {"running", "grace"}
    /\ IF old # None /\ ~pc[v].released /\ v \in viewers[old]
          THEN /\ viewers' = [viewers EXCEPT ![old] = @ \ {v}]
               /\ phase' = [phase EXCEPT ![old] = IF @ = "running" /\ viewers[old] = {v} THEN "grace" ELSE @]
          ELSE UNCHANGED <<viewers, phase>>
    /\ watching' = [watching EXCEPT ![v] = c]
    /\ switchedAtFull' = (switchedAtFull \/ pc[v].released)
    /\ pc' = [pc EXCEPT ![v] = Idle]
    /\ UNCHANGED <<claims, open, joins, rel, tvars, refusedSole, selfConflict, refusedUnwatched, refusedSoleT, releasedFirstT, switchOverlap, idleOverlap>>

\* The start failed, or the ingest ended before the answer: the join
\* answers an error. A viewer that released first has neither channel.
FailJoin(v) ==
    /\ pc[v].state = "waiting"
    /\ v \notin viewers[pc[v].target]
    /\ pc' = [pc EXCEPT ![v] = Idle]
    /\ UNCHANGED <<phase, viewers, claims, open, watching, joins, rel, tvars, ghosts>>

\* The start is given up: Abandon. While it waits, with nobody else
\* waiting, the ingest ends now; otherwise it goes on for them, and no longer
\* makes room for a switch of the one who left (detachLocked). One that got
\* ready with its player gone is given up too, by the player's next start or
\* by its expiry, and the channel it was to replace goes on.
GiveUp(v) ==
    LET c == pc[v].target IN
    /\ pc[v].state = "waiting"
    /\ phase[c] \in {"starting", "running"}
    /\ v \in viewers[c]
    /\ IF viewers[c] = {v}
          THEN EndIngest(c)
          ELSE viewers' = [viewers EXCEPT ![c] = @ \ {v}] /\ UNCHANGED <<phase, watching>>
    /\ pc' = [pc EXCEPT ![v] = Idle]
    /\ starter' = [starter EXCEPT ![c] = IF @ = v THEN None ELSE @]
    /\ startRep' = [startRep EXCEPT ![c] = IF starter[c] = v THEN None ELSE @]
    /\ UNCHANGED <<claims, open, joins, rel, enc, trel, ghosts>>

OpenFeed(c) ==
    /\ phase[c] = "starting"
    /\ c \notin open
    /\ open' = open \cup {c}
    /\ UNCHANGED <<phase, viewers, claims, watching, pc, joins, rel, tvars, ghosts>>

\* The plan transcodes and the node has a place.
TranscodeClaim(c) ==
    /\ phase[c] = "starting"
    /\ c \in open /\ c \in Transcoding /\ c \notin enc
    /\ Cardinality(enc) < TranscodeLimit
    /\ enc' = enc \cup {c}
    /\ UNCHANGED <<hub, starter, startRep, trel, ghosts>>

\* The plan transcodes and the node is full (startPackager,
\* freeTranscodeLocked).
TranscodeFull(c) ==
    LET old == TranscodeOld(c) IN
    /\ phase[c] = "starting"
    /\ c \in open /\ c \in Transcoding /\ c \notin enc
    /\ Cardinality(enc) >= TranscodeLimit
    /\ CASE \E d \in enc : phase[d] = "ending" ->
              \* A transcoder is stopping: wait for it.
              UNCHANGED vars
         [] TranscodeEviction /\ \E d \in Channels : UnwatchedHolder(d, c) ->
              \E d \in Channels :
                /\ UnwatchedHolder(d, c)
                /\ EndIngest(d)
                /\ UNCHANGED <<claims, open, pc, joins, rel, tvars, ghosts>>
         [] TranscodeReleaseFirst /\ ~trel[c] /\ old # None ->
              \* Release first: the starter's replaced channel ends before
              \* the node is asked again.
              /\ EndIngest(old)
              /\ trel' = [trel EXCEPT ![c] = TRUE]
              /\ pc' = IF pc[starter[c]].state = "waiting" /\ pc[starter[c]].target = c
                       THEN [pc EXCEPT ![starter[c]].released = TRUE] ELSE pc
              /\ releasedFirstT' = TRUE
              /\ UNCHANGED <<claims, open, joins, rel, enc, starter, startRep, refusedSole, selfConflict, switchedAtFull, refusedUnwatched, refusedSoleT, switchOverlap, idleOverlap>>
         [] OTHER ->
              \* The start fails: the node is full.
              /\ EndIngest(c)
              /\ refusedUnwatched' = (refusedUnwatched \/ \E d \in Channels : UnwatchedHolder(d, c))
              /\ refusedSoleT' = (refusedSoleT \/ (~trel[c] /\ old # None))
              /\ UNCHANGED <<claims, open, pc, joins, rel, tvars, refusedSole, selfConflict, switchedAtFull, releasedFirstT, switchOverlap, idleOverlap>>

StartOK(c) ==
    /\ phase[c] = "starting"
    /\ c \in open
    /\ c \in Transcoding => c \in enc
    /\ phase' = [phase EXCEPT ![c] = IF viewers[c] = {} THEN "grace" ELSE "running"]
    /\ UNCHANGED <<viewers, claims, open, watching, pc, joins, rel, tvars, ghosts>>

\* A start that fails: waiters are detached and answered the error.
StartFail(c) ==
    /\ phase[c] = "starting"
    /\ IF ReleaseOnStartFail
          THEN /\ EndIngest(c)
               /\ UNCHANGED <<claims, rel>>
          ELSE \* The broken variant: the goroutine returns without
               \* giving the claim back.
               /\ phase' = [phase EXCEPT ![c] = "none"]
               /\ viewers' = [viewers EXCEPT ![c] = {}]
               /\ UNCHANGED <<watching, claims, rel>>
    /\ open' = IF ReleaseOnStartFail THEN open ELSE open \ {c}
    /\ UNCHANGED <<pc, joins, tvars, ghosts>>

FeedFail(c) ==
    /\ phase[c] \in {"running", "grace"}
    /\ EndIngest(c)
    /\ UNCHANGED <<claims, open, pc, joins, rel, tvars, ghosts>>

Leave(v) ==
    LET c == watching[v] IN
    /\ pc[v].state = "idle"
    /\ c # None
    /\ viewers' = [viewers EXCEPT ![c] = @ \ {v}]
    /\ phase' = [phase EXCEPT ![c] = IF @ = "running" /\ viewers[c] = {v} THEN "grace" ELSE @]
    /\ watching' = [watching EXCEPT ![v] = None]
    /\ UNCHANGED <<claims, open, pc, joins, rel, tvars, ghosts>>

GraceExpire(c) ==
    /\ phase[c] = "grace"
    /\ viewers[c] = {}
    /\ EndIngest(c)
    /\ UNCHANGED <<claims, open, pc, joins, rel, tvars, ghosts>>

EndChannel(c) ==
    /\ phase[c] \in {"starting", "running", "grace"}
    /\ EndIngest(c)
    /\ UNCHANGED <<claims, open, pc, joins, rel, tvars, ghosts>>

\* The feed returns once the goroutine's context is cancelled, which closes
\* the upstream connection. In the early-release variant the transcoder of
\* an ingest whose claim is already given back stops with it.
FeedClosed(c) ==
    /\ phase[c] \in {"ending", "closing"}
    /\ c \in open
    /\ open' = open \ {c}
    /\ phase' = [phase EXCEPT ![c] = IF @ = "closing" THEN "none" ELSE @]
    /\ enc' = IF phase[c] = "closing" THEN enc \ {c} ELSE enc
    /\ UNCHANGED <<viewers, claims, watching, pc, joins, rel, starter, startRep, trel, ghosts>>

\* run's deferred cleanup: the rendition stops, which gives its place on the
\* node back, then the one release of the claim, after the feed returned. The
\* broken variants release before the feed returns, or release a second time.
Release(c) ==
    /\ phase[c] = "ending"
    /\ c \in claims
    /\ ReleaseAfterFeed => c \notin open
    /\ claims' = claims \ {c}
    /\ enc' = IF c \in open THEN enc ELSE enc \ {c}
    /\ rel' = [rel EXCEPT ![c] = @ + 1]
    /\ phase' = [phase EXCEPT ![c] = IF c \in open THEN "closing" ELSE IF ReleaseOnce THEN "none" ELSE "ending"]
    /\ UNCHANGED <<viewers, open, watching, pc, joins, starter, startRep, trel, ghosts>>

\* With ReleaseOnce FALSE an ended ingest releases again (endLocked and the
\* deferred cleanup both): the second call counts as a release too.
ReleaseAgain(c) ==
    /\ ~ReleaseOnce
    /\ phase[c] = "ending"
    /\ c \notin claims
    /\ c \notin open
    /\ rel' = [rel EXCEPT ![c] = @ + 1]
    /\ phase' = [phase EXCEPT ![c] = "none"]
    /\ UNCHANGED <<viewers, claims, open, watching, pc, joins, tvars, ghosts>>

Next ==
    \/ \E v \in Viewers, c \in Channels : BeginJoin(v, c)
    \/ \E v \in Viewers : JoinStep(v) \/ FinishJoin(v) \/ FailJoin(v) \/ GiveUp(v) \/ Leave(v)
    \/ \E c \in Channels : OpenFeed(c) \/ TranscodeClaim(c) \/ TranscodeFull(c) \/ StartOK(c) \/ StartFail(c)
                         \/ FeedFail(c) \/ GraceExpire(c) \/ EndChannel(c) \/ FeedClosed(c) \/ Release(c) \/ ReleaseAgain(c)

Spec == Init /\ [][Next]_vars

(***************************************************************************)
(* Properties                                                              *)
(***************************************************************************)

\* A source never has more upstream connections open than its stream limit.
ConnectionsWithinLimit ==
    \A s \in Sources : Cardinality({c \in open : SourceOf[c] = s}) <= Limit[s]

\* Every claim and transcoder belongs to an ingest that has not given it
\* back: nothing holds a place after its ingest is gone.
NoOrphanClaim == \A c \in claims \cup enc : phase[c] # "none"

\* A claim is given back at most once.
ReleasedOnce == \A c \in Channels : rel[c] <= 1

\* A switch by the only viewer of a channel is never refused by a stream
\* limit that giving that channel up would have freed.
SoleViewerCanSwitch == ~refusedSole

\* A transcode is never refused while an ingest nobody watches has one.
TranscodeYieldsToUnwatched == ~refusedUnwatched

\* A switch by the only viewer of a transcoding channel to another is never
\* refused by a full node while its channel could be given up.
SoleViewerCanSwitchTranscode == ~refusedSoleT

\* A join never meets this server's own claim of its channel that is still
\* being given back.
NoSelfConflict == ~selfConflict

\* A switch never claims a channel of the source it leaves while the left
\* channel's connection is open and the switcher is still its only viewer,
\* or it is closing: the account never sees the two at once, whatever the
\* source's stream limit says.
SwitchKeepsOneConnection == ~switchOverlap

\* A claim of a playlist source is never made beside an open connection of
\* its source that nobody watches: a channel in its grace period, a start every viewer gave
\* up on, or one closing. The account never sees a stream nobody watches
\* beside a new one, whatever the source's stream limit says.
NoClaimBesideIdle == idleOverlap \cap Playlist = {}

\* Reachability: a switch below the limit released first and waits for its
\* old channel to close.
NeverClaimWaits == ~(\E v \in Viewers : pc[v].wait # None /\ ConnClosing(pc[v].wait))

\* Reachability: a switch that released first ends attached to its channel.
NeverSwitchedAtFull == ~switchedAtFull

\* Reachability: a start released first to make room on the node.
NeverTranscodeReleasedFirst == ~releasedFirstT

\* Reachability: a tuner's channel is claimed beside another of its source
\* that nobody watches (a tuner keeps the grace period below its limit).
NeverTunerBesideGrace == idleOverlap \ Playlist = {}

\* Reachability: a source at its limit with a connection that is closing.
NeverClosingAtLimit == ~(\E c \in Channels : phase[c] = "ending" /\ c \in open /\ SourceFull(c))
=============================================================================
