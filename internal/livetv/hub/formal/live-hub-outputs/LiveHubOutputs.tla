--------------------------- MODULE LiveHubOutputs ---------------------------
(***************************************************************************)
(* The two outputs of a channel's ingest and the encoders they run.        *)
(*                                                                         *)
(* A channel of HEVC has a copy for the viewers whose player takes it, and *)
(* a conversion for the others. Only the conversion needs an encoder, on a *)
(* transcode node that counts its own and refuses one past its job cap.    *)
(* Either output starts with its first viewer and ends with its last,      *)
(* while the ingest goes on for the other. The ingests' claims are         *)
(* LiveHubSlots' subject and left out here.                                *)
(*                                                                         *)
(* silo-server code each action stands for (internal/livetv/hub):          *)
(*   Join         attachLocked, moveLocked, startOutputLocked              *)
(*   Claim        runner.startPackager: Packager.Start takes it. runOutput *)
(*                has waited for the output before it                      *)
(*   Evict        startPackager on a full node: freeTranscodeLocked ends a *)
(*                conversion nobody watches                                *)
(*   Refuse       ... or nothing can be freed: the start fails (dropLocked)*)
(*   Leave        detachLocked, idleLocked, startGraceLocked               *)
(*   IdleExpire   idleLocked's timer -> endOutputLocked                    *)
(*   GraceExpire  startGraceLocked's timer -> endLocked                    *)
(*   FailOutput   runner.watch or start: the packager failed (dropLocked)  *)
(*   FeedFail     feedFailed -> endLocked                                  *)
(*   Unsafe       the copy proved unsafe: regroupLocked moves its viewers  *)
(*   Stopped      runner.finish: the packager stopped                      *)
(*   Release      finish, deferred in run: Owners.Release of an ended      *)
(*                ingest, once every output stopped                        *)
(***************************************************************************)
EXTENDS Naturals, FiniteSets

CONSTANTS
    Viewers,
    Channels,
    Limit,            \* the node's job cap
    MaxJoins,         \* joins in all, to bound the model
    WaitForStop,      \* a conversion waits for the one before it on its channel to stop
    PassesWaitOn,     \* one given up while it waits is itself not over before that
    EndsAlone,        \* a failed output ends for its own viewers only
    EvictsIdle        \* a full node ends a conversion nobody watches

VARIABLES
    ingest,   \* [Channels -> {"none", "up", "grace", "ending"}]
    out,      \* [Channels -> [Kinds -> {"none", "waiting", "running"}]]
    copyable, \* [Channels -> BOOLEAN]: the copy has not proved unsafe
    on,       \* [Viewers -> <<channel, kind>> or None]
    enc,      \* [Channels -> Nat]: encoders that run, stopping ones included
    stopping, \* [Channels -> Nat]: encoders told to stop
    before,   \* [Channels -> BOOLEAN]: the conversion before the next one is not over
    joins,
    hurt,        \* ghost: a viewer lost the copy to what happened to the conversion
    refusedIdle, \* ghost: a conversion refused while one nobody watched ran
    besideCopy   \* ghost: a conversion was evicted while its channel's copy was watched

vars == <<ingest, out, copyable, on, enc, stopping, before, joins, hurt, refusedIdle, besideCopy>>
ghosts == <<hurt, refusedIdle, besideCopy>>

None == <<"none", "none">>
Kinds == {"copy", "conv"}

Of(c, k) == {v \in Viewers : on[v] = <<c, k>>}
Watching(c) == Of(c, "copy") \cup Of(c, "conv")

TypeOK ==
    /\ ingest \in [Channels -> {"none", "up", "grace", "ending"}]
    /\ out \in [Channels -> [Kinds -> {"none", "waiting", "running"}]]
    /\ copyable \in [Channels -> BOOLEAN]
    /\ on \in [Viewers -> (Channels \X Kinds) \cup {None}]
    /\ enc \in [Channels -> 0..3]
    /\ stopping \in [Channels -> 0..3]
    /\ \A c \in Channels : stopping[c] <= enc[c]
    /\ before \in [Channels -> BOOLEAN]
    /\ joins \in 0..MaxJoins

Init ==
    /\ ingest = [c \in Channels |-> "none"]
    /\ out = [c \in Channels |-> [k \in Kinds |-> "none"]]
    /\ copyable = [c \in Channels |-> TRUE]
    /\ on = [v \in Viewers |-> None]
    /\ enc = [c \in Channels |-> 0]
    /\ stopping = [c \in Channels |-> 0]
    /\ before = [c \in Channels |-> FALSE]
    /\ joins = 0
    /\ hurt = FALSE /\ refusedIdle = FALSE /\ besideCopy = FALSE

\* What the next conversion of c waits for once this one ends: its encoder. One
\* given up while it waits has none, and is over at once or passes its wait on.
BeforeNext(c) == CASE out[c]["conv"] = "running" -> TRUE
                   [] out[c]["conv"] = "waiting" -> before[c] /\ PassesWaitOn
                   [] OTHER -> before[c]

\* The encoder of c's conversion is told to stop, if it runs.
StopEncoder(c) ==
    /\ stopping' = [stopping EXCEPT ![c] = IF out[c]["conv"] = "running" THEN @ + 1 ELSE @]
    /\ before' = [before EXCEPT ![c] = BeforeNext(c)]
Untouched == UNCHANGED <<stopping, before>>

\* endLocked: the ingest ends with both outputs, and its viewers are let go.
EndIngest(c) ==
    /\ ingest' = [ingest EXCEPT ![c] = "ending"]
    /\ out' = [out EXCEPT ![c] = [k \in Kinds |-> "none"]]
    /\ on' = [v \in Viewers |-> IF v \in Watching(c) THEN None ELSE on[v]]
    /\ StopEncoder(c)

\* endOutputLocked: one output ends, and its viewers are let go.
EndOutput(c, k) ==
    /\ out' = [out EXCEPT ![c][k] = "none"]
    /\ on' = [v \in Viewers |-> IF v \in Of(c, k) THEN None ELSE on[v]]
    /\ IF k = "conv" THEN StopEncoder(c) ELSE Untouched
    /\ UNCHANGED ingest

\* dropLocked: an output ends, and its ingest too when nobody watches another.
Drop(c, k) ==
    IF Watching(c) = Of(c, k) \/ ~EndsAlone
    THEN EndIngest(c) /\ hurt' = (hurt \/ (k = "conv" /\ Of(c, "copy") # {}))
    ELSE EndOutput(c, k) /\ UNCHANGED hurt

\* What an output is once it has a viewer. The copy needs no encoder.
Started(c, k) == IF out[c][k] # "none" THEN out[c][k] ELSE IF k = "copy" THEN "running" ELSE "waiting"

Join(v, c, takesHEVC) ==
    LET k == IF takesHEVC /\ copyable[c] THEN "copy" ELSE "conv" IN
    /\ on[v] = None /\ joins < MaxJoins /\ ingest[c] # "ending"
    /\ joins' = joins + 1
    /\ ingest' = [ingest EXCEPT ![c] = "up"]
    /\ on' = [on EXCEPT ![v] = <<c, k>>]
    /\ out' = [out EXCEPT ![c][k] = Started(c, k)]
    /\ UNCHANGED <<copyable, enc, stopping, before, ghosts>>

\* runOutput waits for the output of its kind before it (before).
Ready(c) == out[c]["conv"] = "waiting" /\ (WaitForStop => ~before[c])

\* The encoders on the node, stopping ones included.
RECURSIVE Sum(_)
Sum(S) == IF S = {} THEN 0 ELSE LET c == CHOOSE x \in S : TRUE IN enc[c] + Sum(S \ {c})
Jobs == Sum(Channels)

Claim(c) ==
    /\ Ready(c)
    /\ Jobs < Limit
    /\ enc' = [enc EXCEPT ![c] = @ + 1]
    /\ out' = [out EXCEPT ![c]["conv"] = "running"]
    /\ UNCHANGED <<ingest, copyable, on, stopping, before, joins, ghosts>>

Full(c) == Ready(c) /\ Jobs >= Limit
\* An encoder that stops is waited for.
ComingBack == \E d \in Channels : stopping[d] > 0
Idle(d) == out[d]["conv"] = "running" /\ Of(d, "conv") = {}

Evict(c, d) ==
    /\ Full(c) /\ ~ComingBack /\ EvictsIdle /\ Idle(d)
    /\ IF Watching(d) = {} THEN EndIngest(d) ELSE EndOutput(d, "conv")
    /\ besideCopy' = (besideCopy \/ Watching(d) # {})
    /\ UNCHANGED <<copyable, enc, joins, hurt, refusedIdle>>

Refuse(c) ==
    /\ Full(c) /\ ~ComingBack
    /\ EvictsIdle => ~\E d \in Channels : Idle(d)
    /\ Drop(c, "conv")
    /\ refusedIdle' = (refusedIdle \/ \E d \in Channels : Idle(d))
    /\ UNCHANGED <<copyable, enc, joins, besideCopy>>

\* The last viewer out starts the ingest's grace period, or ends a start.
\* A conversion still waiting for its place ends with its last viewer.
Leave(v) ==
    /\ on[v] # None
    /\ LET c == on[v][1]
           k == on[v][2]
           lastOf == Of(c, k) = {v}
           started == \E j \in Kinds : out[c][j] = "running" IN
       IF Watching(c) = {v} /\ ~started
       THEN EndIngest(c)
       ELSE /\ on' = [on EXCEPT ![v] = None]
            /\ ingest' = [ingest EXCEPT ![c] = IF Watching(c) = {v} THEN "grace" ELSE @]
            /\ IF lastOf /\ out[c][k] = "waiting"
               THEN /\ out' = [out EXCEPT ![c][k] = "none"]
                    /\ before' = [before EXCEPT ![c] = BeforeNext(c)]
               ELSE UNCHANGED <<out, before>>
            /\ UNCHANGED stopping
    /\ UNCHANGED <<copyable, enc, joins, ghosts>>

IdleExpire(c, k) ==
    /\ ingest[c] = "up" /\ out[c][k] = "running" /\ Of(c, k) = {} /\ Watching(c) # {}
    /\ EndOutput(c, k)
    /\ UNCHANGED <<copyable, enc, joins, ghosts>>

GraceExpire(c) ==
    /\ ingest[c] = "grace"
    /\ EndIngest(c)
    /\ UNCHANGED <<copyable, enc, joins, ghosts>>

FailOutput(c, k) ==
    /\ ingest[c] \in {"up", "grace"} /\ out[c][k] = "running"
    /\ Drop(c, k)
    /\ UNCHANGED <<copyable, enc, joins, refusedIdle, besideCopy>>

FeedFail(c) ==
    /\ ingest[c] \in {"up", "grace"}
    /\ EndIngest(c)
    /\ UNCHANGED <<copyable, enc, joins, ghosts>>

Unsafe(c) ==
    /\ ingest[c] = "up" /\ copyable[c] /\ out[c]["copy"] = "running"
    /\ copyable' = [copyable EXCEPT ![c] = FALSE]
    /\ on' = [v \in Viewers |-> IF v \in Of(c, "copy") THEN <<c, "conv">> ELSE on[v]]
    /\ out' = [out EXCEPT ![c]["copy"] = "none", ![c]["conv"] = IF Of(c, "copy") = {} THEN @ ELSE Started(c, "conv")]
    /\ UNCHANGED <<ingest, enc, stopping, before, joins, ghosts>>

Stopped(c) ==
    /\ stopping[c] > 0
    /\ stopping' = [stopping EXCEPT ![c] = @ - 1]
    /\ before' = [before EXCEPT ![c] = @ /\ stopping[c] > 1]
    /\ enc' = [enc EXCEPT ![c] = @ - 1]
    /\ UNCHANGED <<ingest, out, copyable, on, joins, ghosts>>

Release(c) ==
    /\ ingest[c] = "ending" /\ enc[c] = 0
    /\ ingest' = [ingest EXCEPT ![c] = "none"]
    /\ copyable' = [copyable EXCEPT ![c] = TRUE]
    /\ UNCHANGED <<out, on, enc, stopping, before, joins, ghosts>>

Next ==
    \/ \E v \in Viewers, c \in Channels, takesHEVC \in BOOLEAN : Join(v, c, takesHEVC)
    \/ \E v \in Viewers : Leave(v)
    \/ \E c \in Channels, k \in Kinds : IdleExpire(c, k) \/ FailOutput(c, k)
    \/ \E c, d \in Channels : Evict(c, d)
    \/ \E c \in Channels : Claim(c) \/ Refuse(c) \/ GraceExpire(c) \/ FeedFail(c) \/ Unsafe(c) \/ Stopped(c) \/ Release(c)

Spec == Init /\ [][Next]_vars

-----------------------------------------------------------------------------
\* A channel never has two encoders, though the node has room.
OneEncoderAChannel == \A c \in Channels : enc[c] <= 1
\* An encoder belongs to an output that runs, or is stopping.
NoStrayEncoder == \A c \in Channels : enc[c] > stopping[c] => out[c]["conv"] = "running"
\* Viewers of the copy lose nothing to the conversion.
CopyUndisturbed == ~hurt
\* No conversion is refused while one that nobody watches runs.
YieldsToUnwatched == ~refusedIdle
\* A viewer is on an output that is there.
ViewersHaveOutputs == \A v \in Viewers : on[v] # None => out[on[v][1]][on[v][2]] # "none" /\ ingest[on[v][1]] = "up"

\* What the bounds must reach.
NeverBoth == ~\E c \in Channels : Of(c, "copy") # {} /\ Of(c, "conv") # {} /\ out[c]["conv"] = "running"
NeverEvictsBesideCopy == ~besideCopy
NeverMoves == ~\E c \in Channels : ~copyable[c] /\ out[c]["conv"] = "running" /\ Of(c, "conv") # {}
=============================================================================
