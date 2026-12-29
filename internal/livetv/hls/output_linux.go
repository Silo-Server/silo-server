//go:build linux

package hls

import (
	"os"
	"sync"
)

// procFD reports that /proc/self/fd can name an inherited descriptor's
// directory, which it can wherever /proc is mounted.
var procFD = sync.OnceValue(func() bool {
	info, err := os.Stat("/proc/self/fd")
	return err == nil && info.IsDir()
})

// epochOutput is the directory FFmpeg writes into and the files it inherits.
// FFmpeg is given the epoch directory itself, opened through the scratch's
// os.Root, as its descriptor 3, and writes through /proc/self/fd/3: a path
// that names that descriptor and not the directory's name, so nothing done
// to the path after the scratch checked it can send FFmpeg's writes
// elsewhere. Without /proc it is given the path, checked first.
func epochOutput(ep *epochState) (string, []*os.File, error) {
	if !procFD() {
		return checkedEpochPath(ep)
	}
	dir, err := ep.root.Open(".")
	if err != nil {
		return "", nil, err
	}
	return "/proc/self/fd/3", []*os.File{dir}, nil
}
