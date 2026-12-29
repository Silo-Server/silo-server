package playback

import (
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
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
)

// siloFFmpegLibDir holds silo-ffmpeg's legacy Media SDK runtime, for Gen8 to
// Gen11 Intel graphics, which the oneVPL dispatcher does not scan by itself.
const siloFFmpegLibDir = "/opt/silo-ffmpeg/lib"

// ffmpegEnvWarned latches PrepareFFmpegEnvironment's repeated warnings.
var ffmpegEnvWarned sync.Map

// PrepareFFmpegEnvironment adjusts this process's environment, which every
// FFmpeg it starts inherits, for the FFmpeg build the image ships: it carries
// over the driver settings the previous package read, drops its driver
// directory where it is gone, and makes silo-ffmpeg's legacy Intel runtime
// reachable outside the image. Each change is logged once. It is idempotent,
// so every config load may call it.
func PrepareFFmpegEnvironment(logger *slog.Logger) {
	prepareFFmpegEnvironment(logger, ffmpegEnvironment{
		lookup: os.LookupEnv,
		set:    func(key, value string) { _ = os.Setenv(key, value) },
		unset:  func(key string) { _ = os.Unsetenv(key) },
		exists: func(path string) bool { _, err := os.Stat(path); return err == nil },
		warned: &ffmpegEnvWarned,
	})
}

type ffmpegEnvironment struct {
	lookup func(string) (string, bool)
	set    func(key, value string)
	unset  func(key string)
	exists func(path string) bool
	warned *sync.Map
}

func prepareFFmpegEnvironment(logger *slog.Logger, env ffmpegEnvironment) {
	dropOldDriverDir(logger, env)
	carryOldDriverName(logger, env)
	setOneVPLSearchPath(logger, env)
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
