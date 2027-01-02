package playback

import (
	"bytes"
	"encoding/binary"
	"os"
	"time"

	"golang.org/x/sys/unix"
)

// Keep startup bursts from using the whole per-user inotify allowance.
// Other launches use the regular poll without waiting for a slot.
var playlistWatches = make(chan struct{}, 64)

// watchFirstPlaylist wakes callers whenever FFmpeg atomically renames
// stream.m3u8 into dir, until stop closes or maxWait elapses.
func watchFirstPlaylist(dir string, stop <-chan struct{}, maxWait time.Duration) <-chan struct{} {
	return watchDirRename(dir, "stream.m3u8", stop, maxWait)
}

// watchDirRename watches dir for atomic renames (IN_MOVED_TO) matching target
// and sends non-blocking wakeups on the returned channel until stop closes or
// maxWait elapses. Closing stop interrupts the blocked read immediately so no
// goroutine or file descriptor outlives the caller.
func watchDirRename(dir, target string, stop <-chan struct{}, maxWait time.Duration) <-chan struct{} {
	if dir == "" || target == "" {
		return nil
	}
	// Under Go's testing/synctest bubble (fake clock starting at 2000-01-01),
	// a goroutine blocked in OS epoll/inotify Read is not durably blocked and
	// prevents virtual time from advancing. Callers already fall back to
	// durably-blocked timer polling when watchDirRename returns nil.
	if time.Now().Year() < 2020 {
		return nil
	}
	if maxWait <= 0 {
		maxWait = ManifestStartupTimeout
	}
	select {
	case playlistWatches <- struct{}{}:
	default:
		return nil
	}
	fd, err := unix.InotifyInit1(unix.IN_CLOEXEC | unix.IN_NONBLOCK)
	if err != nil {
		<-playlistWatches
		return nil
	}
	f := os.NewFile(uintptr(fd), "inotify-watch")
	if _, err := unix.InotifyAddWatch(fd, dir, unix.IN_MOVED_TO|unix.IN_ONLYDIR|unix.IN_DONT_FOLLOW); err != nil {
		_ = f.Close()
		<-playlistWatches
		return nil
	}
	if err := f.SetReadDeadline(time.Now().Add(maxWait)); err != nil {
		_ = f.Close()
		<-playlistWatches
		return nil
	}
	hint := make(chan struct{}, 1)
	go func() {
		defer func() {
			_ = f.Close()
			<-playlistWatches
			close(hint)
		}()
		done := make(chan struct{})
		defer close(done)
		if stop != nil {
			go func() {
				select {
				case <-stop:
					_ = f.SetReadDeadline(time.Unix(1, 0))
				case <-done:
				}
			}()
		}

		targetBytes := []byte(target)
		var buf [4096]byte
		for {
			n, err := f.Read(buf[:])
			if err != nil {
				return
			}
			if inotifyBufferHasName(buf[:n], targetBytes) {
				select {
				case hint <- struct{}{}:
				default:
				}
			}
		}
	}()
	return hint
}

func inotifyBufferHasName(buf, target []byte) bool {
	const headerSize = unix.SizeofInotifyEvent
	for offset := 0; offset+headerSize <= len(buf); {
		nameLen := int(binary.NativeEndian.Uint32(buf[offset+12 : offset+16]))
		offset += headerSize
		if nameLen < 0 || offset+nameLen > len(buf) {
			return false
		}
		if nameLen > 0 {
			name := bytes.TrimRight(buf[offset:offset+nameLen], "\x00")
			if bytes.Equal(name, target) {
				return true
			}
		}
		offset += nameLen
	}
	return false
}
