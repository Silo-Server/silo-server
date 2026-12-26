package opslog

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/partman"
)

// ReplaceIndexes finishes the smaller operational_logs indexes after cleanup.
func ReplaceIndexes(ctx context.Context, pm PartitionManager) error {
	return pm.ReplaceIndexes(ctx, []partman.IndexReplacement{
		{Old: "idx_operational_logs_timestamp_id", New: "operational_logs_time_idx"},
		{Old: "idx_operational_logs_request_id", New: "operational_logs_request_idx"},
		{Old: "idx_operational_logs_session_id", New: "operational_logs_session_idx"},
		{Old: "idx_operational_logs_playback_session_id", New: "operational_logs_playback_session_idx"},
		{Old: "idx_operational_logs_user_id", New: "operational_logs_user_idx"},
	})
}
