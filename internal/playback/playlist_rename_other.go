//go:build !linux

package playback

func watchFirstPlaylist(string) <-chan struct{} { return nil }
