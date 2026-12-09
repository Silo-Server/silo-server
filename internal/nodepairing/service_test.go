package nodepairing

import (
	"encoding/json"
	"testing"
)

// A Mac is confirmed only when its VideoToolbox probe passed: redeeming
// configures videotoolbox, and detection reports a configured backend as
// resolved even when its probe fails.
func TestVideoToolboxVerified(t *testing.T) {
	for _, tc := range []struct {
		name         string
		capabilities string
		want         bool
	}{
		{"probe passed", `{"resolved":"videotoolbox","detected_backends":[{"backend":"videotoolbox","verified":true}]}`, true},
		{"configured but the probe failed", `{"resolved":"videotoolbox","detected_backends":[{"backend":"videotoolbox","verified":false,"reason":"probe failed"}]}`, false},
		{"no report", ``, false},
	} {
		if got := videoToolboxVerified(json.RawMessage(tc.capabilities)); got != tc.want {
			t.Errorf("%s: videoToolboxVerified = %v, want %v", tc.name, got, tc.want)
		}
	}
}
