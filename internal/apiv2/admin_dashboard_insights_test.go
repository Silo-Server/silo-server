package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
)

type dashboardInsightsStub struct {
	calls   int
	window  int
	limit   int
	refresh bool
	err     error
}

func (s *dashboardInsightsStub) ReadAdminTimeseries(_ context.Context, hours int, refresh bool) (*handlers.AdminTimeseries, error) {
	panic("unused")
}
func (s *dashboardInsightsStub) ReadAdminPlaybackActivity(_ context.Context, hours int, refresh bool) (*handlers.AdminPlaybackActivity, error) {
	panic("unused")
}
func (s *dashboardInsightsStub) ReadAdminTopActivity(_ context.Context, days, limit int, refresh bool) (*handlers.AdminTopActivity, error) {
	s.calls++
	s.window = days
	s.limit = limit
	s.refresh = refresh
	return &handlers.AdminTopActivity{Days: days, Limit: limit, Profiles: []handlers.AdminTopProfile{{UserID: 7, ProfileID: "household-profile", Plays: 3}}}, s.err
}
func (s *dashboardInsightsStub) ReadAdminDownloadsStats(_ context.Context, limit int, refresh bool) (*handlers.AdminDownloadsStats, error) {
	panic("unused")
}
