package activitylog

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/partman"
)

// ReplaceIndexes finishes the smaller activity_log indexes after cleanup.
func ReplaceIndexes(ctx context.Context, pm PartitionManager) error {
	return pm.ReplaceIndexes(ctx, []partman.IndexReplacement{
		{Old: "idx_activity_log_timestamp_id", New: "activity_log_time_idx"},
		{Old: "idx_activity_log_playback_session_id", New: "activity_log_playback_session_idx"},
		{Old: "idx_activity_log_request_id", New: "activity_log_request_idx"},
	})
}
