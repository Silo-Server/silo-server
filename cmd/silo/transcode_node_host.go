package main

import (
	"context"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// warnedHostSettings remembers which cluster values a node already warned
// about, so a configuration poll does not repeat the warning.
var warnedHostSettings sync.Map

// adaptNodeConfigToHost makes the cluster's host-specific settings fit a Mac
// node: a path the Linux servers use (an FFmpeg binary, a transcode or
// download directory, a render device) usually does not exist on the Mac, and
// a node that used it would fail every job. Each value that does not work
// here gives way to the Mac's own default, with one warning. Other hosts keep
// the cluster's values, as an administrator sets them per node there.
func adaptNodeConfigToHost(cfg *config.Config) {
	if runtime.GOOS != darwinGOOS {
		return
	}
	if path := cfg.Playback.FFmpegPath; path != "" && !executable(path) {
		warnHostSetting("playback.ffmpeg_path", path)
		cfg.Playback.FFmpegPath = playback.ResolveFFmpegPath("")
	}
	if dir := cfg.Playback.TranscodeDir; dir != "" && !usableDir(dir) {
		warnHostSetting("playback.transcode_dir", dir)
		cfg.Playback.TranscodeDir = filepath.Join(os.TempDir(), "silo-transcode")
	}
	if dir := cfg.Download.ArtifactDir; dir != "" && !usableDir(dir) {
		warnHostSetting("download.artifact_dir", dir)
		cfg.Download.ArtifactDir = filepath.Join(os.TempDir(), "silo-downloads")
	}
	// VideoToolbox takes no device path; a Linux render node path only
	// confuses the capability probe.
	if device := cfg.Playback.HWDevice; device != "" {
		if _, err := os.Stat(device); err != nil {
			warnHostSetting("playback.hw_device", device)
			cfg.Playback.HWDevice = ""
		}
	}
}

const darwinGOOS = "darwin"

// executable reports whether path runs here: an executable file at that
// path, or a bare command name found on PATH, as starting FFmpeg finds it.
func executable(path string) bool {
	_, err := exec.LookPath(strings.TrimSpace(path))
	return err == nil
}

// usableDir reports whether this process can create and write dir.
func usableDir(dir string) bool {
	if !filepath.IsAbs(dir) {
		return false
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return false
	}
	f, err := os.CreateTemp(dir, ".silo-write-check-*")
	if err != nil {
		return false
	}
	name := f.Name()
	_ = f.Close()
	_ = os.Remove(name)
	return true
}

func warnHostSetting(key, value string) {
	if _, seen := warnedHostSettings.LoadOrStore(key+"\x00"+value, struct{}{}); seen {
		return
	}
	slog.Warn("the main server's setting does not work on this Mac; using this Mac's default instead",
		"component", "transcodenode", "setting", key, "value", value)
}

// keepAwakeCheckInterval is how often a Mac node looks at its job count to
// hold or release its wake assertion.
const keepAwakeCheckInterval = 5 * time.Second

// keepMacAwake keeps a Mac from idle sleep while the node has jobs, so a
// stream does not die when the Mac decides nobody is using it: it runs
// caffeinate -i (idle sleep only; the display may still sleep) tied to this
// process, and stops it when the node is idle. No other host needs it.
func keepMacAwake(ctx context.Context, activeJobs func() int) {
	if runtime.GOOS != darwinGOOS {
		return
	}
	var held *exec.Cmd
	release := func() {
		if held != nil {
			_ = held.Process.Kill()
			_ = held.Wait()
			held = nil
		}
	}
	defer release()
	ticker := time.NewTicker(keepAwakeCheckInterval)
	defer ticker.Stop()
	for {
		busy := activeJobs() > 0
		switch {
		case busy && held == nil:
			cmd := exec.CommandContext(ctx, "/usr/bin/caffeinate", "-i", "-w", strconv.Itoa(os.Getpid())) //nolint:gosec // G204: a fixed system binary and this process's own pid.
			if err := cmd.Start(); err != nil {
				slog.WarnContext(ctx, "could not keep this Mac awake while it converts video", "component", "transcodenode", "error", err)
			} else {
				held = cmd
			}
		case !busy && held != nil:
			release()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}
