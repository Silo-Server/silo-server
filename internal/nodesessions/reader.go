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
	return listByPatterns(ctx, rdb, []string{keyPrefix + "*"}, limit)
}

// ListForNode reads the live session records published for one node, scoping
// Redis SCAN patterns to that node's key prefixes instead of downloading every
// node's session values. Pass nodeID > 0 for nodes that report via
// IngestNodeSessions (silo:sessions:n<nodeID>:*) and nodeURL != "" for nodes
// whose Tracker writes under the URL hash prefix (silo:sessions:<urlHash>:*).
// When neither is provided, it falls back to ListAll.
func ListForNode(ctx context.Context, rdb *redis.Client, nodeID int, nodeURL string, limit int) (ListResult, error) {
	patterns := make([]string, 0, 2)
	if nodeID > 0 {
		patterns = append(patterns, nodeKeyPrefix(nodeID)+"*")
	}
	if nodeURL != "" {
		patterns = append(patterns, keyPrefix+urlNodeHash(nodeURL)+":*")
	}
	if len(patterns) == 0 {
		return ListAll(ctx, rdb, limit)
	}
	return listByPatterns(ctx, rdb, patterns, limit)
}

const mgetBatchSize = 200

func listByPatterns(ctx context.Context, rdb *redis.Client, patterns []string, limit int) (ListResult, error) {
	var result ListResult
	if rdb == nil {
		return result, nil
	}
	if limit <= 0 {
		limit = 50_000
	}

	for _, pattern := range patterns {
		var cursor uint64
		for {
			keys, next, err := rdb.Scan(ctx, cursor, pattern, mgetBatchSize).Result()
			if err != nil {
				return result, err
			}
			for start := 0; start < len(keys); start += mgetBatchSize {
				if len(result.Sessions) >= limit {
					result.Truncated = true
					return result, nil
				}
				chunk := keys[start:min(start+mgetBatchSize, len(keys))]
				values, err := rdb.MGet(ctx, chunk...).Result()
				if err != nil {
					return result, err
				}
				for _, raw := range values {
					if len(result.Sessions) >= limit {
						result.Truncated = true
						return result, nil
					}
					if raw == nil {
						// A key that expired between the SCAN and the MGET is normal:
						// these records carry a 60s TTL.
						continue
					}
					value, ok := raw.(string)
					if !ok {
						result.Undecodable++
						continue
					}
					var info SessionInfo
					if err := json.Unmarshal([]byte(value), &info); err != nil || info.SessionID == "" {
						result.Undecodable++
						continue
					}
					result.Sessions = append(result.Sessions, info)
				}
			}
			cursor = next
			if cursor == 0 {
				break
			}
		}
	}
	return result, nil
}
