package streamtoken

import (
	"strings"
	"testing"
)

// The log redactor must find the token wherever the URL builder puts it, so
// the two cannot drift apart.
func TestRedactHLSReferencePathFindsBuiltToken(t *testing.T) {
	const token = "eyJhbGciOiJIUzI1NiJ9.eyJzaWQiOiJzZXNzLTEifQ.c2lnbmF0dXJl"
	for _, tail := range []string{"/master.m3u8", "/segment/seg_00001.m4s", "/missing", ""} {
		path := "/api/v2" + HLSReferencePath("sess-1", token) + tail
		if got, want := RedactHLSReferencePath(path, "[redacted]"), "/api/v2/playback/transcode/sess-1/st/[redacted]"+tail; got != want {
			t.Errorf("RedactHLSReferencePath(%q) = %q, want %q", path, got, want)
		}
	}
	// A padded path matches no route, so only its shape names the token.
	for _, path := range []string{
		"/api/v2/playback/transcode/sess-1//st/" + token + "/missing",
		"/api/v2/playback//transcode/sess-1/./st//" + token,
	} {
		if got := RedactHLSReferencePath(path, "[redacted]"); strings.Contains(got, token) {
			t.Errorf("RedactHLSReferencePath(%q) = %q, want the token redacted", path, got)
		}
	}
	for _, path := range []string{
		"/api/v2/playback/transcode/sess-1/master.m3u8",
		"/api/v2/playback/transcode/sess-1/segment/st",
		"/api/v2/stream/sess-1",
	} {
		if got := RedactHLSReferencePath(path, "[redacted]"); got != path {
			t.Errorf("RedactHLSReferencePath(%q) = %q, want it unchanged", path, got)
		}
	}
}
