//go:build !darwin && !linux

package blobstore

import "os"

func directoryKeysCaseSensitive(*os.File) (bool, error) {
	// No portable per-directory query is available. Keep destructive exact-key
	// comparisons off rather than assuming the root probe covers nested mounts.
	return false, nil
}
