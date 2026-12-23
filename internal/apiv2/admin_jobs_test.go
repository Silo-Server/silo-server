package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeLibraryJobs struct{ job *models.AdminJob }

func (f *fakeLibraryJobs) GetByID(_ context.Context, id string) (*models.AdminJob, error) {
	return f.job, nil
}
func (f *fakeLibraryJobs) RequestCancellation(ctx context.Context, id string) (*models.AdminJob, error) {
	job, err := f.GetByID(ctx, id)
	if err != nil {
		return nil, err
	}
	job.CancelRequested = true
	return job, nil
}
