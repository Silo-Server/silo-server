package cache

import (
	"runtime"
	"strconv"
	"testing"
	"time"
)

// TestSweepReleasesABurst: once a burst of keys has expired, the memory it
// took is free and the entries still live are kept.
func TestSweepReleasesABurst(t *testing.T) {
	c := newTTLCacheWithSweepInterval[[8]int64](time.Hour)
	defer c.Close()
	heap := func() int64 {
		runtime.GC()
		var m runtime.MemStats
		runtime.ReadMemStats(&m)
		return int64(m.HeapAlloc)
	}
	before := heap()
	for i := range 50_000 {
		c.Set(strconv.Itoa(i), [8]int64{}, 0)
	}
	c.Set("live", [8]int64{7}, time.Hour)
	full := heap() - before
	c.sweep()
	if v, ok := c.Get("live"); !ok || v[0] != 7 {
		t.Fatalf("the live entry = %v, %v after the sweep", v, ok)
	}
	if left := heap() - before; left > full/10 {
		t.Fatalf("the cache still holds %d of %d bytes after its keys expired", left, full)
	}
}
