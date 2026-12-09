//go:build unix

package procgroup_test

import (
	"context"
	"testing"

	"github.com/Silo-Server/silo-server/internal/procgroup"
	"github.com/Silo-Server/silo-server/internal/procgroup/procgrouptest"
)

// Kill ends a running command's child as well, for callers that stop a
// command before its context ends.
func TestKillEndsTheWrappersChild(t *testing.T) {
	t.Parallel()
	wrapper := procgrouptest.WriteWrapper(t, "ffprobe")
	cmd := procgroup.CommandContext(context.Background(), wrapper.Path)
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	pid := wrapper.ChildPID(t)
	if err := procgroup.Kill(cmd); err != nil {
		t.Fatalf("Kill: %v", err)
	}
	if err := cmd.Wait(); err == nil {
		t.Fatal("the killed wrapper exited successfully")
	}
	procgrouptest.RequireExited(t, pid)
}
