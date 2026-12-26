---- MODULE MC ----
EXTENDS LiveOwnerLease, TLC
CONSTANTS s1, s2
MCServers == {s1, s2}
Symmetry == Permutations(MCServers)
====
