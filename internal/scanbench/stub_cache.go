package scanbench

import "time"

// replyCache tells which replies of one kind a real plugin would still hold. It
// keeps each for replyTTL, and the newest ones when a limit is reached. Zero is
// no limit.
type replyCache struct {
	entries, bytes int
	kept           map[string]keptReply
	order          []string // oldest first
	size           int
}

type keptReply struct {
	at   time.Time
	size int
}

const replyTTL = 5 * time.Minute

const cachedEpisodes = "episodes"

// newReplyCaches returns the caches of the TMDB plugin 1.2.34 or the TVDB
// plugin 1.7.0. Both send every other request each time: searches, lookups by
// another database's ID, season artwork, and TVDB's season translations.
func newReplyCaches(slug string) map[string]*replyCache {
	seriesBytes := 16 << 20
	if slug == providerTVDB {
		seriesBytes = 0
	}
	return map[string]*replyCache{
		kindMovie:      {entries: 2048, bytes: 32 << 20},
		kindSeries:     {entries: 512, bytes: seriesBytes},
		cachedEpisodes: {entries: 512, bytes: seriesBytes},
	}
}

func (c *replyCache) has(key string, now time.Time) bool {
	reply, ok := c.kept[key]
	return ok && now.Sub(reply.at) < replyTTL
}

// keep stores a reply that has isn't true for.
func (c *replyCache) keep(key string, size int, now time.Time) {
	for len(c.order) > 0 && (!c.has(c.order[0], now) || c.full(size)) {
		c.size -= c.kept[c.order[0]].size
		delete(c.kept, c.order[0])
		c.order = c.order[1:]
	}
	if c.kept == nil {
		c.kept = make(map[string]keptReply)
	}
	c.kept[key] = keptReply{at: now, size: size}
	c.order = append(c.order, key)
	c.size += size
}

func (c *replyCache) full(more int) bool {
	return len(c.order) >= c.entries || (c.bytes > 0 && c.size+more > c.bytes)
}

// Reply sizes, from those of a popular film, series, and season. How small the
// reply for an obscure title is, is a guess.
const (
	smallReply      = 10 << 10
	popularMovie    = 160 << 10
	popularSeries   = 85 << 10
	replyPerEpisode = 5 << 10
)

func (t *stubTitle) replySize() int {
	popular := popularMovie
	if t.Kind == kindSeries {
		popular = popularSeries
	}
	return smallReply + int(t.Weight*float64(popular-smallReply))
}
