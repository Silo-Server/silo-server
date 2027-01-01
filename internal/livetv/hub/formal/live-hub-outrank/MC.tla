---- MODULE MC ----
EXTENDS LiveHubOutrank, TLC
CONSTANTS low, mid, mid2, high, a, b, c
MCViewers == {low, mid, mid2, high}
MCChannels == {a, b, c}
\* Two viewers rank the same, which must never end each other.
MCRank == [v \in MCViewers |-> CASE v = low -> 1 [] v = high -> 3 [] OTHER -> 2]
Symmetry == Permutations(MCChannels) \cup Permutations({mid, mid2})
====
