package procgroup

import (
	"runtime"

	"golang.org/x/sys/unix"
)

// OnDiscardedThread runs fn on an OS thread of its own and returns when fn
// does. The thread ends with it, so fn may change what Linux keeps per thread
// and a process may not undo, such as a lowered priority. No other goroutine
// ever runs on that thread, and the runtime starts no thread from it. A child
// process or a C library's thread that fn starts does inherit from it.
func OnDiscardedThread(fn func()) {
	done := make(chan struct{})
	go func() {
		defer close(done)
		runDiscarded(fn)
	}()
	<-done
}

// runDiscarded is OnDiscardedThread on a goroutine that ends with it.
func runDiscarded(fn func()) {
	// Not unlocked: the runtime discards a locked thread when its goroutine
	// exits.
	runtime.LockOSThread()
	if unix.Gettid() == unix.Getpid() {
		// The main thread is not discarded but parked for good, which would
		// leave the process showing the change. Hold it while another
		// goroutine does the work, which keeps that one off it.
		OnDiscardedThread(fn)
		runtime.UnlockOSThread()
		return
	}
	fn()
}

// LowerThread lowers the calling thread to the given nice value, for work that
// should leave the CPU to everything else, and reports whether that changed its
// priority. It never raises one. Call it inside OnDiscardedThread.
func LowerThread(nice int) (lowered bool, err error) {
	if own, err := niceValue(); err == nil && own >= nice {
		return false, nil
	}
	if err := unix.Setpriority(unix.PRIO_PROCESS, 0, nice); err != nil {
		return false, err
	}
	return true, nil
}
