package abs

import (
	"encoding/json"
	"path/filepath"
	"slices"

	"github.com/Silo-Server/silo-server/internal/models"
)

// absPlayOptions is the part of a /play body that decides how the session
// plays (PlaybackSessionManager.startSession in Audiobookshelf 2.38).
type absPlayOptions struct {
	ForceDirectPlay absTruthy `json:"forceDirectPlay"`
	ForceTranscode  absTruthy `json:"forceTranscode"`
	// SupportedMimeTypes is kept raw: anything but an array means the
	// client supports nothing, as Book.checkCanDirectPlay decides.
	SupportedMimeTypes json.RawMessage `json:"supportedMimeTypes"`
}

// absPlayTranscodes is Audiobookshelf's play-method decision: a session
// plays directly when the client forces direct play, or when it does not
// force a transcode and supports the mime type of every file; otherwise it
// is transcoded to HLS. A missing or non-array supportedMimeTypes supports
// nothing.
func absPlayTranscodes(opts absPlayOptions, files []*models.MediaFile) bool {
	if opts.ForceDirectPlay {
		return false
	}
	if opts.ForceTranscode {
		return true
	}
	var listed []any
	if json.Unmarshal(opts.SupportedMimeTypes, &listed) != nil || listed == nil {
		return true
	}
	supported := make([]string, 0, len(listed))
	for _, v := range listed {
		if s, ok := v.(string); ok {
			supported = append(supported, s)
		}
	}
	for _, f := range files {
		if !slices.Contains(supported, absAudioMimeType(filepath.Ext(f.FilePath))) {
			return true
		}
	}
	return false
}

// absTruthy decodes any JSON value by JavaScript truthiness, as
// Audiobookshelf reads the force flags: a client's "true" or 1 forces too,
// and a malformed flag never fails the request.
type absTruthy bool

func (t *absTruthy) UnmarshalJSON(data []byte) error {
	var v any
	_ = json.Unmarshal(data, &v) // not JSON: v stays nil, false
	*t = absTruthy(jsTruthyValue(v))
	return nil
}
