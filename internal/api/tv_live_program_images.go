package api

import (
	"context"
	"log/slog"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
)

// The program images part of the live core: the image a guide names for a
// program, fetched by the server on a viewer's first request for it, kept
// on its disk and served from its own route. It is the logos part's
// machinery (channellogo) with its own kind, cache, bound and budget: a
// guide can name an image for each of a hundred thousand programs, and
// those must never crowd out the channels' logos. It needs the database and
// the server's signing secret; without either it is left out and programs
// show their channel's logo.
func init() {
	registerLiveTVPart(liveTVPart{Name: "program images", Build: buildLiveTVProgramImages, Start: startLiveTVProgramImages,
		Close: closeLiveTVProgramImages})
}

// ProgramImageDirEnv names the directory the program image cache is kept
// in. By default it is beside the logo cache.
const ProgramImageDirEnv = "SILO_TV_PROGRAM_IMAGE_CACHE_DIR"

// programImageCacheBytes bounds the program image cache on each server: at
// the default size (640) a still is some tens of kilobytes, so it holds the
// images of the programs viewers open, many times over.
const programImageCacheBytes = 512 << 20

func buildLiveTVProgramImages(deps Dependencies, core *liveTV) error {
	if deps.DB == nil {
		return nil
	}
	if !liveTVImagesPossible(deps) {
		// Live channels can run without them (a test harness, a partial
		// setup); the guide publisher then stores no image either.
		slog.Info("TV program images are off: the server's secret cipher or signing secret is not set", "component", "tv")
		return nil
	}
	core.programImages = newLiveTVImages(deps, core, ProgramImageDirEnv, "tv-program-images", channellogo.Config{
		Kind: channellogo.ProgramImageKind, MaxBytes: programImageCacheBytes, Candidates: channellogo.NewProgramStore(deps.DB, deps.SecretCipher)})
	return nil
}

func startLiveTVProgramImages(ctx context.Context, core *liveTV) error {
	core.programImages = startLiveTVImages(ctx, core.programImages, "program images")
	return nil
}

func closeLiveTVProgramImages(_ context.Context, core *liveTV) error {
	if core.programImages != nil {
		return core.programImages.Close()
	}
	return nil
}

// installProgramImages gives the image route and the viewer reads the
// core's program image service. The route is registered whatever is in
// the build and answers not found without it.
func installProgramImages(core *liveTV, v2 *apiv2.Dependencies, viewer *handlers.TVViewerHandler) {
	v2.TVProgramImages = func() apiv2.TVChannelLogoService {
		if service := core.programImages; service != nil {
			return service
		}
		return nil
	}
	if viewer != nil {
		viewer.SetProgramImages(func() handlers.TVProgramImages {
			if service := core.programImages; service != nil {
				return service
			}
			return nil
		})
	}
}
