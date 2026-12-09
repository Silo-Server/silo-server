package streamtoken

import (
	"net/url"
	"strings"
)

// HLSPathSegment is the path segment that precedes a stream token in a
// path-reference HLS URL, /playback/transcode/{session_id}/st/{token}/...,
// where the playlist's relative URIs inherit the token. It has the name of the
// st query parameter the other delivery URLs carry.
const HLSPathSegment = "st"

// HLSReferencePath is the path under which the path-reference HLS routes
// serve a session's manifest and segments with token in the path. The caller
// appends the resource, such as "/master.m3u8".
func HLSReferencePath(sessionID, token string) string {
	return "/playback/transcode/" + sessionID + "/" + HLSPathSegment + "/" + url.PathEscape(token)
}

// RedactHLSReferencePath replaces the token segment of a path-reference HLS
// path (HLSReferencePath, with or without the API prefix and whatever follows
// it) with replacement. It goes by the path's shape alone, so it also covers a
// request no route matched, whose path no route parameter names.
func RedactHLSReferencePath(path, replacement string) string {
	if !strings.Contains(path, "/playback/transcode/") {
		return path
	}
	segments := strings.Split(path, "/")
	for i := 0; i+4 < len(segments); i++ {
		if segments[i] == "playback" && segments[i+1] == "transcode" && segments[i+3] == HLSPathSegment && segments[i+4] != "" {
			segments[i+4] = replacement
		}
	}
	return strings.Join(segments, "/")
}
