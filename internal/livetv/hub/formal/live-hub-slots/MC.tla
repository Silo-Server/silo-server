---- MODULE MC ----
EXTENDS LiveHubSlots, TLC
CONSTANTS v1, v2, v3, a1, a2, b1, b2, s1, s2
\* Source s1 carries a1 and a2 and allows one stream, as a playlist source
\* does by default; s2 carries b1 and b2 and allows two. The transcode node
\* takes one job, so a start of b1 or b2 can find it full.
MCViewers == {v1, v2, v3}
MCChannels == {a1, a2, b1, b2}
MCSources == {s1, s2}
MCSourceOf == [c \in MCChannels |-> IF c \in {a1, a2} THEN s1 ELSE s2]
MCLimit == [s \in MCSources |-> IF s = s1 THEN 1 ELSE 2]
\* s2 is a playlist source, whose own rules (release first within the
\* source, an idle channel giving way, waits for a closing connection) are
\* checked below its limit; s1, at a limit of one, behaves the same as a
\* tuner or a playlist. MCNoPlaylist makes both tuners: s2 then keeps a
\* channel's grace period below its limit.
MCPlaylist == {s2}
MCNoPlaylist == {}
\* The channels of s2 must be transcoded.
MCTranscoding == {b1, b2}
\* Viewers are interchangeable, and so are the channels of one source:
\* TLC checks one ordering of each.
Symmetry == Permutations(MCViewers) \cup Permutations({a1, a2}) \cup Permutations({b1, b2})
====
