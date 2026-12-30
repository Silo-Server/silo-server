//go:build unix

package mediasample

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/processmetrics"
	"github.com/Silo-Server/silo-server/internal/procgroup/procgrouptest"
)

// An attempt that ends early ends the whole process tree it started. When the
// ffmpeg path is a wrapper script that runs the real ffmpeg as a child, killing
// only the wrapper would leave the child running outside the analysis and
// trickplay limits, one more for every timeout. A cancel ends the run here; an
// attempt's deadline ends it the same way.
func TestRunKillsTheWrappersChild(t *testing.T) {
	t.Parallel()
	wrapper := procgrouptest.WriteWrapper(t, "ffmpeg")
	runner := Runner{FFmpegPath: wrapper.Path, Workload: processmetrics.Analysis}
	req := validRequest()
	req.Background = true
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	done := make(chan error, 1)
	go func() {
		_, err := runner.Run(ctx, req)
		done <- err
	}()
	pid := wrapper.ChildPID(t)
	cancel()
	if err := <-done; err == nil {
		t.Fatal("a canceled run reported success")
	}
	procgrouptest.RequireExited(t, pid)
}
