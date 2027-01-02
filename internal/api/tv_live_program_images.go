package api

import (
	"context"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
	"github.com/Silo-Server/silo-server/internal/tv"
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
// in, over the setting.
const ProgramImageDirEnv = "SILO_TV_PROGRAM_IMAGE_CACHE_DIR"

// defaultProgramImageDir is the folder program images are saved in unless an
// administrator chooses one: in Silo's data directory, where they outlive the
// container, under cache, which is safe to delete. Tests change it.
var defaultProgramImageDir = "/var/lib/silo/cache/tv-program-images"

// programImageDirName is the cache's directory beside the transcode
// directory, where a server kept it before the setting.
const programImageDirName = "tv-program-images"

// programImagesPart is how this server saves program images: what its settings
// said when it started.
type programImagesPart struct {
	core     *liveTV
	storage  tv.ProgramImageStorage
	setting  string
	source   tv.ProgramImageDirSource
	bucket   bool
	formerly string
}

// programImageDir is the folder settings name, and where that is said.
func programImageDir(s tv.Settings) (string, tv.ProgramImageDirSource) {
	if explicit := os.Getenv(ProgramImageDirEnv); explicit != "" {
		return filepath.Clean(explicit), tv.ProgramImageDirEnvironment
	}
	if s.ProgramImageDir != "" {
		return filepath.Clean(s.ProgramImageDir), tv.ProgramImageDirSetting
	}
	return defaultProgramImageDir, tv.ProgramImageDirDefault
}

// programImageSettings reads the TV settings: the defaults for a core that
// was given none to read.
func (c *liveTV) programImageSettings(ctx context.Context) (tv.Settings, error) {
	if c.Settings == nil {
		return tv.DefaultSettings(), nil
	}
	return c.Settings(ctx)
}

// storageOf is where images go under s: a bucket that is gone is the server.
func (p *programImagesPart) storageOf(s tv.Settings) tv.ProgramImageStorage {
	if s.ProgramImageStorage == tv.ProgramImagesInBucket && p.bucket {
		return tv.ProgramImagesInBucket
	}
	return tv.ProgramImagesOnServer
}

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
	shared := liveTVSharedImages(deps)
	part := &programImagesPart{core: core, bucket: shared != nil}
	core.programImagesPart = part
	cfg := channellogo.Config{Kind: channellogo.ProgramImageKind}
	settings, err := core.programImageSettings(context.Background())
	switch {
	case err != nil:
		// Not known to be elsewhere, so no bucket copy is let go; one in
		// use is found again when the server next starts.
		slog.Warn("the TV program image settings could not be read; images are saved on this server until it restarts", "component", "tv", "error", err)
		settings = tv.DefaultSettings()
		// The limit in force is read once the service runs (Tune). Until then
		// nothing is evicted.
		settings.ProgramImageMaxBytes = tv.MaxProgramImageBytes
	case part.storageOf(settings) == tv.ProgramImagesInBucket:
		cfg.Shared = shared
	default:
		cfg.Former = channellogo.PGIndex{DB: deps.DB}
	}
	cfg.MaxBytes = settings.ProgramImageMaxBytes
	part.storage, part.setting = part.storageOf(settings), settings.ProgramImageDir
	cfg.Dir, part.source = programImageDir(settings)
	transcodeDir := deps.CurrentConfig().Playback.TranscodeDir
	if part.source != tv.ProgramImageDirEnvironment {
		cfg.FallbackParent = func() string { return liveTVImageFallbackParent(transcodeDir) }
		if former, _ := liveTVImageConfig(ProgramImageDirEnv, programImageDirName, transcodeDir); err == nil && former != cfg.Dir {
			// With the settings unread, it can be the folder they name.
			part.formerly = former
		}
	}
	store := channellogo.NewProgramStore(deps.DB, deps.SecretCipher)
	cfg.Candidates = store
	if cfg.Shared == nil {
		cfg.Warm = channellogo.ProgramWarmer{ProgramStore: store, Ahead: func(ctx context.Context) (bool, error) {
			s, err := core.programImageSettings(ctx)
			return s.ProgramImageSaving == tv.ProgramImagesAhead, err
		}}
	}
	cfg.Tune = func(ctx context.Context) (channellogo.Tuning, error) {
		s, err := core.programImageSettings(ctx)
		tuning := channellogo.Tuning{MaxBytes: s.ProgramImageMaxBytes}
		if s.ProgramImagesClearedAt > 0 {
			tuning.ClearedAt = time.UnixMilli(s.ProgramImagesClearedAt)
		}
		return tuning, err
	}
	core.programImages = newLiveTVImageService(deps, core, cfg)
	return nil
}

func startLiveTVProgramImages(ctx context.Context, core *liveTV) error {
	core.programImages = startLiveTVImages(ctx, core.programImages, "program images")
	if part := core.programImagesPart; core.programImages != nil && part.formerly != "" && !sameFolder(part.formerly, core.programImages) {
		// What the server left beside the transcode directory before the
		// folder could be chosen.
		if err := channellogo.RemoveCache(part.formerly, channellogo.ProgramImageKind); err != nil {
			slog.InfoContext(ctx, "the former TV program image folder was left as it is", "component", "tv", "error", err)
		}
	}
	return nil
}

// sameFolder reports whether dir is the folder service keeps its images in by
// another path: the all-in-one image links /var/lib/silo to /config/silo.
func sameFolder(dir string, service *channellogo.Service) bool {
	used, _ := service.Dir()
	a, errA := os.Stat(dir)
	b, errB := os.Stat(used)
	return errA == nil && errB == nil && os.SameFile(a, b)
}

// ProgramImageStatus is handlers.TVProgramImageStorage.
func (p *programImagesPart) ProgramImageStatus(ctx context.Context, settings tv.Settings) (tv.ProgramImageStatus, error) {
	out := tv.ProgramImageStatus{Storage: p.storage, DefaultDir: defaultProgramImageDir, BucketAvailable: p.bucket,
		DirLocked: p.source == tv.ProgramImageDirEnvironment}
	out.RestartRequired = p.storageOf(settings) != p.storage || !out.DirLocked && settings.ProgramImageDir != p.setting
	service := p.core.programImages
	if service == nil {
		return out, nil
	}
	out.Running = true
	var temporary bool
	if out.Dir, temporary = service.Dir(); temporary {
		out.DirSource = tv.ProgramImageDirTemporary
	} else {
		out.DirSource = p.source
	}
	var err error
	out.Images, out.Bytes, err = service.Usage(ctx)
	return out, err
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
