package main

import (
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/jellycompat"
	"github.com/Silo-Server/silo-server/internal/trickplay"
)

// newCompatDetailService uses the viewer's stored subtitle, audio and
// version defaults for Jellyfin item details, just as the native API does.
func newCompatDetailService(
	deps *jellycompat.Dependencies,
	files catalog.FileVersionFetcher,
	probe catalog.PlaybackProbeEnsurer,
	thumbnails catalog.ChapterThumbnailQueuer,
	previews *trickplay.Reader,
	images catalog.ImageResolver,
) *catalog.DetailService {
	detailSvc := catalog.NewDetailService(deps.ItemRepo, deps.EpisodeRepo, deps.SeasonRepo, deps.PersonRepo, files)
	detailSvc.SetFolderRepository(deps.FolderRepo)
	detailSvc.SetGroupClaimRepository(catalog.NewGroupClaimRepository(deps.DB))
	detailSvc.SetProbeEnsurer(probe)
	detailSvc.SetChapterThumbnailQueuer(thumbnails)
	if previews != nil {
		detailSvc.SetTrickplayAvailability(previews)
	}
	if images != nil {
		detailSvc.SetImageResolver(images)
	}
	detailSvc.SetUserStoreProvider(deps.UserStoreProvider)
	return detailSvc
}
