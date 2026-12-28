---- MODULE MC ----
EXTENDS LiveHubOutputs, TLC
CONSTANTS v1, v2, v3, c1, c2
MCViewers == {v1, v2, v3}
MCChannels == {c1, c2}
Symmetry == Permutations(MCViewers) \cup Permutations(MCChannels)
====
