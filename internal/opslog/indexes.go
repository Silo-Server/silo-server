package opslog

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/partman"
)

// ReplaceIndexes finishes the smaller operational_logs indexes after cleanup.
func ReplaceIndexes(ctx context.Context, pm PartitionManager) error {
	// A concurrent build can wait on a long-running transaction. Bound
	// this phase so the next retention pass still gets a chance to run.
	build, cancel := context.WithTimeout(ctx, time.Minute)
	defer cancel()
	err := pm.ReplaceIndexes(build, []partman.IndexReplacement{
		{Old: "idx_operational_logs_timestamp_id", New: "operational_logs_time_idx"},
		{Old: "idx_operational_logs_request_id", New: "operational_logs_request_idx"},
		{Old: "idx_operational_logs_session_id", New: "operational_logs_session_idx"},
		{Old: "idx_operational_logs_playback_session_id", New: "operational_logs_playback_session_idx"},
		{Old: "idx_operational_logs_user_id", New: "operational_logs_user_idx"},
	})
	if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
		slog.WarnContext(ctx, "operational log index build deferred to next cleanup", "component", "opslog")
		return nil
	}
	return err
}
