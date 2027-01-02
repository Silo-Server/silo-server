//go:build !linux

package playback

import "time"

func watchFirstPlaylist(string, <-chan struct{}, time.Duration) <-chan struct{} { return nil }

func watchDirRename(string, string, <-chan struct{}, time.Duration) <-chan struct{} { return nil }
