package handlers

import (
	"context"
	"os"
	"path/filepath"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/scantrigger"
)

const transcodeDirKey = "playback.transcode_dir"

// siloDataDirs hold Silo's own data wherever the settings point: per-user
// databases, and the bundled services of the all-in-one image. A folder of its
// own beside them, such as /config/silo/transcode, is a normal place for
// transcodes, so their parents are not listed.
var siloDataDirs = []string{
	"/var/lib/silo/userdb",
	"/config/postgres",
	"/config/redis",
	"/config/meilisearch",
}

// checkTranscodeDirSave refuses a save that moves the transcode directory to
// the top of the filesystem, or to a folder that holds or sits inside a
// library, the artwork or Silo's own data. Other content is no reason to
// refuse: /dev/shm and shared scratch disks are normal. A save that leaves the
// directory as it is checks nothing, so an older value does not block it. It
// runs before the save takes the settings lock, because resolving a library
// folder can wait on network storage.
func (h *AdminHandler) checkTranscodeDirSave(ctx context.Context, changes map[string]string, field string) error {
	if _, ok := changes[transcodeDirKey]; !ok {
		return nil
	}
	stored, err := h.SettingsRepo.GetAll(ctx)
	if err != nil {
		return err
	}
	prospective, _ := h.prospectiveSettings(stored, changes)
	after := h.effectiveAdminSettings(prospective)
	dir := after[transcodeDirKey]
	if dir == h.effectiveAdminSettings(stored)[transcodeDirKey] {
		return nil
	}
	if !filepath.IsAbs(dir) {
		return fieldError(field, "The transcode directory must be a full path, such as /tmp/silo-transcode.")
	}
	dir = resolveExisting(dir)
	if dir == filepath.Dir(dir) {
		return fieldError(field, "The transcode directory can't be the top of the filesystem. Choose a folder.")
	}

	data := append([]string{
		after[artworkLocalPathKey],
		after["jellyfin_compat.web_install_dir"],
		// Unset, the plugin cache is a temporary folder Silo fills again.
		strings.TrimSpace(os.Getenv("SILO_PLUGIN_CACHE_DIR")),
	}, siloDataDirs...)
	if path := overlappingPath(dir, data); path != "" {
		return fieldError(field, "The transcode directory can't contain or be inside "+path+", where Silo keeps its data. Choose another folder.")
	}
	libraries, err := h.libraryPaths(ctx)
	if err != nil {
		return err
	}
	if path := overlappingPath(dir, libraries); path != "" {
		return fieldError(field, "The transcode directory can't contain or be inside the library folder "+path+". Choose another folder.")
	}
	return nil
}

func (h *AdminHandler) libraryPaths(ctx context.Context) ([]string, error) {
	if h.pool == nil {
		return nil, nil
	}
	return catalog.NewFolderRepository(h.pool).DistinctLibraryPaths(ctx)
}

// overlappingPath returns the first of paths that is dir, holds it or sits
// inside it, or "". dir is already resolved.
func overlappingPath(dir string, paths []string) string {
	for _, path := range paths {
		if path == "" {
			continue
		}
		resolved := resolveExisting(path)
		if scantrigger.PathWithinRoot(dir, resolved) || scantrigger.PathWithinRoot(resolved, dir) {
			return path
		}
	}
	return ""
}

// resolveExisting resolves the symbolic links in the part of path that exists.
// The all-in-one image links /var/lib/silo to /config/silo, and a new
// transcode directory often does not exist yet. A library path can be relative,
// and only absolute paths compare.
func resolveExisting(path string) string {
	if abs, err := filepath.Abs(path); err == nil {
		path = abs
	}
	missing := ""
	for dir := path; ; dir = filepath.Dir(dir) {
		if resolved, err := fspath.EvalSymlinks(dir); err == nil {
			return filepath.Join(resolved, missing)
		}
		if dir == filepath.Dir(dir) {
			return path
		}
		missing = filepath.Join(filepath.Base(dir), missing)
	}
}
