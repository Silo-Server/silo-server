package hub

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// watcher is who a session counts as when a source is full: one player of an
// account, and since when it has been watching live. A player that changes
// channel keeps its since.
type watcher struct {
	userID int
	player string
	since  time.Time
}

func watcherOf(req livetv.JoinRequest) watcher {
	who := watcher{req.UserID, cmp.Or(req.Player, req.SessionID), req.Since}
	if who.since.IsZero() {
		who.since = time.Now()
	}
	return who
}

// arriving registers a start on its way, for the ranks of its account's streams.
// The function it answers takes the start, and a connection kept for it, off
// again.
func (h *Hub) arriving(req livetv.JoinRequest) func() {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.joining[req.SessionID] = watcherOf(req)
	return func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.joining, req.SessionID)
		h.letGoLocked(req.SessionID)
	}
}

// watcherLocked is the watcher a start was registered as.
func (h *Hub) watcherLocked(req livetv.JoinRequest) watcher {
	if who, ok := h.joining[req.SessionID]; ok {
		return who
	}
	return watcherOf(req)
}

// compareStanding orders two streams by who is given a connection first: any
// reserved stream before any conditional one, and the higher priority within a
// kind.
func compareStanding(a, b livetv.Standing) int {
	if a.Reserved != b.Reserved {
		if a.Reserved {
			return 1
		}
		return -1
	}
	return cmp.Compare(a.Priority, b.Priority)
}

// standingsLocked answers the standing of a watcher, by the allowances given.
// An account's players are reserved in the order they began to watch, up to its
// reserved count, on every source together. Starts on their way count too, so
// that two of one account are not both its last reserved stream. It answers
// false for an account whose allowance is not known.
func (h *Hub) standingsLocked(allowances map[int]livetv.Allowance) func(watcher) (livetv.Standing, bool) {
	since := map[int]map[string]time.Time{}
	note := func(who watcher) {
		players := since[who.userID]
		if players == nil {
			players = map[string]time.Time{}
			since[who.userID] = players
		}
		if first, seen := players[who.player]; !seen || who.since.Before(first) {
			players[who.player] = who.since
		}
	}
	for id, in := range h.sessions {
		note(in.viewers[id].who)
	}
	for _, who := range h.joining {
		note(who)
	}
	return func(who watcher) (livetv.Standing, bool) {
		allowance, known := allowances[who.userID]
		if !known {
			return livetv.Standing{}, false
		}
		before := 0
		mine := since[who.userID][who.player]
		for player, first := range since[who.userID] {
			if cmp.Or(first.Compare(mine), strings.Compare(player, who.player)) < 0 {
				before++
			}
		}
		return livetv.Standing{Reserved: before < allowance.Reserved, Priority: allowance.Priority}, true
	}
}

// contender is a watched channel of a full source.
type contender struct {
	in       *ingest
	standing livetv.Standing
	viewers  int
}

// contendersLocked are the watched channels of a source with their standing,
// that of the highest viewer, since all of them share the one connection. The
// session a switch leaves does not count, and a channel with a viewer whose
// allowance is not known is left out: it cannot be shown to rank lower.
func (h *Hub) contendersLocked(sourceID, leaving string, standingOf func(watcher) (livetv.Standing, bool)) []contender {
	var out []contender
channels:
	for _, in := range h.byChannel {
		if in.ended || in.sourceID != sourceID {
			continue
		}
		c := contender{in: in}
		for id, v := range in.viewers {
			if id == leaving {
				continue
			}
			standing, known := standingOf(v.who)
			if !known {
				continue channels
			}
			if c.viewers == 0 || compareStanding(standing, c.standing) > 0 {
				c.standing = standing
			}
			c.viewers++
		}
		if c.viewers > 0 {
			out = append(out, c)
		}
	}
	return out
}

// firstToStop is the channel that ends first: the lowest standing, and between
// equal ones what the administrator chose (tv.LiveTieBreak).
func firstToStop(channels []contender, tie tv.LiveTieBreak) (contender, bool) {
	if len(channels) == 0 {
		return contender{}, false
	}
	return slices.MinFunc(channels, func(a, b contender) int {
		order := compareStanding(a.standing, b.standing)
		if order == 0 && tie != tv.TieOldest {
			order = cmp.Compare(a.viewers, b.viewers)
		}
		return cmp.Or(order, a.in.claimedAt.Compare(b.in.claimedAt), strings.Compare(a.in.id, b.in.id))
	}), true
}

// hold keeps the connection a start made free for that start: every start that
// waits wakes when a claim is given back, and another could take it first. done
// is closed once the start has claimed it or gave up.
type hold struct {
	sessionID, sourceID string
	done                chan struct{}
}

func (h *Hub) letGoLocked(sessionID string) {
	if held := h.holds[sessionID]; held != nil {
		delete(h.holds, sessionID)
		close(held.done)
	}
}

// heldLocked counts the connections of a source kept for other starts, and
// answers one of them to wait for.
func (h *Hub) heldLocked(sourceID, sessionID string) (n int, one *hold) {
	for id, held := range h.holds {
		if held.sourceID == sourceID && id != sessionID {
			n++
			one = held
		}
	}
	return n, one
}

// maxAsks bounds how often one start reads allowances: viewers of other accounts
// can keep joining meanwhile. A channel with a viewer it did not ask about stays.
const maxAsks = 8

// contest is what one start does about a full source, once nothing unwatched is
// left to free: it has the expired sessions swept, reads the allowances of who
// watches, and ends at most one channel that ranks below it.
type contest struct {
	swept, ended bool
	asks         int
	allowances   map[int]livetv.Allowance
	asked        map[int]bool
}

// stepLocked takes the next step. It answers what to wait for once a channel
// was ended, or what to do without the lock before the claim is made again;
// neither when the source stays full for this start.
func (c *contest) stepLocked(h *Hub, req livetv.JoinRequest, source livetv.Source, tie tv.LiveTieBreak, out *livetv.Attachment) (<-chan struct{}, func(context.Context)) {
	if !c.swept {
		c.swept = true
		if req.Sweep != nil {
			return nil, req.Sweep
		}
	}
	if c.ended || h.cfg.Allowance == nil {
		return nil, nil
	}
	unasked := map[int]bool{}
	used := 0
	if !c.asked[req.UserID] {
		unasked[req.UserID] = true
	}
	for _, in := range h.byChannel {
		if in.ended || in.sourceID != req.SourceID {
			continue
		}
		used++
		for _, v := range in.viewers {
			if !c.asked[v.who.userID] {
				unasked[v.who.userID] = true
			}
		}
	}
	if used > source.StreamLimit {
		// The limit was lowered while they played. Ending one makes no room.
		return nil, nil
	}
	if len(unasked) > 0 && c.asks < maxAsks {
		c.asks++
		return nil, func(ctx context.Context) { c.ask(ctx, h, unasked) }
	}
	standingOf := h.standingsLocked(c.allowances)
	mine, known := standingOf(h.joining[req.SessionID])
	if !known {
		return nil, nil
	}
	lower := slices.DeleteFunc(h.contendersLocked(req.SourceID, req.ReplaceSessionID, standingOf),
		func(other contender) bool { return compareStanding(other.standing, mine) >= 0 })
	victim, found := firstToStop(lower, tie)
	if !found {
		return nil, nil
	}
	c.ended = true
	h.holds[req.SessionID] = &hold{sessionID: req.SessionID, sourceID: req.SourceID, done: make(chan struct{})}
	h.endOutrankedLocked(victim.in, req.ReplaceSessionID, out)
	return victim.in.done, nil
}

// ask reads the allowances of accounts. One that cannot be read stays unknown:
// its start ends nobody, and nobody ends its channel.
func (c *contest) ask(ctx context.Context, h *Hub, accounts map[int]bool) {
	if c.asked == nil {
		c.asked, c.allowances = map[int]bool{}, map[int]livetv.Allowance{}
	}
	for userID := range accounts {
		c.asked[userID] = true
		allowance, err := h.cfg.Allowance(ctx, userID)
		if err != nil {
			h.logger().WarnContext(ctx, "an account's live stream allowance could not be read",
				slog.String("component", "tv"), slog.Int("user_id", userID), slog.Any("error", err))
			continue
		}
		c.allowances[userID] = allowance
	}
}

// endOutrankedLocked ends a watched channel for a start that ranks above it. The
// session that start's player leaves, when it is on that channel, ends as
// replaced: its player asked for that.
func (h *Hub) endOutrankedLocked(in *ingest, leaving string, out *livetv.Attachment) {
	if v := in.viewers[leaving]; v != nil {
		left := []parting{{id: leaving, in: in, on: v.on, direct: v.direct, started: true}}
		h.detachLocked(leaving)
		h.released = append(h.released, h.partLocked(left, livetv.EndReplaced))
		out.ReleasedFirst = true
	}
	in.outranked = true
	h.released = append(h.released, h.endViewersLocked(in, livetv.EndOutranked))
}

func sourceFull(err error) bool {
	limit, ok := errors.AsType[*livetv.LimitError](err)
	return ok && limit.Scope == livetv.LimitSource
}

// Standings is livetv.Hub.Standings.
func (h *Hub) Standings(ctx context.Context) livetv.Standings {
	out := livetv.Standings{Sessions: map[string]livetv.Standing{}}
	if h.cfg.Allowance == nil {
		return out
	}
	accounts := map[int]bool{}
	h.mu.Lock()
	for id, in := range h.sessions {
		accounts[in.viewers[id].who.userID] = true
	}
	h.mu.Unlock()
	var c contest
	c.ask(ctx, h, accounts)
	settings, err := h.cfg.Settings(ctx)
	if err != nil {
		settings = tv.DefaultSettings()
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	standingOf := h.standingsLocked(c.allowances)
	sources := map[string]bool{}
	for id, in := range h.sessions {
		if standing, known := standingOf(in.viewers[id].who); known {
			out.Sessions[id] = standing
		}
		sources[in.sourceID] = true
	}
	for sourceID := range sources {
		channels := h.contendersLocked(sourceID, "", standingOf)
		fewest, found := firstToStop(channels, tv.TieFewestViewers)
		if !found {
			continue
		}
		oldest, _ := firstToStop(channels, tv.TieOldest)
		next := livetv.FirstToStop{SourceID: sourceID, Standing: fewest.standing, FewestViewers: fewest.in.id, Oldest: oldest.in.id, Now: fewest.in.id}
		if settings.LiveTieBreak == tv.TieOldest {
			next.Now = next.Oldest
		}
		for _, c := range channels {
			if compareStanding(c.standing, fewest.standing) == 0 {
				next.Tied = append(next.Tied, c.in.id)
			}
		}
		slices.Sort(next.Tied)
		out.First = append(out.First, next)
	}
	slices.SortFunc(out.First, func(a, b livetv.FirstToStop) int { return strings.Compare(a.SourceID, b.SourceID) })
	return out
}
