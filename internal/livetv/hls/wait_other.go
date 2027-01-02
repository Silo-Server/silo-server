//go:build !linux

package hls

// waitUnreaped cannot wait without reaping here: the group of a process
// that exited by itself is then left as it is.
func waitUnreaped(int) bool { return false }
