package playback

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"sync"
	"syscall"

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

// On systems without procfs, check the path again before serving output
// and at the end of the run. Restoring the original path cannot vouch for
// segments written while it pointed elsewhere.
func (s *TranscodeSession) audioSourceTrusted() bool {
	if s.audioSourceRevision == "" || audioSourceFD() {
		return true
	}
	if s.audioSourceLost.Load() {
		return false
	}
	if s.checkAudioSource(context.Background(), s.Opts().InputPath) != nil {
		s.audioSourceLost.Store(true)
		return false
	}
	return true
}

// The restart's preliminary check protects the working generation. Check
// the actual open file as well: the path can change while stopping FFmpeg,
// or between starting the replacement process and its first read.
func (s *TranscodeSession) openAudioSource(ctx context.Context, path string) (*os.File, error) {
	if s.audioSourceRevision == "" {
		return nil, nil
	}
	if !audioSourceFD() {
		return nil, s.checkAudioSource(ctx, path)
	}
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
	go func() {
		defer func() { <-audioSourceOpens }()
		file, err := openAudioRevision(path, s.audioSourceRevision)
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

func openAudioRevision(path, expected string) (*os.File, error) {
	file, err := fspath.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	info, err := file.Stat()
	if err == nil {
		if revision, _, ok := fspath.FileRevision(file, info); ok && info.Mode().IsRegular() && revision == expected {
			return file, nil
		}
		err = errors.New("audio source changed before encoder launch")
	}
	_ = file.Close()
	return nil, err
}

// CommandContext has already decoded the media path and applied the
// protocol and demuxer restrictions. Keep them for both inputs and ffprobe.
func useAudioSource(cmd *exec.Cmd, path string, file *os.File) error {
	name := fmt.Sprintf("/proc/self/fd/%d", 3+len(cmd.ExtraFiles))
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
