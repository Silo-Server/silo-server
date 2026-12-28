package notifications

import (
	"context"
	"time"

	"github.com/Silo-Server/silo-server/internal/userstore"
)

var _ userstore.PlaybackReportWriter = (*interestTrackingStore)(nil)

func (s *interestTrackingStore) WritePlaybackReport(ctx context.Context, report userstore.PlaybackReport) (bool, error) {
	before := s.currentProgressState(ctx, report.ProfileID, report.MediaItemID)
	completed, err := userstore.SavePlaybackReport(ctx, s.UserStore, report)
	if err == nil {
		s.queueOnTransition(report.ProfileID, report.MediaItemID, before, progressStateFromValues(report.Position, report.Duration, report.Thresholds), time.Now())
	}
	return completed, err
}
