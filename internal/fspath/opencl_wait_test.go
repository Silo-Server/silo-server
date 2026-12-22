package fspath

import (
	"slices"
	"testing"
)

// TestEveryMediaLaunchGoesThroughCommandContext keeps the launches on this
// path, so this covers streams, restarts, downloads and sampled images.
func TestOpenCLLaunchSleepsWhileWaiting(t *testing.T) {
	openCL := []string{"-init_hw_device", "opencl=ocl@va", "-i", "/media/movie.mkv"}
	tests := []struct {
		name     string
		args     []string
		operator bool
		want     bool
	}{
		{name: "OpenCL device", args: openCL, want: true},
		{name: "no OpenCL device", args: []string{"-init_hw_device", "vaapi=va", "-i", "/media/movie.mkv"}},
		{name: "operator settings", args: openCL, operator: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Setenv("SILO_TEST_INHERITED", "1")
			if tt.operator {
				t.Setenv("NEOReadDebugKeys", "1")
			}
			env := CommandContext(t.Context(), "ffmpeg", tt.args...).Environ()
			if got := slices.Contains(env, "OverrideEnableKmdNotify=1"); got != tt.want {
				t.Fatalf("sleeps = %t, want %t", got, tt.want)
			}
			if !slices.Contains(env, "SILO_TEST_INHERITED=1") {
				t.Fatal("the launch lost the server's environment")
			}
		})
	}
}
