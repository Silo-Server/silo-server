package apiv2

import (
	"context"

	catalogpkg "github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

type fakeSubtitleUploads struct {
	calls   int
	access  catalogpkg.AccessFilter
	request subtitles.UploadRequest
}

func (f *fakeSubtitleUploads) UploadStoredSubtitle(_ context.Context, access catalogpkg.AccessFilter, req subtitles.UploadRequest) (*subtitles.DownloadedSubtitle, error) {
	f.calls++
	f.access = access
	f.request = req
	return &subtitles.DownloadedSubtitle{ID: 7, MediaFileID: req.MediaFileID, Provider: subtitles.ProviderUpload, Language: req.Language, Format: subtitles.FormatSRT, CreatedAt: fixedTime(), S3Key: "PRIVATE_OBJECT", DownloadedBy: new(99)}, nil
}
