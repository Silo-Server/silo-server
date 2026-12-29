package server

import (
	"bytes"
	"io/fs"
	"log/slog"
	"regexp"
	"strconv"

	"golang.org/x/time/rate"
)

// A browser can still reach the shell when a particular bundle is unavailable.
// Treat these as untrusted observations. Never log a referrer, URL or exception.
var (
	assetFailurePattern = regexp.MustCompile(`^(resource|preload|guarded|boundary) (home|library|item|other) (index-[a-zA-Z0-9_-]{8}\.js) (unknown|[a-zA-Z0-9_][a-zA-Z0-9._-]{0,95}-[a-zA-Z0-9_-]{8}\.(?:js|css)) (0|[1-5][0-9]{2})$`)
	assetFailureLimit   = rate.NewLimiter(1, 20)
)

func (h *frontendHandler) logAssetFailure(report string) {
	if len(report) > 180 {
		return
	}
	fields := assetFailurePattern.FindStringSubmatch(report)
	if fields == nil || !assetFailureLimit.Allow() {
		return
	}
	entryCurrent := bytes.Contains(h.rawIndex, []byte(`src="/assets/`+fields[3]+`"`))
	state := "unknown"
	if fields[4] != "unknown" {
		state = "missing"
		if _, err := fs.Stat(WebDistFS, "assets/"+fields[4]); err == nil {
			state = "present"
		}
	}
	// Zero means the browser did not expose an HTTP status.
	status, _ := strconv.Atoi(fields[5])
	slog.Warn("web asset load failure", "stage", fields[1], "page", fields[2],
		"entry", fields[3], "entry_current", entryCurrent,
		"asset", fields[4], "asset_state", state, "browser_status", status)
}
