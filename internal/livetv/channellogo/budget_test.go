package channellogo

import (
	"strconv"
	"testing"
	"time"
)

// An address that has spent its budget keeps it spent: making room for new
// addresses never gives a depleted one its burst back, and new addresses
// past the bound share one budget.
func TestASpentBudgetIsNotForgotten(t *testing.T) {
	now := time.Now()
	b := newBudgets(Budget{PerSecond: 0.001, Burst: 1}, func() time.Time { return now })
	spent := make([]string, 50)
	for i := range spent {
		spent[i] = "198.51.100." + strconv.Itoa(i)
		if _, ok := b.admit(spent[i], now); !ok {
			t.Fatal("first request refused")
		}
	}
	for i := range 3 * maxAddresses {
		b.admit("flood-"+strconv.Itoa(i), now)
	}
	for _, addr := range spent {
		if _, ok := b.admit(addr, now); ok {
			t.Errorf("%s has its budget back", addr)
		}
	}
}

// IPv6 clients are counted by their /64, as the server's rate limiter
// counts them: one host has the whole prefix.
func TestAnIPv6PrefixHasOneBudget(t *testing.T) {
	now := time.Now()
	b := newBudgets(Budget{PerSecond: 0.001, Burst: 2}, func() time.Time { return now })
	for i := range 3 {
		_, ok := b.admit("2001:db8:1:2::"+strconv.Itoa(i+1), now)
		if ok != (i < 2) {
			t.Errorf("request %d from the same /64: admitted %v", i+1, ok)
		}
	}
}
