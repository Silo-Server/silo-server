// Package pace spreads out periodic loops. A server starts dozens of them
// within a second, so loops with equal intervals would wake together for as
// long as it runs, and each would take a database connection of its own for a
// query that one shared connection could serve in turn.
package pace

import (
	"math"
	"sync/atomic"
	"time"
)

var loops atomic.Uint64

// Offset returns a delay in [0, interval) for one more loop of this process.
// Multiples of the golden ratio keep any number of them evenly apart.
func Offset(interval time.Duration) time.Duration {
	_, fraction := math.Modf(float64(loops.Add(1)) * math.Phi)
	return time.Duration(fraction * float64(interval))
}

// NewTicker returns a ticker for a background loop whose timing nothing depends
// on. Its first tick comes after interval plus an Offset, the others an
// interval apart.
func NewTicker(interval time.Duration) *time.Ticker {
	ticker := time.NewTicker(2 * interval)
	time.AfterFunc(Offset(interval), func() { ticker.Reset(interval) })
	return ticker
}
