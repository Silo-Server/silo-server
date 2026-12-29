--------------------------- MODULE LiveOwnerLease ---------------------------
(***************************************************************************)
(* Which API server plays live channels. A row in PostgreSQL names the    *)
(* owner until it expires; the owner renews it, and any server may take   *)
(* it once it has expired. The owner stops by its own clock, some time     *)
(* before that, whatever it heard from the database since.                 *)
(*                                                                         *)
(* Code (internal/api/tv_live_coordinator.go unless named):                *)
(*   Send     refresh -> claim begins; `began` is read before the query    *)
(*   Commit   the INSERT .. ON CONFLICT DO UPDATE runs, whether or not     *)
(*            its caller still waits; one statement, one step              *)
(*   Reply    claim returns: renewed until began + liveLeaseAge, or the    *)
(*            lease names another server                                    *)
(*   Fail     claim returns an error or runs out of liveLeaseTimeout; the  *)
(*            statement may still run later                                *)
(*   Lose     refresh -> lose: the deadline passed (nextRefresh wakes the  *)
(*            worker for it), or another server holds the lease            *)
(*   Drained  Hub.Suspend returned: every feed is closed                   *)
(*   Release  release, at shutdown, once the hub has drained               *)
(*   Freeze   the process stalls: none of its timers run                   *)
(***************************************************************************)
EXTENDS Naturals

CONSTANTS
    Servers,
    TTL,          \* liveLeaseTTL
    Age,          \* liveLeaseAge
    Timeout,      \* liveLeaseTimeout, rounded up to a tick
    Drain,        \* liveLeaseTTL - liveLeaseAge: how long feeds may take to close
    MaxTime,
    Freezes,          \* a process may stall
    StopsAtDeadline,  \* FALSE: an owner whose renewals fail goes on until it is told otherwise
    AgeFromStart,     \* FALSE: the deadline counts from the reply
    KeepsOnError,     \* FALSE: one failed renewal stops the owner (as before December 2026)
    DrainsFirst       \* FALSE: shutdown releases the lease while feeds are open

None == "none"

VARIABLES
    now,
    owner, expires,   \* the row; owner None is no row
    until,            \* [Servers -> Nat]: the server's own deadline, 0 when it does not own
    feeds,            \* [Servers -> {"closed", "open", "closing"}]
    closeBy,          \* [Servers -> Nat]: when closing feeds are closed at the latest
    call,             \* [Servers -> the claim on its way]
    stray,            \* [Servers -> BOOLEAN]: a claim given up on that may still run
    frozen,
    needless,         \* ghost: an owner stopped with its deadline ahead and nobody else named
    tookOver,         \* ghost: the lease passed from one server to the other
    strayRan          \* ghost: a claim given up on renewed the lease

vars == <<now, owner, expires, until, feeds, closeBy, call, stray, frozen, needless, tookOver, strayRan>>
ghosts == <<needless, tookOver, strayRan>>

NoCall == [state |-> "none", began |-> 0]

Init ==
    /\ now = 1
    /\ owner = None /\ expires = 0
    /\ until = [s \in Servers |-> 0]
    /\ feeds = [s \in Servers |-> "closed"]
    /\ closeBy = [s \in Servers |-> 0]
    /\ call = [s \in Servers |-> NoCall]
    /\ stray = [s \in Servers |-> FALSE]
    /\ frozen = [s \in Servers |-> FALSE]
    /\ needless = FALSE /\ tookOver = FALSE /\ strayRan = FALSE

Owns(s) == until[s] > 0
Current(s) == until[s] > now

\* A server claims when it is not stopping feeds and holds no claim open. One
\* past its deadline stops first.
Send(s) ==
    /\ ~frozen[s] /\ call[s].state = "none" /\ feeds[s] # "closing"
    /\ Owns(s) => Current(s)
    /\ call' = [call EXCEPT ![s] = [state |-> "sent", began |-> now]]
    /\ UNCHANGED <<now, owner, expires, until, feeds, closeBy, stray, frozen, ghosts>>

Free(s) == owner \in {None, s} \/ expires <= now

Take(s) ==
    /\ owner' = s /\ expires' = now + TTL
    /\ tookOver' = (tookOver \/ owner \notin {None, s})

Commit(s) ==
    /\ call[s].state = "sent"
    /\ IF Free(s)
          THEN Take(s) /\ call' = [call EXCEPT ![s].state = "granted"]
          ELSE call' = [call EXCEPT ![s].state = "denied"] /\ UNCHANGED <<owner, expires, tookOver>>
    /\ UNCHANGED <<now, until, feeds, closeBy, stray, frozen, needless, strayRan>>

\* The statement of a claim its server gave up on.
StrayCommit(s) ==
    /\ stray[s]
    /\ stray' = [stray EXCEPT ![s] = FALSE]
    /\ IF Free(s) THEN Take(s) /\ strayRan' = TRUE ELSE UNCHANGED <<owner, expires, tookOver, strayRan>>
    /\ UNCHANGED <<now, until, feeds, closeBy, call, frozen, needless>>

Stop(s) ==
    /\ until' = [until EXCEPT ![s] = 0]
    /\ feeds' = [feeds EXCEPT ![s] = IF @ = "open" THEN "closing" ELSE @]
    /\ closeBy' = [closeBy EXCEPT ![s] = now + Drain]

Reply(s) ==
    LET deadline == (IF AgeFromStart THEN call[s].began ELSE now) + Age IN
    /\ ~frozen[s] /\ call[s].state \in {"granted", "denied"}
    /\ call' = [call EXCEPT ![s] = NoCall]
    /\ CASE call[s].state = "granted" /\ deadline > now ->
              until' = [until EXCEPT ![s] = deadline] /\ UNCHANGED <<feeds, closeBy>>
         [] call[s].state = "denied" /\ Owns(s) -> Stop(s)
         [] OTHER -> UNCHANGED <<until, feeds, closeBy>>
    /\ UNCHANGED <<now, owner, expires, stray, frozen, ghosts>>

\* An error, or no answer in time. A statement that did not run may yet.
Fail(s) ==
    /\ ~frozen[s] /\ call[s].state # "none" /\ ~stray[s]
    /\ call' = [call EXCEPT ![s] = NoCall]
    /\ stray' = [stray EXCEPT ![s] = call[s].state = "sent"]
    /\ IF KeepsOnError \/ ~Owns(s)
          THEN UNCHANGED <<until, feeds, closeBy, needless>>
          ELSE Stop(s) /\ needless' = (needless \/ Current(s))
    /\ UNCHANGED <<now, owner, expires, frozen, tookOver, strayRan>>

Lose(s) ==
    /\ StopsAtDeadline /\ ~frozen[s] /\ Owns(s) /\ ~Current(s)
    /\ Stop(s)
    /\ UNCHANGED <<now, owner, expires, call, stray, frozen, ghosts>>

\* A viewer starts a channel: Hub.Join asks OwnsLease under its lock.
Play(s) ==
    /\ ~frozen[s] /\ feeds[s] = "closed"
    /\ IF StopsAtDeadline THEN Current(s) ELSE Owns(s)
    /\ feeds' = [feeds EXCEPT ![s] = "open"]
    /\ UNCHANGED <<now, owner, expires, until, closeBy, call, stray, frozen, ghosts>>

Drained(s) ==
    /\ ~frozen[s] /\ feeds[s] = "closing"
    /\ feeds' = [feeds EXCEPT ![s] = "closed"]
    /\ UNCHANGED <<now, owner, expires, until, closeBy, call, stray, frozen, ghosts>>

Release(s) ==
    /\ ~frozen[s] /\ owner = s /\ call[s].state = "none"
    /\ IF DrainsFirst THEN ~Owns(s) /\ feeds[s] = "closed" ELSE TRUE
    /\ owner' = None /\ expires' = 0
    /\ IF DrainsFirst THEN UNCHANGED <<until, feeds, closeBy>> ELSE Stop(s)
    /\ UNCHANGED <<now, call, stray, frozen, ghosts>>

Freeze(s) ==
    /\ Freezes /\ ~frozen[s]
    /\ frozen' = [frozen EXCEPT ![s] = TRUE]
    /\ UNCHANGED <<now, owner, expires, until, feeds, closeBy, call, stray, ghosts>>

Thaw(s) ==
    /\ frozen[s]
    /\ frozen' = [frozen EXCEPT ![s] = FALSE]
    /\ UNCHANGED <<now, owner, expires, until, feeds, closeBy, call, stray, ghosts>>

\* What a running server does in time: it stops at its deadline, its feeds
\* are closed before Drain has passed, and it waits no longer than Timeout for
\* the database.
OnTime(s) ==
    \/ frozen[s]
    \/ /\ StopsAtDeadline /\ Owns(s) => Current(s)
       /\ feeds[s] = "closing" => closeBy[s] > now + 1
       /\ call[s].state # "none" => call[s].began + Timeout > now

Tick ==
    /\ now < MaxTime
    /\ \A s \in Servers : OnTime(s)
    /\ now' = now + 1
    /\ UNCHANGED <<owner, expires, until, feeds, closeBy, call, stray, frozen, ghosts>>

Next ==
    \/ Tick
    \/ \E s \in Servers :
          Send(s) \/ Commit(s) \/ StrayCommit(s) \/ Reply(s) \/ Fail(s) \/ Lose(s) \/ Play(s)
          \/ Drained(s) \/ Release(s) \/ Freeze(s) \/ Thaw(s)

Spec == Init /\ [][Next]_vars

TypeOK ==
    /\ now \in 1..MaxTime /\ owner \in Servers \cup {None} /\ expires \in 0..(MaxTime + TTL)
    /\ until \in [Servers -> 0..(MaxTime + Age)] /\ closeBy \in [Servers -> 0..(MaxTime + Drain)]
    /\ feeds \in [Servers -> {"closed", "open", "closing"}]

\* Two servers never have feeds of live channels open at once.
OneServerServes == \A a, b \in Servers : a # b => feeds[a] = "closed" \/ feeds[b] = "closed"

\* No owner stops its viewers while its deadline is ahead and no other
\* server is named.
NoNeedlessStop == ~needless

\* Reachability.
NeverTakesOver == ~tookOver
NeverStrayRenewal == ~strayRan
=============================================================================
