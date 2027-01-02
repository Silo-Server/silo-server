package playback

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"

	"github.com/Silo-Server/silo-server/internal/tonemap"
)

// Environment variables the hardware runtimes FFmpeg loads read.
const (
	// oneVPLSearchPathVar adds a directory the oneVPL dispatcher scans for a
	// QSV runtime.
	oneVPLSearchPathVar = "ONEVPL_SEARCH_PATH"
	// libvaDriversPathVar and libvaDriverNameVar choose libva's VA-API driver
	// directory and driver.
	libvaDriversPathVar = "LIBVA_DRIVERS_PATH"
	libvaDriverNameVar  = "LIBVA_DRIVER_NAME"
	// oldPackageDriverNameVar is the driver-name variable the FFmpeg package
	// the image shipped before read in place of LIBVA_DRIVER_NAME, and
	// oldPackageDriverDir the driver directory it carried. Operators set both
	// to pick a driver; the image's libva reads neither.
	oldPackageDriverNameVar = "LIBVA_DRIVER_NAME_JELLYFIN"
	oldPackageDriverDir     = "/usr/lib/jellyfin-ffmpeg/lib/dri"

	// Persistent GPU shader and kernel cache environment variables.
	neoCachePersistentVar    = "NEO_CACHE_PERSISTENT"
	neoCacheDirVar           = "NEO_CACHE_DIR"
	clCacheDirVar            = "cl_cache_dir"
	mesaShaderCacheDirVar    = "MESA_SHADER_CACHE_DIR"
	mesaShaderCacheDisable   = "MESA_SHADER_CACHE_DISABLE"
	cudaCachePathVar         = "CUDA_CACHE_PATH"
	cudaCacheMaxSizeVar      = "CUDA_CACHE_MAXSIZE"
	xdgCacheHomeVar          = "XDG_CACHE_HOME"
	homeEnvVar               = "HOME"
	defaultCUDACacheMaxBytes = "2147483648"
)

// siloFFmpegLibDir holds silo-ffmpeg's legacy Media SDK runtime, for Gen8 to
// Gen11 Intel graphics, which the oneVPL dispatcher does not scan by itself.
const siloFFmpegLibDir = "/opt/silo-ffmpeg/lib"

// ffmpegEnvWarned latches PrepareFFmpegEnvironment's repeated warnings.
var ffmpegEnvWarned sync.Map

// PrepareFFmpegEnvironment adjusts this process's environment, which every
// FFmpeg it starts inherits, for the FFmpeg build the image ships: it carries
// over the driver settings the previous package read, drops its driver
// directory where it is gone, makes silo-ffmpeg's legacy Intel runtime
// reachable outside the image, and pre-creates persistent GPU shader/kernel
// cache directories when operators have not set explicit overrides. Each
// change is logged once. It is idempotent, so every config load may call it.
func PrepareFFmpegEnvironment(logger *slog.Logger) {
	if logger == nil {
		logger = slog.Default()
	}
	prepareFFmpegEnvironment(logger, ffmpegEnvironment{
		lookup:      os.LookupEnv,
		set:         func(key, value string) { _ = os.Setenv(key, value) },
		unset:       func(key string) { _ = os.Unsetenv(key) },
		exists:      func(path string) bool { _, err := os.Stat(path); return err == nil },
		mkdirAll:    os.MkdirAll,
		writableDir: isWritableDir,
		gpuCacheDir: tonemap.GPUCacheDir,
		warned:      &ffmpegEnvWarned,
	})
}

type ffmpegEnvironment struct {
	lookup      func(string) (string, bool)
	set         func(key, value string)
	unset       func(key string)
	exists      func(path string) bool
	mkdirAll    func(path string, perm os.FileMode) error
	writableDir func(path string) bool
	gpuCacheDir func() string
	warned      *sync.Map
}

func prepareFFmpegEnvironment(logger *slog.Logger, env ffmpegEnvironment) {
	dropOldDriverDir(logger, env)
	carryOldDriverName(logger, env)
	setOneVPLSearchPath(logger, env)
	configureGPUCacheEnvironment(env)
}

func configureGPUCacheEnvironment(env ffmpegEnvironment) {
	if env.gpuCacheDir == nil || env.mkdirAll == nil {
		return
	}
	base := strings.TrimSpace(env.gpuCacheDir())
	if base == "" {
		return
	}
	setIfUnset := func(key, value string) {
		if current, ok := env.lookup(key); !ok || strings.TrimSpace(current) == "" {
			env.set(key, value)
		}
	}

	neoDir := filepath.Join(base, "neo")
	mesaDir := filepath.Join(base, "mesa")
	cudaDir := filepath.Join(base, "cuda")
	libplaceboDir := filepath.Join(base, "libplacebo")
	xdgDir := filepath.Join(base, "xdg")

	// Intel NEO silently disables caching if NEO_CACHE_DIR does not already
	// exist on disk; pre-create every cache subdirectory before exporting it.
	if env.mkdirAll(neoDir, 0o755) == nil {
		setIfUnset(neoCachePersistentVar, "1")
		setIfUnset(neoCacheDirVar, neoDir)
		setIfUnset(clCacheDirVar, neoDir)
	}
	if env.mkdirAll(mesaDir, 0o755) == nil {
		setIfUnset(mesaShaderCacheDirVar, mesaDir)
		setIfUnset(mesaShaderCacheDisable, "false")
	}
	if env.mkdirAll(cudaDir, 0o755) == nil {
		setIfUnset(cudaCachePathVar, cudaDir)
		setIfUnset(cudaCacheMaxSizeVar, defaultCUDACacheMaxBytes)
	}
	_ = env.mkdirAll(libplaceboDir, 0o755)
	if env.mkdirAll(xdgDir, 0o755) == nil {
		if current, ok := env.lookup(xdgCacheHomeVar); !ok || strings.TrimSpace(current) == "" {
			home, hasHome := env.lookup(homeEnvVar)
			if !hasHome || !isWritableHomeDir(home, env.writableDir) {
				env.set(xdgCacheHomeVar, xdgDir)
			}
		}
	}
}

func isWritableHomeDir(home string, writableDir func(string) bool) bool {
	home = strings.TrimSpace(home)
	if home == "" {
		return false
	}
	clean := filepath.Clean(home)
	if clean == "/" || clean == "/nonexistent" {
		return false
	}
	if writableDir == nil {
		return false
	}
	return writableDir(clean)
}

func isWritableDir(dir string) bool {
	info, err := os.Stat(dir)
	if err != nil || !info.IsDir() {
		return false
	}
	probe, err := os.CreateTemp(dir, ".silo-writable-*")
	if err != nil {
		return false
	}
	name := probe.Name()
	_ = probe.Close()
	_ = os.Remove(name)
	return true
}

// dropOldDriverDir takes the previous package's driver directory out of
// LIBVA_DRIVERS_PATH when it is gone: libva would otherwise load no driver.
func dropOldDriverDir(logger *slog.Logger, env ffmpegEnvironment) {
	value, ok := env.lookup(libvaDriversPathVar)
	if !ok {
		return
	}
	var kept []string
	removed := false
	for _, dir := range strings.Split(value, ":") {
		switch {
		case dir == "":
			// libva reads a set but empty variable as no directory at all.
		case filepath.Clean(dir) == oldPackageDriverDir && !env.exists(oldPackageDriverDir):
			removed = true
		default:
			kept = append(kept, dir)
		}
	}
	if !removed {
		return
	}
	if len(kept) == 0 {
		env.unset(libvaDriversPathVar)
	} else {
		env.set(libvaDriversPathVar, strings.Join(kept, ":"))
	}
	logger.Warn(libvaDriversPathVar+" names the previous FFmpeg package's driver directory, which this install does not have; "+
		"it is left out so the system VA-API drivers load. Remove it from the environment.",
		"was", value, "now", strings.Join(kept, ":"))
}

// carryOldDriverName moves the previous package's driver-name variable to
// the standard one, or says it is ignored when the standard one is set.
func carryOldDriverName(logger *slog.Logger, env ffmpegEnvironment) {
	old, ok := env.lookup(oldPackageDriverNameVar)
	if !ok || old == "" {
		return
	}
	current, set := env.lookup(libvaDriverNameVar)
	if !set || current == "" {
		env.set(libvaDriverNameVar, old)
		logger.Warn(oldPackageDriverNameVar+" is no longer read; its driver is used through "+libvaDriverNameVar+". Rename the variable.",
			"driver", old)
		return
	}
	if current == old {
		return
	}
	if _, seen := env.warned.LoadOrStore(oldPackageDriverNameVar+"\x00"+old+"\x00"+current, struct{}{}); !seen {
		logger.Warn(oldPackageDriverNameVar+" is no longer read and is ignored; "+libvaDriverNameVar+" chooses the driver. Remove it.",
			"ignored", old, "driver", current)
	}
}

// setOneVPLSearchPath points the oneVPL dispatcher at silo-ffmpeg's legacy
// Media SDK runtime when nothing else set the search path.
func setOneVPLSearchPath(logger *slog.Logger, env ffmpegEnvironment) {
	if _, ok := env.lookup(oneVPLSearchPathVar); ok || !env.exists(filepath.Join(siloFFmpegLibDir, "libmfxhw64.so.1")) {
		return
	}
	env.set(oneVPLSearchPathVar, siloFFmpegLibDir)
	logger.Info(oneVPLSearchPathVar+" set so QSV on Gen8 to Gen11 Intel graphics finds silo-ffmpeg's Media SDK runtime",
		"path", siloFFmpegLibDir)
}
