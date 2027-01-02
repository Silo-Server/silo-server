package playback

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

// Linux can reopen one inherited file with an independent offset for each
// input. Duplicating a descriptor on other systems can share the offset.
var audioSourceFD = sync.OnceValue(func() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	info, err := os.Stat("/proc/self/fd")
	return err == nil && info.IsDir()
})

// A stalled mount can hold an open past the launch deadline. Bound the
// number of outstanding calls, including those whose callers have left.
var audioSourceOpens = make(chan struct{}, 64)

var errAudioSourceChanged = errors.New("audio source changed")
var errAudioSourceUnavailable = errors.New("cannot verify audio source")

var currentAudioRevision = fspath.CurrentFileRevision

// An immutable snapshot for readers that can outlive a restart.
type sessionAudioSource struct {
	revision     string
	unboundLocal bool // FFmpeg opened the local path without a verified descriptor
	unverified   map[string]os.FileInfo
}

func (s *TranscodeSession) audioSource() sessionAudioSource {
	if input := s.audioInput.Load(); input != nil {
		return *input
	}
	return sessionAudioSource{}
}

func audioSourceRevision(ctx context.Context, path string) (string, error) {
	check, cancel := context.WithTimeout(ctx, shortAudioProbeTimeout)
	defer cancel()
	revision, err := currentAudioRevision(check, path)
	if err != nil {
		return "", fmt.Errorf("%w: %w", errAudioSourceUnavailable, err)
	}
	if revision == "" {
		return "", errAudioSourceUnavailable
	}
	return revision, nil
}

// Every restart writes to the same checkpoint, including retries without
// padding. Never stamp another movie's output with the first run's revision.
func checkAudioSource(ctx context.Context, path, expected string) error {
	revision, err := audioSourceRevision(ctx, path)
	if err != nil {
		return err
	}
	if revision != expected {
		return errAudioSourceChanged
	}
	return nil
}

// On systems without procfs, check the path again before serving output
// and at the end of the run. Restoring the original path cannot vouch for
// segments written while it pointed elsewhere.
func (s *TranscodeSession) audioSourceTrusted() bool {
	revision := s.audioSource().revision
	if !s.audioCheckpointActive.Load() || revision == "" || audioSourceFD() {
		return true
	}
	if s.audioSourceLost.Load() {
		return false
	}
	if checkAudioSource(context.Background(), s.Opts().InputPath, revision) != nil {
		s.audioSourceLost.Store(true)
		return false
	}
	return true
}

// A first, unpadded launch can use the path if the optional probe used
// up the open budget. Never do this for a checkpoint, retry or inherited
// media. Recheck the path even when the descriptor is unavailable.
func (s *TranscodeSession) bindLaunchAudioSource(ctx context.Context, cmd *exec.Cmd, path, revision string, optionalUntil time.Time) (*os.File, error) {
	if optionalUntil.IsZero() || s.audioCheckpointActive.Load() || revision == "" || !audioSourceFD() {
		return bindAudioSource(ctx, cmd, path, revision)
	}
	check, cancel := context.WithDeadline(ctx, optionalUntil)
	defer cancel()
	file, err := bindAudioSource(check, cmd, path, revision)
	if err == nil || ctx.Err() != nil || !errors.Is(err, fspath.ErrOpensBusy) && !errors.Is(err, context.DeadlineExceeded) {
		return file, err
	}
	if s.freshAudioOutput() {
		return nil, checkAudioSource(ctx, path, revision)
	}
	// Inherited output requires a descriptor even if ffprobe consumed the
	// entire optional budget. Give the mandatory open its own bounded wait
	// under the caller's context. A full open pool still fails immediately.
	if errors.Is(err, context.DeadlineExceeded) {
		return bindAudioSource(ctx, cmd, path, revision)
	}
	return nil, err
}

// Before staging, every entry belongs to an earlier run. A fresh Vulkan
// launch can still be waiting to create the directory.
func inheritedAudioOutput(dir string) bool {
	entries, err := os.ReadDir(dir)
	return len(entries) != 0 || err != nil && !errors.Is(err, os.ErrNotExist)
}

// A fresh launch can already have staged its text track or prepared the
// libass input alias. Ignore only that exact input, never inherited media.
func (s *TranscodeSession) freshAudioOutput() bool {
	entries, err := os.ReadDir(s.outputDir)
	if err != nil {
		return false
	}
	if len(entries) != 1 {
		return len(entries) == 0
	}
	entry := entries[0]
	path := filepath.Join(s.outputDir, entry.Name())
	input := s.opts.subtitleFilterInputPath
	return entry.Name() == subtitleFilterAliasName && path == input ||
		entry.IsDir() && filepath.Join(path, stagedSubtitleTrackName) == input
}

// Check the open file for each probe and encoder. The path can change
// between the probe and launch, or before either child first reads it.
func bindAudioSource(ctx context.Context, cmd *exec.Cmd, path, revision string) (*os.File, error) {
	if revision == "" {
		return nil, ctx.Err()
	}
	if !audioSourceFD() {
		return nil, checkAudioSource(ctx, path, revision)
	}
	source, err := openAudioSource(ctx, path, revision)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", errAudioSourceUnavailable, err)
	}
	if err := useAudioSource(cmd, path, source); err != nil {
		_ = source.Close()
		return nil, err
	}
	return source, nil
}

func openAudioSource(ctx context.Context, path, revision string) (*os.File, error) {
	ctx, cancel := context.WithTimeout(ctx, shortAudioProbeTimeout)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case audioSourceOpens <- struct{}{}:
	default:
		return nil, fspath.ErrOpensBusy
	}
	type result struct {
		file *os.File
		err  error
	}
	opened := make(chan result)
	open := openAudioRevision
	go func() {
		defer func() { <-audioSourceOpens }()
		file, err := open(path, revision)
		select {
		case opened <- result{file, err}:
		case <-ctx.Done():
			if file != nil {
				_ = file.Close()
			}
		}
	}()
	select {
	case out := <-opened:
		return out.file, out.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

var openAudioRevision = func(path, expected string) (*os.File, error) {
	file, err := fspath.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil {
		if revision, _, ok := fspath.FileRevision(file, info); ok && info.Mode().IsRegular() && revision == expected {
			return file, nil
		}
		err = errAudioSourceChanged
	}
	_ = file.Close()
	return nil, err
}

func inheritedInputPath(index int) string {
	return fmt.Sprintf("/proc/self/fd/%d", 3+index)
}

// CommandContext has already decoded the media path and applied the
// protocol and demuxer restrictions. Keep them for both inputs and ffprobe.
func useAudioSource(cmd *exec.Cmd, path string, file *os.File) error {
	name := inheritedInputPath(len(cmd.ExtraFiles))
	path = fspath.Decode(path)
	matched := false
	for i, arg := range cmd.Args {
		if i > 0 && cmd.Args[i-1] == "-i" && arg == path {
			cmd.Args[i] = name
			matched = true
		}
	}
	if !matched {
		return errors.New("missing verified audio input")
	}
	cmd.ExtraFiles = append(cmd.ExtraFiles, file)
	return nil
}

// The fallback text filter opens the whole movie independently of -i.
// Bind only its generated options, after the launch has actually acquired
// a descriptor. A staged subtitle track has its own file and fonts.
func bindFallbackSubtitle(cmd *exec.Cmd, file *os.File, alias string, track int) error {
	index := slices.Index(cmd.ExtraFiles, file)
	if index < 0 {
		return errors.New("missing verified subtitle source")
	}
	from := mediaSubtitleOptions(alias, track)
	to := mediaSubtitleOptions(inheritedInputPath(index), track)
	matched := false
	for i, arg := range cmd.Args {
		if i == 0 || cmd.Args[i-1] != videoFilterOption && cmd.Args[i-1] != videoFilterComplexOption {
			continue
		}
		if strings.Contains(arg, from) {
			cmd.Args[i] = strings.ReplaceAll(arg, from, to)
			matched = true
		}
	}
	if !matched {
		return errors.New("missing fallback subtitle filter input")
	}
	return nil
}
