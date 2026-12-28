//go:build !unix

package hls

import "os"

// freeBytes is not measured here: only the budget bounds the scratch.
func freeBytes(string) (int64, bool) { return 0, false }

// lockFile does not lock here: a scratch root is not shared between server
// processes on these systems.
func lockFile(*os.File) error { return nil }
