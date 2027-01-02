package api

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/apiv2"
	"github.com/Silo-Server/silo-server/internal/blobstore"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// The logos part of the live core: the logos live sources name for their
// channels, fetched by the server ahead of viewers (warmed) or on a
// viewer's first request, kept on its disk and served from its own route
// (channellogo). It needs the database and the server's signing
// secret; without either it is left out and live channels show their
// monograms.
func init() {
	registerLiveTVPart(liveTVPart{Name: "logos", Build: buildLiveTVLogos, Start: startLiveTVLogos, Close: closeLiveTVLogos})
}

// ChannelLogoDirEnv names the directory the logo cache is kept in. By
// default it is beside the transcode directory.
const ChannelLogoDirEnv = "SILO_TV_LOGO_CACHE_DIR"

func buildLiveTVLogos(deps Dependencies, core *liveTV) error {
	if !liveTVImagesPossible(deps) {
		return nil
	}
	store := channellogo.NewStore(deps.DB, deps.SecretCipher)
	// Without a shared store each server warms its own cache, at start and
	// after each refresh it reads in the database, whichever server ran it;
	// with one, one server warms it for the deployment.
	core.logos = newLiveTVImages(deps, core, ChannelLogoDirEnv, "tv-channel-logos", channellogo.Config{Candidates: store, Warm: store})
	return nil
}

func startLiveTVLogos(ctx context.Context, core *liveTV) error {
	core.logos = startLiveTVImages(ctx, core.logos, "channel logos")
	return nil
}

func closeLiveTVLogos(_ context.Context, core *liveTV) error {
	if core.logos != nil {
		return core.logos.Close()
	}
	return nil
}

// liveTVImagesPossible reports that the server has what an image service
// needs: the database, the cipher the addresses are sealed with, and the
// secret its URLs are signed with.
func liveTVImagesPossible(deps Dependencies) bool {
	cfg := deps.CurrentConfig()
	return deps.DB != nil && deps.SecretCipher != nil && cfg != nil && cfg.Auth.JWTSecret != ""
}

// newLiveTVImages makes an image service of the kind cfg names, cached in
// the directory dirEnv names or, by default, in name beside the transcode
// directory (falling back to a fresh private directory under os.TempDir at
// Start when that sibling cannot be opened). Turning live channels off stops
// its images on this server at once.
func newLiveTVImages(deps Dependencies, core *liveTV, dirEnv, name string, cfg channellogo.Config) *channellogo.Service {
	cfg.Dir, cfg.FallbackParent = liveTVImageConfig(dirEnv, name, deps.CurrentConfig().Playback.TranscodeDir)
	cfg.Shared, cfg.Former = liveTVSharedImages(deps), liveTVFormerImages(deps)
	return newLiveTVImageService(deps, core, cfg)
}

// newLiveTVImageService is newLiveTVImages of a configuration that says where
// its images are kept.
func newLiveTVImageService(deps Dependencies, core *liveTV, cfg channellogo.Config) *channellogo.Service {
	server := deps.CurrentConfig()
	cfg.Secret = server.Auth.JWTSecret
	cfg.Requests = channellogo.SourceRequests{
		Sources: func() livetv.SourceStore { return core.Sources },
		Guides:  func() livetv.GuideStore { return core.GuideStore },
	}.Request
	cfg.LiveEnabled, cfg.Log = core.LiveEnabled, slog.Default()
	service := channellogo.New(cfg)
	core.OnSettingsWritten(service.SettingsWritten)
	return service
}

// liveTVImageConfig returns the primary cache directory and lazy fallback
// parent resolver for a Live TV image service without touching the disk. An
// explicit environment variable is returned verbatim (cleaned) with a nil
// fallback. Otherwise the default is a sibling of transcodeDir so existing
// caches stay put, with a fresh private directory created under os.TempDir at
// Start when that sibling cannot be opened, provided os.TempDir resolves
// outside transcodeDir and the live HLS scratch root so neither cleanup sweep
// can remove it.
func liveTVImageConfig(dirEnv, name, transcodeDir string) (dir string, fallbackParent func() string) {
	if explicit := os.Getenv(dirEnv); explicit != "" {
		return filepath.Clean(explicit), nil
	}
	if transcodeDir == "" {
		transcodeDir = config.DefaultTranscodeDir
	}
	cleanTranscode := filepath.Clean(transcodeDir)
	dir = filepath.Join(filepath.Dir(cleanTranscode), name)
	return dir, func() string {
		return liveTVImageFallbackParent(transcodeDir)
	}
}

// liveTVImageFallbackParent returns the resolved os.TempDir directory when it
// exists and is outside transcodeDir and the live HLS scratch root (checking
// both raw and cleaned forms, with POSIX ".." resolution and dangling-symlink
// rejection). Because Service.Start creates a fresh unique 0700 directory
// inside the returned parent (os.MkdirTemp) and removes it on Close, the
// fallback cache never sweeps or collides with pre-existing files, symlinks,
// or sibling playback/scratch directories under os.TempDir.
func liveTVImageFallbackParent(transcodeDir string) string {
	resolvedTempDir, err := resolvePOSIXPath(os.TempDir())
	if err != nil {
		return ""
	}
	info, statErr := os.Stat(resolvedTempDir)
	if statErr != nil || !info.IsDir() {
		return ""
	}
	excluded := []string{transcodeDir}
	if cleanTranscode := filepath.Clean(transcodeDir); cleanTranscode != transcodeDir {
		excluded = append(excluded, cleanTranscode)
	}
	if rawScratch := os.Getenv(playback.LiveScratchEnv); rawScratch != "" {
		excluded = append(excluded, rawScratch)
		if cleanScratch := filepath.Clean(rawScratch); cleanScratch != rawScratch {
			excluded = append(excluded, cleanScratch)
		}
	} else {
		excluded = append(excluded, playback.LiveScratchRoot(transcodeDir))
	}
	for _, excl := range excluded {
		resolvedExcl, err := resolvePOSIXPath(excl)
		if err != nil {
			return ""
		}
		if pathWithin(resolvedExcl, resolvedTempDir) {
			return ""
		}
	}
	return resolvedTempDir
}

const maxSymlinkHops = 255

// resolvePOSIXPath resolves symlinks component by component using POSIX
// semantics: ".." is applied only after preceding symlinks have been resolved,
// never collapsed lexically beforehand. Dangling symlink components, symlink
// loops, non-directory intermediate components, and ".." through absent
// directories are rejected so fallback checks fail closed.
func resolvePOSIXPath(p string) (string, error) {
	var cur string
	var queue []string
	if filepath.IsAbs(p) {
		cur, queue = splitRawAbsPath(p)
	} else {
		cwd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		var cwdSegs []string
		cur, cwdSegs = splitRawAbsPath(cwd)
		queue = append(cwdSegs, splitRawRelPath(p)...)
	}
	links := 0
	for len(queue) > 0 {
		seg := queue[0]
		queue = queue[1:]
		if seg == "" || seg == "." {
			continue
		}
		if seg == ".." {
			cur = filepath.Dir(cur)
			continue
		}
		next := filepath.Join(cur, seg)
		info, lstatErr := os.Lstat(next) //nolint:gosec // G703: next is a resolved operator-configured or os.TempDir path component
		if lstatErr != nil {
			if !errors.Is(lstatErr, fs.ErrNotExist) {
				return "", lstatErr
			}
			// Ordinary absent leaf: remaining segments cannot exist under it,
			// and ".." through an absent directory is not a valid POSIX path.
			cur = next
			for _, rem := range queue {
				if rem == "" || rem == "." {
					continue
				}
				if rem == ".." {
					return "", lstatErr
				}
				cur = filepath.Join(cur, rem)
			}
			return filepath.Clean(cur), nil
		}
		if info.Mode()&fs.ModeSymlink != 0 {
			if _, statErr := os.Stat(next); statErr != nil { //nolint:gosec // G703: reject dangling or unreadable symlink targets
				return "", statErr
			}
			links++
			if links > maxSymlinkHops {
				return "", errors.New("too many symlinks")
			}
			target, readErr := os.Readlink(next)
			if readErr != nil {
				return "", readErr
			}
			var targetSegs []string
			if filepath.IsAbs(target) {
				cur, targetSegs = splitRawAbsPath(target)
			} else {
				targetSegs = splitRawRelPath(target)
			}
			queue = append(targetSegs, queue...)
			continue
		}
		if len(queue) > 0 && !info.IsDir() {
			return "", errors.New("not a directory")
		}
		cur = next
	}
	return filepath.Clean(cur), nil
}

// splitRawAbsPath splits an uncleaned absolute path into its root (e.g. "/")
// and raw path components without collapsing "..".
func splitRawAbsPath(abs string) (string, []string) {
	vol := filepath.VolumeName(abs)
	rest := strings.TrimPrefix(abs, vol)
	sep := string(filepath.Separator)
	root := vol + sep
	return root, splitRawRelPath(rest)
}

// splitRawRelPath splits an uncleaned path into raw components, dropping empty
// and "." segments while preserving "..".
func splitRawRelPath(rel string) []string {
	sep := string(filepath.Separator)
	parts := strings.Split(rel, sep)
	out := make([]string, 0, len(parts))
	for _, part := range parts {
		if part == "" || part == "." {
			continue
		}
		out = append(out, part)
	}
	return out
}

// pathWithin reports whether target is equal to or nested inside base.
func pathWithin(base, target string) bool {
	rel, err := filepath.Rel(base, target)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

// startLiveTVImages starts service, which may be nil, and answers it, or nil
// when its cache directory cannot be opened: live channels play without
// images.
func startLiveTVImages(ctx context.Context, service *channellogo.Service, what string) *channellogo.Service {
	if service == nil {
		return nil
	}
	if err := service.Start(ctx); err != nil {
		slog.WarnContext(ctx, "TV images are off: their cache directory could not be opened", "component", "tv", "images", what, "error", err)
		return nil
	}
	return service
}

// installChannelLogos gives the logo route, the viewer reads and the admin
// channel reads the core's logo service. The route is registered whatever
// is in the build and answers not found without it.
func installChannelLogos(core *liveTV, v2 *apiv2.Dependencies, viewer *handlers.TVViewerHandler, admin *handlers.TVAdminHandler) {
	v2.TVChannelLogos = func() apiv2.TVChannelLogoService {
		if service := core.logos; service != nil {
			return service
		}
		return nil
	}
	logos := func() handlers.TVLiveLogos {
		if service := core.logos; service != nil {
			return service
		}
		return nil
	}
	if viewer != nil {
		viewer.SetLiveLogos(logos)
	}
	if admin != nil {
		admin.SetLiveLogos(logos)
		if sources := core.sourcesPart.admin; sources != nil {
			sources.SetLogos(admin.AdminChannelLogos)
		}
	}
}

// liveTVSharedImages is where TV images are kept for the whole deployment:
// its assets store, when that is object storage, as posters are, read by
// clients through the artwork resolver in whichever delivery mode it has.
// Nil, and each server keeps its own on disk, when artwork is on a local
// disk, which other servers cannot read.
func liveTVSharedImages(deps Dependencies) *channellogo.Shared {
	if deps.DB == nil || deps.Blobs.Assets == nil || deps.ArtworkResolver == nil || deps.ArtworkBackend != blobstore.BackendS3 {
		return nil
	}
	return &channellogo.Shared{Index: channellogo.PGIndex{DB: deps.DB}, Store: deps.Blobs.Assets, Resolver: deps.ArtworkResolver,
		Lease: channellogo.PGLease{DB: deps.DB}}
}

// liveTVFormerImages is the record of a shared store a deployment whose
// artwork is no longer in object storage had: its images are let go, and
// the collector removes any copies a storage move brought. Nil when the
// store is shared, or there is no database.
func liveTVFormerImages(deps Dependencies) channellogo.SharedIndex {
	if deps.DB == nil || liveTVSharedImages(deps) != nil {
		return nil
	}
	return channellogo.PGIndex{DB: deps.DB}
}
