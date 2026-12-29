package nodesessions

import (
	"context"
	"encoding/json"

	"github.com/redis/go-redis/v9"
)

// ListResult is the outcome of reading every node's live session records.
type ListResult struct {
	Sessions []SessionInfo
	// Undecodable counts keys whose value did not parse as a SessionInfo. A
	// mixed-version fleet can legitimately write a record this binary cannot
	// read; surfacing the count keeps that visible instead of quietly shrinking
	// the result.
	Undecodable int
	// Truncated reports that the scan stopped at limit. A caller that ignores
	// this would read a partial answer as a complete one.
	Truncated bool
}

// ListAll reads the live session records every proxy and transcode node
// publishes under silo:sessions:{nodeHash}:{sessionID} and
// silo:sessions:n{nodeID}:{sessionID}.
//
// It exists here rather than in a handler because this package owns the key
// format and the record shape. Note that internal/api/handlers/nodes.go
// deliberately keeps its own scan: that endpoint passes the stored JSON through
// opaquely so an older node's extra fields survive the round trip, which a
// decode-and-re-encode reader would silently drop.
func ListAll(ctx context.Context, rdb *redis.Client, limit int) (ListResult, error) {
	var result ListResult
	if rdb == nil {
		return result, nil
	}
	if limit <= 0 {
		limit = 50_000
	}

	var cursor uint64
	for {
		keys, next, err := rdb.Scan(ctx, cursor, keyPrefix+"*", readPageSize).Result()
		if err != nil {
			return result, err
		}
		// SCAN's COUNT is a hint, so a page can hold more keys than one MGET
		// reads.
		for start := 0; start < len(keys); start += readPageSize {
			chunk := keys[start:min(start+readPageSize, len(keys))]
			if done, err := result.addChunk(ctx, rdb, chunk, limit); done || err != nil {
				return result, err
			}
		}
		cursor = next
		if cursor == 0 {
			return result, nil
		}
	}
}

// readPageSize is the SCAN count of ListAll and the most keys one MGET reads.
const readPageSize = 200

// addChunk reads the values of up to readPageSize keys with one MGET and adds
// their records, and reports true once the listing reached limit. When the
// MGET fails it reads the keys one GET at a time, so one failed read skips one
// key instead of failing the listing; those reads stop at limit, and when ctx
// ends with its error.
func (r *ListResult) addChunk(ctx context.Context, rdb *redis.Client, chunk []string, limit int) (bool, error) {
	if r.full(limit) {
		return true, nil
	}
	values, mgetErr := rdb.MGet(ctx, chunk...).Result()
	for i, key := range chunk {
		if r.full(limit) {
			return true, nil
		}
		var value any
		if mgetErr == nil {
			value = values[i]
		} else if err := ctx.Err(); err != nil {
			return true, err
		} else if got, err := rdb.Get(ctx, key).Result(); err == nil {
			value = got
		}
		raw, ok := value.(string)
		if !ok {
			// A key that expired between the SCAN and the read is normal:
			// these records carry a 60s TTL.
			continue
		}
		var info SessionInfo
		if err := json.Unmarshal([]byte(raw), &info); err != nil || info.SessionID == "" {
			r.Undecodable++
			continue
		}
		r.Sessions = append(r.Sessions, info)
	}
	return false, nil
}

// full reports whether the listing holds limit records with keys left to
// read, and marks it truncated if so.
func (r *ListResult) full(limit int) bool {
	r.Truncated = len(r.Sessions) >= limit
	return r.Truncated
}
