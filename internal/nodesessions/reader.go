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
		for _, raw := range readValues(ctx, rdb, keys) {
			if len(result.Sessions) >= limit {
				result.Truncated = true
				return result, nil
			}
			value, ok := raw.(string)
			if !ok {
				// A key that expired between the SCAN and the read is normal:
				// these records carry a 60s TTL.
				continue
			}
			var info SessionInfo
			if err := json.Unmarshal([]byte(value), &info); err != nil || info.SessionID == "" {
				result.Undecodable++
				continue
			}
			result.Sessions = append(result.Sessions, info)
		}
		cursor = next
		if cursor == 0 {
			return result, nil
		}
	}
}

// readPageSize is the SCAN count of ListAll and the most keys one MGET reads.
const readPageSize = 200

// readValues returns the value of each of keys, or nil for one that is gone or
// could not be read. It reads up to readPageSize keys with one MGET. When an
// MGET fails it reads those keys one GET at a time, so one failed read skips
// one key instead of failing the whole listing.
func readValues(ctx context.Context, rdb *redis.Client, keys []string) []any {
	values := make([]any, 0, len(keys))
	for start := 0; start < len(keys); start += readPageSize {
		page := keys[start:min(start+readPageSize, len(keys))]
		if got, err := rdb.MGet(ctx, page...).Result(); err == nil {
			values = append(values, got...)
			continue
		}
		for _, key := range page {
			if value, err := rdb.Get(ctx, key).Result(); err == nil {
				values = append(values, value)
			} else {
				values = append(values, nil)
			}
		}
	}
	return values
}
