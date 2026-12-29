//go:build !linux

package hls

import "os"

// epochOutput is the directory FFmpeg writes into and the files it inherits.
// FFmpeg is given the epoch directory's path, checked to be the directory
// the scratch made just before FFmpeg starts. The scratch root and every
// directory in it are the server user's alone, so no other user can change
// the path between the check and FFmpeg's use of it.
func epochOutput(ep *epochState) (string, []*os.File, error) {
	return checkedEpochPath(ep)
}
