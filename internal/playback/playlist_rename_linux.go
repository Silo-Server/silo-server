package playback

import (
	"bytes"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Keep startup bursts from using the whole per-user inotify allowance.
// Other launches use the regular poll without waiting for a slot.
var playlistWatches = make(chan struct{}, 8)

// FFmpeg renames the first HLS playlist just after its first segment. Keep
// polling for filesystems without notifications and for slower launches.
func watchFirstPlaylist(dir string) <-chan struct{} {
	select {
	case playlistWatches <- struct{}{}:
	default:
		return nil
	}
	hint := make(chan struct{}, 1)
	go func() {
		defer func() { <-playlistWatches }()
		fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
		if err != nil {
			return
		}
		f := os.NewFile(uintptr(fd), "playlist")
		defer func() { _ = f.Close() }()
		if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_MOVED_TO|unix.IN_ONLYDIR|unix.IN_DONT_FOLLOW); err != nil {
			return
		}
		if err := f.SetReadDeadline(time.Now().Add(100 * time.Millisecond)); err != nil {
			return
		}
		// A matching suffix can only cause an extra readiness check.
		// Bound the work even if other files move into the directory.
		var buf [1024]byte
		for range 4 {
			n, err := f.Read(buf[:])
			if err != nil {
				return
			}
			if bytes.Contains(buf[:n], []byte("stream.m3u8\x00")) {
				hint <- struct{}{}
				return
			}
		}
	}()
	return hint
}
