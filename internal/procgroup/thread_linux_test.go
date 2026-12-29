package procgroup

import (
	"os"
	"runtime"
	"testing"

	"golang.org/x/sys/unix"
)

// Keep the main goroutine on the main thread past initialization, so TestMain
// can start from there.
func init() { runtime.LockOSThread() }

var fromMainThread struct {
	onMainThread              bool
	before, inside, afterward int // nice values
	err                       error
}

func TestMain(m *testing.M) {
	r := &fromMainThread
	r.onMainThread = unix.Gettid() == unix.Getpid()
	r.before, _ = niceValue()
	runDiscarded(func() {
		_, r.err = LowerThread(r.before + 1)
		r.inside, _ = niceValue()
	})
	r.afterward, _ = niceValue()
	os.Exit(m.Run())
}

// The runtime never discards the main thread, so work that lands there must
// move: lowering it would leave the whole process showing the lower priority.
func TestDiscardedThreadIsNeverTheMainThread(t *testing.T) {
	r := fromMainThread
	if !r.onMainThread || r.before >= 19 {
		t.Skip("needs the main thread at a priority that can be lowered")
	}
	if r.err != nil {
		t.Skipf("cannot lower thread priority here: %v", r.err)
	}
	if r.inside != r.before+1 || r.afterward != r.before {
		t.Fatalf("nice %d inside and %d on the main thread afterward, want %d and %d", r.inside, r.afterward, r.before+1, r.before)
	}
}
