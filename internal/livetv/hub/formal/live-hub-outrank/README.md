# Live hub outranking

**Property.** On a full source a start ends a channel only when every viewer of that channel ranks
strictly below it. The connection this frees goes to that start or is given back. A start is refused
only when no channel ranks below it. The source never has more connections open than it allows.

**Harm if broken.** Two viewers of one rank could end each other's streams in turn. A viewer could lose
their channel to someone who ranks no higher, or lose it for nothing when a third start takes the
connection first.

The model is one source, three channels and four viewers of three ranks, two of them equal. Which rank
a viewer has (reserved or conditional, then the priority) and which of several equal channels ends are
outside it, and so are a switch and the unwatched channels, which
[live-hub-slots](../live-hub-slots/README.md) covers.

| Model | Code |
| --- | --- |
| `Step`, joining or claiming | `Hub.join`, `claimLocked` |
| `Step`, waiting | `freeSlotLocked`, `heldLocked` |
| `Step`, ending a channel | `contest.stepLocked`, `endOutrankedLocked` |
| `Standing` | `contendersLocked` |
| `holds`, `Finish` | `Hub.holds`, `letGoLocked` |

`code-*` are the code as it is, with one and two connections. Each `break-*` leaves one rule out and
must fail: equal ranks may end each other, a channel ranks as its lowest viewer, the freed connection is
not kept. `reach-outranked` shows that a channel is ended at all.
