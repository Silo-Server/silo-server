package playback

import (
	"fmt"
	"path/filepath"
	"strconv"
	"strings"
)

// ParseSegmentNumber extracts the numeric index from a segment name like
// "seg_00042" or "seg_00042.ts". Returns an error if the name doesn't
// match the expected pattern.
func ParseSegmentNumber(name string) (int, error) {
	// Strip extension if present (e.g., ".ts").
	name = strings.TrimSuffix(name, filepath.Ext(name))

	// Copy only the malformed names for diagnostics. Converting the
	// short URI lines of a playlist to strings then stays on the stack.
	if !strings.HasPrefix(name, "seg_") {
		return 0, fmt.Errorf("unexpected segment name format: %q", strings.Clone(name))
	}
	numStr := strings.TrimPrefix(name, "seg_")
	if numStr == "" {
		return 0, fmt.Errorf("empty segment number in: %q", strings.Clone(name))
	}
	return strconv.Atoi(numStr)
}
