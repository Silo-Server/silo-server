package bandwidthprobe

import (
	"net/http"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	// GroupHeader identifies four equal downloads of one manual measurement.
	// The ungrouped response advertises support on the actual serving node.
	GroupHeader = "Silo-Probe-Group"
	Supported   = "supported"
	groupWidth  = 4

	// bandwidthProbeMaxInFlight bounds the probes one account can run at once
	// on this server. A client needs one at a time; the request rate limiter
	// counts requests, not the bytes each one streams.
	bandwidthProbeMaxInFlight = 2
	// bandwidthProbeWindowBytes bounds the probe bytes one account may draw
	// from this server per bandwidthProbeWindow. It admits one accurate test
	// (MaxSize) beside the quick tests that preceded it, and refuses a run of
	// accurate tests back to back.
	bandwidthProbeWindowBytes = 2_000_000_000
	bandwidthProbeWindow      = 10 * time.Minute
	// bandwidthProbeNodeMaxInFlight bounds probes on this server across all
	// accounts. Each probe saturates the server's upload while it runs, so a
	// few at once is enough; a refused client tries again at its next check.
	bandwidthProbeNodeMaxInFlight = 4
	bandwidthProbeNodeRetryAfter  = 30 * time.Second
)

// Limiter bounds probes on this server: how many run at once
// overall and per account, and how many bytes each account's probes send per
// window. It is per node on purpose; what it protects (sockets, goroutines,
// the random-byte work) is per node too.
type Limiter struct {
	mu       sync.Mutex
	accounts map[int]*bandwidthProbeAccount
	// inFlight counts probes running on this server across all accounts.
	inFlight int
}

// Group checks the optional group header before any reservation or redirect.
// A group never authorizes a request. Each download authenticates normally.
func Group(h http.Header, size int) (string, bool) {
	values := h.Values(GroupHeader)
	if len(values) == 0 {
		return "", true
	}
	if len(values) != 1 || size > MaxSize/groupWidth {
		return "", false
	}
	id, err := uuid.Parse(values[0])
	if err != nil || id == uuid.Nil || id.String() != values[0] {
		return "", false
	}
	return values[0], true
}

func SetGroupHeader(h http.Header, group string) {
	if group == "" {
		group = Supported
	}
	h.Set(GroupHeader, group)
}

type probeGroup struct {
	size, joined, active int
	window               time.Time
}

type bandwidthProbeAccount struct {
	groups      map[string]*probeGroup
	inFlight    int
	windowStart time.Time
	// windowBytes is what the window has granted: sizes reserved by running
	// probes plus bytes finished probes actually sent.
	windowBytes int
}

// Acquire reserves a probe slot and size bytes of the account's window. It
// returns the window the reservation belongs to, for release, or how long to
// wait before retrying when the account is over either limit.
func (l *Limiter) Acquire(userID, size int, group string, now time.Time) (bool, time.Time, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	// Forget accounts with nothing running whose window has passed. Probes are
	// rare (one per client about every 30 minutes), so a sweep per admission
	// is cheap and keeps the map to the accounts probing now.
	for id, idle := range l.accounts {
		if idle.inFlight <= 0 && now.Sub(idle.windowStart) >= bandwidthProbeWindow {
			delete(l.accounts, id)
		}
	}
	account := l.accounts[userID]
	if account == nil {
		account = &bandwidthProbeAccount{windowStart: now}
		l.accounts[userID] = account
	}
	if now.Sub(account.windowStart) >= bandwidthProbeWindow {
		account.windowStart, account.windowBytes = now, 0
	}
	// A group holds one slot until its last member finishes. Its prepaid
	// shares expire with the window, even if a download is still active.
	joining := account.groups[group]
	reserve := size
	switch {
	case joining != nil:
		if joining.joined >= groupWidth || joining.size != size {
			return false, time.Time{}, 5 * time.Second
		}
		if joining.window.Equal(account.windowStart) {
			reserve = 0
		}
	case l.inFlight >= bandwidthProbeNodeMaxInFlight:
		return false, time.Time{}, bandwidthProbeNodeRetryAfter
	case account.inFlight >= bandwidthProbeMaxInFlight:
		return false, time.Time{}, 5 * time.Second
	case group != "":
		reserve *= groupWidth
	}
	if reserve > bandwidthProbeWindowBytes-account.windowBytes {
		return false, time.Time{}, account.windowStart.Add(bandwidthProbeWindow).Sub(now)
	}
	account.windowBytes += reserve
	if joining != nil {
		joining.joined++
		joining.active++
		return true, account.windowStart, 0
	}
	l.inFlight++
	account.inFlight++
	if group != "" {
		if account.groups == nil {
			account.groups = make(map[string]*probeGroup)
		}
		account.groups[group] = &probeGroup{size: size, joined: 1, active: 1, window: account.windowStart}
	}
	return true, account.windowStart, 0
}

// Release frees the slot and refunds the bytes a probe reserved but did not
// send, as when the client closed the connection once it had timed enough.
// The refund only goes back to the window that granted it; a later window
// never held the reservation.
func (l *Limiter) Release(userID, unsent int, group string, granted, now time.Time) {
	l.mu.Lock()
	defer l.mu.Unlock()
	account := l.accounts[userID]
	if group != "" {
		g := account.groups[group]
		g.active--
		if g.active == 0 {
			// Unopened shares were reserved only in the group's first window.
			if g.window.Equal(granted) {
				unsent += (groupWidth - g.joined) * g.size
			}
			delete(account.groups, group)
		}
	}
	if account.groups[group] == nil {
		l.inFlight--
		account.inFlight--
	}
	if account.windowStart.Equal(granted) {
		account.windowBytes = max(0, account.windowBytes-unsent)
	}
	if account.inFlight <= 0 && now.Sub(account.windowStart) >= bandwidthProbeWindow {
		delete(l.accounts, userID)
	}
}

// NewLimiter returns an empty Limiter. The API and each proxy keep their own,
// because the sockets and egress it protects belong to one process.
func NewLimiter() *Limiter { return &Limiter{accounts: map[int]*bandwidthProbeAccount{}} }
