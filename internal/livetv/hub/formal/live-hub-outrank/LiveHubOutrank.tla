---- MODULE LiveHubOutrank ----
\* Which start gets a connection of a full source (internal/livetv/hub/outrank.go).
\* See README.md.
EXTENDS Integers, FiniteSets

CONSTANTS
    Viewers, Channels,
    Rank,      \* [Viewers -> Nat]: the higher goes first
    Limit,     \* connections the source allows
    MaxJoins,  \* bounds the starts
    Strict,    \* a start ends only a channel that ranks strictly below it
    Shared,    \* a channel ranks as its highest viewer does
    Holds      \* the freed connection is kept for the start that freed it

None == "none"

VARIABLES
    phase,    \* [Channels -> {"none", "running", "ending"}]
    viewers,  \* [Channels -> SUBSET Viewers]
    pc,       \* [Viewers -> "idle", "joining" or "done"]
    target,   \* [Viewers -> Channels \cup {None}]
    ended,    \* [Viewers -> BOOLEAN]: this start ended a channel
    holds,    \* SUBSET Viewers: starts a connection is kept for
    joins,
    wronged,  \* ghost: a viewer was ended by a start that does not rank above them
    robbed,   \* ghost: a start that ended a channel was refused
    refusedAbove  \* ghost: a start was refused although a channel ranked below it

vars == <<phase, viewers, pc, target, ended, holds, joins, wronged, robbed, refusedAbove>>

Max(S) == CHOOSE x \in S : \A y \in S : x >= y
Min(S) == CHOOSE x \in S : \A y \in S : x <= y
Taken == {c \in Channels : phase[c] # "none"}
Running == {c \in Channels : phase[c] = "running"}
Standing(c) == IF Shared THEN Max({Rank[v] : v \in viewers[c]}) ELSE Min({Rank[v] : v \in viewers[c]})
Below(v) == {c \in Running : viewers[c] # {} /\ (Standing(c) < Rank[v] \/ (~Strict /\ Standing(c) = Rank[v]))}
Others(v) == Cardinality(holds \ {v})

Init ==
    /\ phase = [c \in Channels |-> "none"]
    /\ viewers = [c \in Channels |-> {}]
    /\ pc = [v \in Viewers |-> "idle"]
    /\ target = [v \in Viewers |-> None]
    /\ ended = [v \in Viewers |-> FALSE]
    /\ holds = {}
    /\ joins = 0
    /\ wronged = FALSE
    /\ robbed = FALSE
    /\ refusedAbove = FALSE

Begin(v, c) ==
    /\ pc[v] = "idle" /\ joins < MaxJoins
    /\ \A d \in Channels : v \notin viewers[d]
    /\ pc' = [pc EXCEPT ![v] = "joining"]
    /\ target' = [target EXCEPT ![v] = c]
    /\ ended' = [ended EXCEPT ![v] = FALSE]
    /\ joins' = joins + 1
    /\ UNCHANGED <<phase, viewers, holds, wronged, robbed, refusedAbove>>

Finish(v) ==
    /\ pc' = [pc EXCEPT ![v] = "idle"]
    /\ holds' = holds \ {v}

\* One pass of Hub.join's loop under Hub.mu.
Step(v) ==
    LET c == target[v] IN
    /\ pc[v] = "joining"
    /\ CASE phase[c] = "running" ->
              \* Join it: no connection is taken.
              /\ viewers' = [viewers EXCEPT ![c] = @ \cup {v}]
              /\ Finish(v)
              /\ UNCHANGED <<phase, target, ended, joins, wronged, robbed, refusedAbove>>
         [] phase[c] = "ending" -> UNCHANGED vars
         [] phase[c] = "none" /\ Cardinality(Taken) + (IF Holds THEN Others(v) ELSE 0) < Limit ->
              /\ phase' = [phase EXCEPT ![c] = "running"]
              /\ viewers' = [viewers EXCEPT ![c] = {v}]
              /\ Finish(v)
              /\ UNCHANGED <<target, ended, joins, wronged, robbed, refusedAbove>>
         [] OTHER ->
              \* Full. Wait for a channel that is closing (freeSlotLocked) or for
              \* a connection kept for another start (heldLocked).
              IF \E d \in Channels : phase[d] = "ending" THEN UNCHANGED vars
              ELSE IF Holds /\ Others(v) > 0 THEN UNCHANGED vars
              ELSE IF ~ended[v] /\ Below(v) # {} THEN
                \* End one of the lowest (contest.stepLocked).
                \E d \in Below(v) :
                  /\ \A e \in Below(v) : Standing(d) <= Standing(e)
                  /\ wronged' = (wronged \/ \E w \in viewers[d] : Rank[w] >= Rank[v])
                  /\ phase' = [phase EXCEPT ![d] = "ending"]
                  /\ viewers' = [viewers EXCEPT ![d] = {}]
                  /\ ended' = [ended EXCEPT ![v] = TRUE]
                  /\ holds' = holds \cup {v}
                  /\ UNCHANGED <<pc, target, joins, robbed, refusedAbove>>
              ELSE
                /\ robbed' = (robbed \/ ended[v])
                /\ refusedAbove' = (refusedAbove \/ (~ended[v] /\ Below(v) # {}))
                /\ Finish(v)
                /\ UNCHANGED <<phase, viewers, target, ended, joins, wronged>>

\* The start is given up while it waits.
GiveUp(v) ==
    /\ pc[v] = "joining"
    /\ Finish(v)
    /\ UNCHANGED <<phase, viewers, target, ended, joins, wronged, robbed, refusedAbove>>

\* The connection of an ended channel is closed and its claim given back.
Close(c) ==
    /\ phase[c] = "ending"
    /\ phase' = [phase EXCEPT ![c] = "none"]
    /\ UNCHANGED <<viewers, pc, target, ended, holds, joins, wronged, robbed, refusedAbove>>

\* A viewer stops. The last one out ends the channel.
Leave(v) ==
    \E c \in Channels :
      /\ v \in viewers[c]
      /\ viewers' = [viewers EXCEPT ![c] = @ \ {v}]
      /\ phase' = [phase EXCEPT ![c] = IF viewers[c] = {v} THEN "ending" ELSE @]
      /\ UNCHANGED <<pc, target, ended, holds, joins, wronged, robbed, refusedAbove>>

Next ==
    \/ \E v \in Viewers, c \in Channels : Begin(v, c)
    \/ \E v \in Viewers : Step(v) \/ GiveUp(v) \/ Leave(v)
    \/ \E c \in Channels : Close(c)

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ phase \in [Channels -> {"none", "running", "ending"}]
    /\ viewers \in [Channels -> SUBSET Viewers]
    /\ pc \in [Viewers -> {"idle", "joining"}]
    /\ target \in [Viewers -> Channels \cup {None}]
    /\ holds \subseteq Viewers

WithinLimit == Cardinality(Taken) <= Limit
\* Nobody is ended by a start that ranks the same or lower.
OnlyLowerEnd == ~wronged
\* A start that ended a channel is not then refused for want of a connection.
FreedIsKept == ~robbed
\* No start is refused while a channel ranks below it.
HigherGetsIn == ~refusedAbove
\* A connection is kept only for a start that still waits.
NoStrandedHold == \A v \in holds : pc[v] = "joining"
\* Reached, or the model shows nothing: a channel is ended for a higher start.
NeverOutranked == \A v \in Viewers : ~ended[v]
====
