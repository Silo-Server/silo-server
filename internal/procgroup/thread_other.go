//go:build !linux

package procgroup

// OnDiscardedThread runs fn. Only Linux keeps a priority per thread.
func OnDiscardedThread(fn func()) { fn() }

// LowerThread does nothing outside Linux.
func LowerThread(int) error { return nil }
