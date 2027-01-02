package handlers

import (
	"context"
	"errors"
	"io/fs"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// TVProgramImageStorage says how this server saves program images now.
type TVProgramImageStorage interface {
	ProgramImageStatus(ctx context.Context, settings tv.Settings) (tv.ProgramImageStatus, error)
}

// SetProgramImages installs how this server saves program images, and what
// refuses a folder. Without it a bucket cannot be chosen.
func (h *TVSettingsHandler) SetProgramImages(storage TVProgramImageStorage, checkDir func(ctx context.Context, dir string) error) {
	h.programImages, h.checkProgramImageDir = storage, checkDir
}

// Members of the settings patch that a refusal names.
const (
	fieldProgramImageStorage = "program_image_storage"
	fieldProgramImageDir     = "program_image_dir"
	fieldProgramImageSaving  = "program_image_saving"
)

// checkProgramImages refuses a write that would save program images where
// they cannot be. What the write leaves as it is, is not checked, so an older
// value blocks no other setting. It touches the disk, so it runs before the
// write takes the settings lock.
func (h *TVSettingsHandler) checkProgramImages(ctx context.Context, patch tv.SettingsPatch) error {
	if patch.ProgramImageStorage == nil && patch.ProgramImageSaving == nil && patch.ProgramImageDir == nil {
		return nil
	}
	current, err := h.reader.Settings(ctx)
	if err != nil {
		return err
	}
	after, err := current.Apply(patch)
	if err != nil {
		return nil //nolint:nilerr // refused under the lock, naming its field
	}
	status := tv.ProgramImageStatus{}
	if h.programImages != nil {
		if status, err = h.programImages.ProgramImageStatus(ctx, current); err != nil {
			return err
		}
	}
	if after.ProgramImageStorage == tv.ProgramImagesInBucket && current.ProgramImageStorage != after.ProgramImageStorage && !status.BucketAvailable {
		return fieldError(fieldProgramImageStorage, "Guide pictures can be saved to a bucket only when artwork is. Set up a storage bucket for artwork first.")
	}
	if after.ProgramImageStorage == tv.ProgramImagesInBucket && after.ProgramImageSaving == tv.ProgramImagesAhead &&
		(patch.ProgramImageStorage != nil || patch.ProgramImageSaving != nil) {
		return fieldError(fieldProgramImageSaving, "Pictures can be saved ahead of time only on this server, because a storage provider can charge for every upload.")
	}
	if after.ProgramImageDir == current.ProgramImageDir {
		return nil
	}
	if status.DirLocked {
		return fieldError(fieldProgramImageDir, "The folder is set by the server's environment and can't be changed here.")
	}
	if after.ProgramImageDir == "" || h.checkProgramImageDir == nil {
		return nil
	}
	return h.checkProgramImageDir(ctx, after.ProgramImageDir)
}

// CheckTVProgramImageDir refuses a folder program images cannot be saved in:
// one that overlaps a library, the artwork, the transcode directory or Silo's
// own data, or that this server cannot write to.
func (h *AdminHandler) CheckTVProgramImageDir(ctx context.Context, dir string) error {
	refuse := func(why string) error { return fieldError(fieldProgramImageDir, why) }
	if !filepath.IsAbs(dir) {
		return refuse("The folder must be a full path, such as /var/lib/silo/cache/tv-program-images.")
	}
	// Where the folder really is decides what it overlaps; the path as it is
	// entered is what the cache opens, which refuses a link.
	entered := filepath.Clean(dir)
	dir = resolveExisting(entered)
	if dir == filepath.Dir(dir) {
		return refuse("The folder can't be the top of the filesystem. Choose a folder.")
	}
	stored, err := h.SettingsRepo.GetAll(ctx)
	if err != nil {
		return err
	}
	settings := h.effectiveAdminSettings(stored)
	if path := overlappingPath(dir, append([]string{settings[artworkLocalPathKey], settings[transcodeDirKey], settings["jellyfin_compat.web_install_dir"],
		strings.TrimSpace(os.Getenv("SILO_PLUGIN_CACHE_DIR"))},
		siloDataDirs...)); path != "" {
		return refuse("The folder can't contain or be inside " + path + ", where Silo keeps other data. Choose another folder.")
	}
	libraries, err := h.libraryPaths(ctx)
	if err != nil {
		return err
	}
	if path := overlappingPath(dir, libraries); path != "" {
		return refuse("The folder can't contain or be inside the library folder " + path + ". Choose another folder.")
	}
	switch err := channellogo.CheckDir(entered); {
	case err == nil:
		return nil
	case errors.Is(err, fs.ErrPermission):
		return refuse("Silo doesn't have permission to write to this folder.")
	case errors.Is(err, syscall.EROFS):
		return refuse("This folder is read-only.")
	case errors.Is(err, syscall.ENOSPC):
		return refuse("The disk this folder is on is full.")
	default:
		return refuse("Silo can't use this folder: " + err.Error() + ".")
	}
}

// ReadTVProgramImages reads how this server saves program images.
func (h *TVSettingsHandler) ReadTVProgramImages(ctx context.Context) (tv.ProgramImageStatus, error) {
	if h.programImages == nil {
		return tv.ProgramImageStatus{Storage: tv.ProgramImagesOnServer}, nil
	}
	settings, err := h.reader.Settings(ctx)
	if err != nil {
		return tv.ProgramImageStatus{}, err
	}
	return h.programImages.ProgramImageStatus(ctx, settings)
}

// ClearTVProgramImages lets go of every program image saved until now: on this
// server at once, on the others when they next read the settings, and in the
// bucket. Each is fetched again when it is next seen.
func (h *TVSettingsHandler) ClearTVProgramImages(ctx context.Context) (tv.ProgramImageStatus, error) {
	now := strconv.FormatInt(time.Now().UnixMilli(), 10)
	if err := h.store.UpdateAtomic(ctx, func(map[string]string) (map[string]string, error) {
		return map[string]string{tv.SettingProgramImagesClearedAt: now}, nil
	}); err != nil {
		return tv.ProgramImageStatus{}, err
	}
	if h.written != nil {
		h.written(context.WithoutCancel(ctx))
	}
	return h.ReadTVProgramImages(ctx)
}
