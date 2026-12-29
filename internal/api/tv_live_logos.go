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
// directory (falling back to os.TempDir at Start when that sibling cannot be
// opened). Turning live channels off stops its images on this server at once.
func newLiveTVImages(deps Dependencies, core *liveTV, dirEnv, name string, cfg channellogo.Config) *channellogo.Service {
	server := deps.CurrentConfig()
	cfg.Dir, cfg.FallbackDir = liveTVImageConfig(dirEnv, name, server.Playback.TranscodeDir)
	cfg.Secret = server.Auth.JWTSecret
	cfg.Requests = channellogo.SourceRequests{
		Sources: func() livetv.SourceStore { return core.Sources },
		Guides:  func() livetv.GuideStore { return core.GuideStore },
	}.Request
	cfg.Shared, cfg.Former = liveTVSharedImages(deps), liveTVFormerImages(deps)
	cfg.LiveEnabled, cfg.Log = core.LiveEnabled, slog.Default()
	service := channellogo.New(cfg)
	core.OnSettingsWritten(service.SettingsWritten)
	return service
}

// liveTVImageConfig returns the primary cache directory and lazy fallback
// resolver for a Live TV image service without touching the disk. An explicit
// environment variable is returned verbatim (cleaned) with a nil fallback.
// Otherwise the default is a sibling of transcodeDir so existing caches stay
// put, with os.TempDir()/name resolved at Start when that sibling cannot be
// opened, provided the fallback resolves outside transcodeDir so
// orphaned-transcode cleanup cannot remove it.
func liveTVImageConfig(dirEnv, name, transcodeDir string) (dir string, fallback func() string) {
	if explicit := os.Getenv(dirEnv); explicit != "" {
		return filepath.Clean(explicit), nil
	}
	if transcodeDir == "" {
		transcodeDir = config.DefaultTranscodeDir
	}
	cleanTranscode := filepath.Clean(transcodeDir)
	dir = filepath.Join(filepath.Dir(cleanTranscode), name)
	return dir, func() string {
		return liveTVImageFallbackDir(dir, name, cleanTranscode)
	}
}

// liveTVImageFallbackDir returns os.TempDir()/name if and only if its actual
// resolved location is distinct from dir and disjoint from transcodeDir in both
// directions (accounting for relative paths, symlink aliases, and not-yet-created
// leaf directories): neither inside transcodeDir (where orphaned-transcode
// cleanup would reap the cache) nor containing transcodeDir (where cache load's
// stray-entry sweep would delete transcode files). If either path cannot be
// resolved, it fails closed and returns "".
func liveTVImageFallbackDir(dir, name, transcodeDir string) string {
	candidate := filepath.Join(filepath.Clean(os.TempDir()), name)
	if candidate == dir {
		return ""
	}
	resolvedTranscode, err := resolveActualPath(transcodeDir)
	if err != nil {
		return ""
	}
	resolvedCandidate, err := resolveActualPath(candidate)
	if err != nil {
		return ""
	}
	if pathWithin(resolvedTranscode, resolvedCandidate) || pathWithin(resolvedCandidate, resolvedTranscode) {
		return ""
	}
	if resolvedDir, err := resolveActualPath(dir); err == nil && resolvedCandidate == resolvedDir {
		return ""
	}
	return candidate
}

// resolveActualPath converts p to an absolute path and resolves symlinks along
// its deepest existing ancestor, re-appending any ordinary non-existent leaf
// segments. Dangling symlink components are rejected so fallback checks fail
// closed instead of treating a symlink's missing target as an absent directory.
func resolveActualPath(p string) (string, error) {
	abs, err := filepath.Abs(p)
	if err != nil {
		return "", err
	}
	cur := filepath.Clean(abs)
	var tail []string
	for {
		resolved, err := filepath.EvalSymlinks(cur)
		if err == nil {
			for i := len(tail) - 1; i >= 0; i-- {
				resolved = filepath.Join(resolved, tail[i])
			}
			return filepath.Clean(resolved), nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
		if _, lstatErr := os.Lstat(cur); lstatErr == nil { //nolint:gosec // G703: cur is a cleaned operator-configured or os.TempDir path checked for dangling symlinks
			return "", err
		} else if !errors.Is(lstatErr, fs.ErrNotExist) {
			return "", lstatErr
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return "", err
		}
		tail = append(tail, filepath.Base(cur))
		cur = parent
	}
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
