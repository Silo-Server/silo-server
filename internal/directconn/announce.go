package directconn

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
)

const (
	// announceMaxCandidates bounds the list handed to the engine.
	announceMaxCandidates = 16
	// announceRefresh is the period of name resolution while the list holds a name.
	announceRefresh = 5 * time.Minute
	// announcePassBudget bounds the lookups of one pass, which run together.
	announcePassBudget = 10 * time.Second
	// announceKeep is how long the last good answers of a name stay in the list
	// after its last successful lookup.
	announceKeep = time.Hour
)

// The states of a listed name, in Warn records.
const (
	nameResolving = "resolving"
	nameFailing   = "failing"
	nameDropped   = "dropped"
)

// endpointSetter is the engine's announced endpoint list.
type endpointSetter interface {
	SetAdvertisedEndpoints([]netip.AddrPort) error
}

// nameResolver is the part of *net.Resolver the announcer uses.
type nameResolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// announceEntry is one entry of the setting: a literal address or a name with
// its port.
type announceEntry struct {
	name string         // empty for a literal
	lit  netip.AddrPort // the literal's address
	port uint16
}

// parseAnnounced reads the normalized setting value. It drops an entry that does
// not parse and a literal the engine would refuse, so one bad entry never makes
// the engine's setter refuse the whole list.
func parseAnnounced(list string) []announceEntry {
	if list == "" {
		return nil
	}
	var out []announceEntry
	for raw := range strings.SplitSeq(list, ",") {
		host, portText, err := net.SplitHostPort(strings.TrimSpace(raw))
		if err != nil {
			continue
		}
		port, err := strconv.ParseUint(portText, 10, 16)
		if err != nil || port == 0 {
			continue
		}
		if addr, err := netip.ParseAddr(host); err == nil {
			if addr = addr.Unmap(); config.AnnounceableAddr(addr) {
				out = append(out, announceEntry{lit: netip.AddrPortFrom(addr, uint16(port)), port: uint16(port)})
			}
			continue
		}
		out = append(out, announceEntry{name: host, port: uint16(port)})
	}
	return out
}

// nameAnswers is what the announcer knows about one listed name.
type nameAnswers struct {
	// addrs are the usable answers of the last successful lookup, IPv4 first,
	// each family sorted.
	addrs       []netip.Addr
	lastSuccess time.Time
	state       string
}

// announcer owns the engine's announced endpoint list: the only caller of
// SetAdvertisedEndpoints for one engine. It turns the setting into literal
// addresses plus the answers of the listed names, resolves the names every
// announceRefresh, and keeps a name's last good answers for announceKeep.
// One goroutine owns its state; update hands it the latest list.
type announcer struct {
	set      endpointSetter
	resolver nameResolver
	now      func() time.Time
	logger   *slog.Logger

	// slot holds the latest list not yet taken. Only the lifecycle goroutine
	// puts into it, so the replacement in update never blocks.
	slot   chan string
	cancel context.CancelFunc
	done   chan struct{}
	passes sync.WaitGroup
}

func newAnnouncer(set endpointSetter, resolver nameResolver, now func() time.Time, logger *slog.Logger) *announcer {
	return &announcer{set: set, resolver: resolver, now: now, logger: logger, slot: make(chan string, 1), done: make(chan struct{})}
}

// start runs the announcer on list until stop or until ctx ends.
func (a *announcer) start(ctx context.Context, list string) {
	ctx, a.cancel = context.WithCancel(ctx)
	a.slot <- list
	go a.run(ctx)
}

// update hands the announcer the latest list. An unchanged list does nothing.
func (a *announcer) update(list string) {
	select {
	case <-a.slot:
	default:
	}
	a.slot <- list
}

// stop ends the announcer and its pass in flight and joins them. No setter call
// runs after it returns.
func (a *announcer) stop() {
	a.cancel()
	<-a.done
}

// lookupResult is one name's lookup in a pass.
type lookupResult struct {
	name  string
	addrs []netip.Addr
	at    time.Time
	ok    bool
}

func (a *announcer) run(ctx context.Context) {
	defer close(a.done)
	defer a.passes.Wait()
	var (
		raw        string
		started    bool
		entries    []announceEntry
		names      = map[string]*nameAnswers{}
		lastSet    time.Time
		results    chan []lookupResult
		passCancel = func() {}
		refresh    = time.NewTimer(announceRefresh)
	)
	refresh.Stop()
	defer refresh.Stop()
	defer func() { passCancel() }()

	// startPass resolves the distinct listed names, in setting order, in a
	// goroutine, so a list change is handled while a lookup is in flight.
	startPass := func(now time.Time, fromTimer bool) {
		passCancel()
		var order []string
		for _, e := range entries {
			if e.name != "" && !slices.Contains(order, e.name) {
				order = append(order, e.name)
			}
		}
		if len(order) == 0 {
			refresh.Stop()
			results = nil
			passCancel = func() {}
			return
		}
		a.ageStates(ctx, names, now)
		if fromTimer && agedSince(names, lastSet, now) {
			lastSet = a.apply(ctx, entries, names, now)
		}
		passCtx, cancel := context.WithCancel(ctx)
		passCancel = cancel
		out := make(chan []lookupResult, 1)
		results = out
		a.passes.Add(1)
		go a.pass(passCtx, order, out)
		refresh.Reset(announceRefresh)
	}

	for {
		select {
		case <-ctx.Done():
			return
		case list := <-a.slot:
			if ctx.Err() != nil {
				return
			}
			if started && list == raw {
				continue
			}
			started, raw = true, list
			entries = parseAnnounced(list)
			listed := map[string]bool{}
			for _, e := range entries {
				if e.name != "" {
					listed[e.name] = true
					if names[e.name] == nil {
						names[e.name] = &nameAnswers{state: nameResolving}
					}
				}
			}
			for name := range names {
				if !listed[name] {
					delete(names, name)
				}
			}
			passCancel()
			results = nil
			now := a.now()
			a.ageStates(ctx, names, now)
			lastSet = a.apply(ctx, entries, names, now)
			startPass(now, false)
		case res := <-results:
			if ctx.Err() != nil {
				return
			}
			results = nil
			now := a.now()
			a.applyResults(ctx, names, res, now)
			a.ageStates(ctx, names, now)
			lastSet = a.apply(ctx, entries, names, now)
		case <-refresh.C:
			if ctx.Err() != nil {
				return
			}
			startPass(a.now(), true)
		}
	}
}

// pass resolves the names concurrently, at most eight, under one budget, so a
// lookup that hangs costs the others nothing. It sends the results in the order
// of names unless its context ended: a list change or a stop discards the pass.
// A lookup that the budget ends counts as failed.
func (a *announcer) pass(ctx context.Context, names []string, out chan<- []lookupResult) {
	defer a.passes.Done()
	budget, cancel := context.WithTimeout(ctx, announcePassBudget)
	defer cancel()
	res := make([]lookupResult, len(names))
	var lookups sync.WaitGroup
	for i, name := range names {
		lookups.Go(func() {
			r := lookupResult{name: name}
			addrs, err := a.resolver.LookupNetIP(budget, "ip", name)
			r.at = a.now()
			if err == nil {
				r.addrs = usableAnswers(addrs)
				r.ok = len(r.addrs) > 0
			}
			res[i] = r
		})
	}
	lookups.Wait()
	if ctx.Err() == nil {
		out <- res
	}
}

// usableAnswers keeps the answers a device could send to, unmapped, sorted with
// IPv4 first and without duplicates. An answer in a refused class would make the
// engine's setter refuse the whole list.
func usableAnswers(addrs []netip.Addr) []netip.Addr {
	out := make([]netip.Addr, 0, len(addrs))
	for _, addr := range addrs {
		if addr = addr.Unmap(); config.AnnounceableAddr(addr) {
			out = append(out, addr)
		}
	}
	slices.SortFunc(out, netip.Addr.Compare)
	return slices.Compact(out)
}

// applyResults records a finished pass. A success replaces the name's answers
// and dates them by the lookup's return; a failure changes nothing but the
// name's state.
func (a *announcer) applyResults(ctx context.Context, names map[string]*nameAnswers, res []lookupResult, now time.Time) {
	for _, r := range res {
		na := names[r.name]
		if na == nil {
			continue
		}
		switch {
		case r.ok:
			na.addrs, na.lastSuccess = r.addrs, r.at
			a.setState(ctx, r.name, na, nameResolving)
		case na.state != nameDropped:
			state := nameDropped
			if !na.lastSuccess.IsZero() && now.Sub(na.lastSuccess) < announceKeep && len(na.addrs) > 0 {
				state = nameFailing
			}
			a.setState(ctx, r.name, na, state)
		}
	}
}

// ageStates moves a name whose last good answers have aged out to dropped.
func (a *announcer) ageStates(ctx context.Context, names map[string]*nameAnswers, now time.Time) {
	for name, na := range names {
		if !na.lastSuccess.IsZero() && now.Sub(na.lastSuccess) >= announceKeep {
			a.setState(ctx, name, na, nameDropped)
		}
	}
}

// setState records a name's state and logs one Warn record on a change.
func (a *announcer) setState(ctx context.Context, name string, na *nameAnswers, state string) {
	if na.state == state {
		return
	}
	na.state = state
	a.logger.WarnContext(ctx, "direct connections: announced endpoint name changed state", "component", "directconn", "name", name, "state", state)
}

// agedSince reports whether an answer has aged out between the last setter call
// and now.
func agedSince(names map[string]*nameAnswers, lastSet, now time.Time) bool {
	for _, na := range names {
		if !na.lastSuccess.IsZero() && lastSet.Sub(na.lastSuccess) < announceKeep && now.Sub(na.lastSuccess) >= announceKeep {
			return true
		}
	}
	return false
}

// candidates computes the setter list: the literals in setting order, then each
// listed name's answers younger than announceKeep in setting order, IPv4 before
// IPv6, each family sorted, duplicates removed with the first kept, cut at
// announceMaxCandidates.
func candidates(entries []announceEntry, names map[string]*nameAnswers, now time.Time) []netip.AddrPort {
	out := make([]netip.AddrPort, 0, announceMaxCandidates)
	add := func(ap netip.AddrPort) {
		if len(out) < announceMaxCandidates && !slices.Contains(out, ap) {
			out = append(out, ap)
		}
	}
	for _, e := range entries {
		if e.name == "" {
			add(e.lit)
		}
	}
	for _, e := range entries {
		if e.name == "" {
			continue
		}
		na := names[e.name]
		if na == nil || na.lastSuccess.IsZero() || now.Sub(na.lastSuccess) >= announceKeep {
			continue
		}
		for _, addr := range na.addrs {
			add(netip.AddrPortFrom(addr, e.port))
		}
	}
	return out
}

// apply hands the engine the list for now and returns now. It keeps no copy to
// compare against: the engine ignores an equal list. A refusal other than a
// closed engine logs one Warn record; the next computation is the retry.
func (a *announcer) apply(ctx context.Context, entries []announceEntry, names map[string]*nameAnswers, now time.Time) time.Time {
	if err := a.set.SetAdvertisedEndpoints(candidates(entries, names, now)); err != nil && !errors.Is(err, net.ErrClosed) {
		a.logger.WarnContext(ctx, "direct connections: announced endpoints refused by the engine", "component", "directconn", "error", err)
	}
	return now
}
