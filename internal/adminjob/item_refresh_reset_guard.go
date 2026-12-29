package adminjob

import "context"

// ChildResetGuard refuses a reset of one season or episode of seriesID,
// refreshed through folderID, that its job would refuse
// (metadata.MetadataService.CheckChildReset).
type ChildResetGuard func(ctx context.Context, seriesID string, folderID int) error

// SetResetGuard makes a reset of a season or episode resolve only when guard
// accepts it, so the request fails rather than queueing a job that would.
func (r *ItemRefreshResolver) SetResetGuard(guard ChildResetGuard) {
	r.resetGuard = guard
}

func (r *ItemRefreshResolver) checkChildReset(ctx context.Context, mode ItemRefreshMode, seriesID string, folderID int) error {
	if mode != ItemRefreshModeReset || r.resetGuard == nil {
		return nil
	}
	return r.resetGuard(ctx, seriesID, folderID)
}
