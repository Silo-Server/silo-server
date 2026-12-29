//go:build darwin

package nodeinstall

import (
	"bytes"
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/siloffmpeg"
)

// siloFFmpegDownloadTimeout bounds the Silo FFmpeg download and unpack.
const siloFFmpegDownloadTimeout = 10 * time.Minute

// siloFFmpegCheckTimeout bounds the run that checks an unpacked Silo FFmpeg
// starts on this Mac.
const siloFFmpegCheckTimeout = 30 * time.Second

// siloFFmpegCheckFilter is a filter only Silo FFmpeg's macOS build has, so a
// binary that lists it is the build the node expects and loaded its libraries.
const siloFFmpegCheckFilter = "silo_tonemap_vt"

// prepareFFmpeg makes sure the installed node has an FFmpeg to run. It keeps
// the install's Silo FFmpeg when that already runs, and otherwise downloads and
// unpacks it beside the node, where FFmpeg discovery looks first. When that
// fails, an FFmpeg already on the Mac (MacOSFFmpegPaths) will do. added is the
// folder this run unpacked, or "" when it added none.
func (n nodeInstaller) prepareFFmpeg(ctx context.Context) (added string, err error) {
	dir := siloffmpeg.BundledDir(n.paths.dir)
	if checkSiloFFmpeg(ctx, siloffmpeg.BundledFFmpeg(n.paths.dir)) == nil {
		return "", nil
	}
	_, _ = fmt.Fprintf(n.out, "Downloading Silo FFmpeg %s…\n", siloffmpeg.MacOSVersion)
	fetchErr := fetchSiloFFmpeg(ctx, dir)
	if fetchErr == nil {
		return dir, nil
	}
	if ctx.Err() != nil {
		return "", fetchErr
	}
	fallback := installedMacOSFFmpeg()
	if fallback == "" {
		return "", fmt.Errorf("could not set up Silo FFmpeg: %w\n"+
			"Check that this Mac can reach github.com and run this again. "+
			"Or install Homebrew's FFmpeg with `brew install ffmpeg-full` and run this again, and the node uses that instead", fetchErr)
	}
	// A copy of this release that failed its check would still come first in
	// FFmpeg discovery.
	if err := os.RemoveAll(dir); err != nil {
		return "", fmt.Errorf("remove the Silo FFmpeg in %s, which does not run: %w", dir, err)
	}
	_, _ = fmt.Fprintf(n.out, "Could not set up Silo FFmpeg (%v), so the node uses %s. Run this again later to switch to Silo FFmpeg.\n", fetchErr, fallback)
	return "", nil
}

// fetchSiloFFmpeg downloads the pinned release into a staging folder beside
// dir, checks that it runs, and only then moves it to dir, so dir never holds
// a partial or unchecked copy.
func fetchSiloFFmpeg(ctx context.Context, dir string) error {
	ctx, cancel := context.WithTimeout(ctx, siloFFmpegDownloadTimeout)
	defer cancel()
	staged := dir + ".new"
	if err := os.RemoveAll(staged); err != nil {
		return err
	}
	if err := siloffmpeg.Fetch(ctx, http.DefaultClient, siloffmpeg.MacOSArchiveURL, siloffmpeg.MacOSArchiveSHA256, staged); err != nil {
		return err
	}
	if err := checkSiloFFmpeg(ctx, filepath.Join(staged, "bin", "ffmpeg")); err != nil {
		_ = os.RemoveAll(staged)
		return err
	}
	// dir may hold a copy that no longer runs; FFmpeg processes started from
	// it keep their open files.
	if err := os.RemoveAll(dir); err != nil {
		_ = os.RemoveAll(staged)
		return err
	}
	return os.Rename(staged, dir)
}

// checkSiloFFmpeg runs ffmpeg -filters and looks for siloFFmpegCheckFilter,
// which proves the binary and its bundled libraries load on this Mac.
func checkSiloFFmpeg(ctx context.Context, ffmpeg string) error {
	if _, err := os.Stat(ffmpeg); err != nil {
		return err
	}
	ctx, cancel := context.WithTimeout(ctx, siloFFmpegCheckTimeout)
	defer cancel()
	var stderr bytes.Buffer
	cmd := exec.CommandContext(ctx, ffmpeg, "-hide_banner", "-filters")
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		return fmt.Errorf("%s does not run on this Mac: %w: %s", ffmpeg, err, lastLine(stderr.String()))
	}
	if !bytes.Contains(out, []byte(" "+siloFFmpegCheckFilter+" ")) {
		return fmt.Errorf("%s has no %s filter", ffmpeg, siloFFmpegCheckFilter)
	}
	return nil
}

func lastLine(s string) string {
	s = strings.TrimSpace(s)
	if i := strings.LastIndexByte(s, '\n'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// installedMacOSFFmpeg is the first of MacOSFFmpegPaths on this Mac, or "".
func installedMacOSFFmpeg() string {
	for _, path := range playback.MacOSFFmpegPaths() {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	return ""
}

// dropOtherFFmpeg removes Silo FFmpeg folders other than this build's, once the
// new node is ready and no rollback can need an older node's copy.
func (n nodeInstaller) dropOtherFFmpeg() {
	keep := filepath.Base(siloffmpeg.BundledDir(n.paths.dir))
	entries, err := os.ReadDir(n.paths.dir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if e.Name() != keep && strings.HasPrefix(e.Name(), "ffmpeg-") {
			if err := os.RemoveAll(filepath.Join(n.paths.dir, e.Name())); err != nil {
				_, _ = fmt.Fprintf(n.out, "Could not remove the older Silo FFmpeg in %s: %v\n", e.Name(), err)
			}
		}
	}
}
