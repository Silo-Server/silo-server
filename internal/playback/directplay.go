package playback

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net/http"
	"net/textproto"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/httpstream"
)

// unknownMediaMIME is the MIME type of a file with an unknown extension.
const unknownMediaMIME = "application/octet-stream"

const (
	mimeVideoMatroska = "video/x-matroska"
	mimeVideoWebM     = "video/webm"
	mimeVideoMPEGTS   = "video/mp2t"
	mimeVideoMPEGPS   = "video/mpeg"
	mimeVideoOgg      = "video/ogg"
)

// mediaMIMETypes maps the media file extensions the scanner catalogs to the
// MIME type their original bytes are served with.
var mediaMIMETypes = mimeTypesByExtension(map[string]string{
	mimeVideoMP4V3:       ".mp4 .m4v .f4v",
	mimeVideoMatroska:    ".mkv",
	mimeVideoWebM:        ".webm",
	"video/x-msvideo":    ".avi .divx",
	"video/quicktime":    ".mov",
	"video/3gpp":         ".3gp",
	"video/3gpp2":        ".3g2",
	mimeVideoMPEGTS:      ".ts .m2ts .mts",
	mimeVideoMPEGPS:      ".mpg .mpeg",
	"video/x-flv":        ".flv",
	"video/x-ms-wmv":     ".wmv",
	"video/x-ms-asf":     ".asf",
	mimeVideoOgg:         ".ogv .ogm",
	AudioOnlyRemuxMIMEV3: ".m4b .m4a",
	"audio/mpeg":         ".mp3",
	"audio/flac":         ".flac",
	"audio/ogg":          ".opus .ogg",
	"audio/wav":          ".wav",
	"audio/aac":          ".aac",
})

// mimeTypesByExtension inverts a table of MIME type to space-separated
// extensions.
func mimeTypesByExtension(extensionsByMIME map[string]string) map[string]string {
	byExtension := make(map[string]string)
	for mime, extensions := range extensionsByMIME {
		for _, ext := range strings.Fields(extensions) {
			byExtension[ext] = mime
		}
	}
	return byExtension
}

// MimeFromExtension returns a MIME type based on the file extension.
// Falls back to "application/octet-stream" for unknown extensions.
func MimeFromExtension(name string) string {
	if mime, ok := mediaMIMETypes[strings.ToLower(filepath.Ext(name))]; ok {
		return mime
	}
	return unknownMediaMIME
}

// MediaMIMETypes returns, sorted and without duplicates, every MIME type
// MimeFromExtension returns for a known extension. Contracts that declare the
// content types of original media bytes list these.
func MediaMIMETypes() []string {
	types := slices.Collect(maps.Values(mediaMIMETypes))
	slices.Sort(types)
	return slices.Compact(types)
}

// directStreamOutcomeRevoked is the outcome of a direct stream that
// DirectPlayOptions.Abort ended: the server withdrew it, the client neither
// left nor stalled.
const directStreamOutcomeRevoked httpstream.StreamOutcome = "revoked"

// DirectPlayOptions adjusts ServeDirectPlayWithOptions.
type DirectPlayOptions struct {
	// Abort ends the response early when it is closed. A direct-play response
	// can be one request for the rest of the file, so an entry check cannot
	// stop it once it has started: a revocation has to break the write
	// itself. Callers that serve a playback session pass OpenStreams.Watch's
	// channel.
	Abort <-chan struct{}
	// File and FileInfo, when both set, reuse an already-opened and stat'd
	// file handle so callers avoid redundant Open/Stat syscalls. The caller
	// retains ownership of closing File.
	File     *os.File
	FileInfo os.FileInfo
}

// ServeDirectPlay serves a media file with HTTP byte-range support.
// Uses http.ServeContent for proper range handling, which supports
// Range requests, conditional requests (including If-Match, If-Range, and
// If-None-Match), and Content-Type detection. A file whose entity tag cannot be
// computed is served without an ETag.
func ServeDirectPlay(w http.ResponseWriter, r *http.Request, filePath string) error {
	return ServeDirectPlayWithOptions(w, r, filePath, DirectPlayOptions{})
}

// ServeDirectPlayWithOptions is ServeDirectPlay with the given options.
func ServeDirectPlayWithOptions(w http.ResponseWriter, r *http.Request, filePath string, opts DirectPlayOptions) error {
	// Media bodies routinely take longer than the server's absolute
	// WriteTimeout; roll the write deadline with progress instead.
	streamWriter := httpstream.NewRollingDeadlineWriter(w)
	w = streamWriter
	f := opts.File
	stat := opts.FileInfo
	if f == nil || stat == nil {
		var err error
		f, err = fspath.Open(filePath)
		if err != nil {
			if os.IsNotExist(err) {
				http.Error(w, "file not found", http.StatusNotFound)
				return err
			}
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return err
		}
		defer func() { _ = f.Close() }()

		stat, err = f.Stat()
		if err != nil {
			http.Error(w, "internal server error", http.StatusInternalServerError)
			return err
		}
	}
	w = &directPlayResponseWriter{
		RollingDeadlineWriter: streamWriter,
		size:                  stat.Size(),
	}

	w.Header().Del("ETag")
	etag, err := DirectPlayEntityTag(f, stat)
	if err != nil {
		// A file whose ends cannot be sampled still plays: only the validator
		// is lost. The structured log never carries the media path.
		cause := err
		if pathErr, ok := errors.AsType[*fs.PathError](err); ok {
			cause = pathErr.Err
		}
		slog.WarnContext(r.Context(), "direct stream entity tag failed", "component", "playback", "error", cause)
	}
	if etag != "" {
		w.Header().Set("ETag", etag)
	}

	// Set Content-Type explicitly so ServeContent does not sniff.
	w.Header().Set("Content-Type", MimeFromExtension(filePath))

	hadRange := len(r.Header.Values("Range")) > 0
	hadIfMatch := len(r.Header.Values("If-Match")) > 0
	hadIfRange := len(r.Header.Values("If-Range")) > 0
	ifRangeResult := directStreamIfRangeResult(r, etag, stat.ModTime())
	directStreamActive.Inc()
	// The declared length is then left unmet, so the client sees a broken
	// response and not the end of the file.
	stopAbort := OnAbort(opts.Abort, func() { _ = streamWriter.Abort() })
	// Also on a panic out of ServeContent: the abort must not reach a
	// connection this response has left.
	defer stopAbort()
	http.ServeContent(w, r, stat.Name(), stat.ModTime(), f)
	revoked := stopAbort()
	outcome := streamWriter.Outcome(r.Context())
	if revoked {
		outcome = directStreamOutcomeRevoked
	}
	status := streamWriter.StatusCode()
	bytesSent := streamWriter.BytesWritten()
	rangeStart := directStreamRangeStart(status, w.Header().Get("Content-Range"))
	recordDirectStreamEnd(outcome, status, rangeStart)
	logAttrs := []any{
		"component", "playback",
		"outcome", outcome,
		"status", status,
		"bytes_sent", bytesSent,
		"range_requested", hadRange,
		"range_start", rangeStart,
		"had_if_match", hadIfMatch,
		"had_if_range", hadIfRange,
		"conditional_result", directStreamConditionalResult(status, hadIfMatch, hadIfRange, ifRangeResult),
	}
	if fingerprint := directStreamValidatorFingerprint(etag); fingerprint != "" {
		logAttrs = append(logAttrs, "etag_fingerprint", fingerprint)
	}
	if fingerprint := directStreamHeaderFingerprint(r.Header, "If-Match"); fingerprint != "" {
		logAttrs = append(logAttrs, "if_match_fingerprint", fingerprint)
	}
	if fingerprint := directStreamHeaderFingerprint(r.Header, "If-Range"); fingerprint != "" {
		logAttrs = append(logAttrs, "if_range_fingerprint", fingerprint)
	}
	slog.InfoContext(r.Context(), "direct stream ended", logAttrs...)
	return nil
}

// directPlayResponseWriter adds the file size to a 416 and counts the body into
// silo_direct_stream_bytes_sent_total as it is sent.
type directPlayResponseWriter struct {
	*httpstream.RollingDeadlineWriter
	size int64
}

func (w *directPlayResponseWriter) WriteHeader(status int) {
	if status == http.StatusRequestedRangeNotSatisfiable {
		w.Header().Set("Content-Range", fmt.Sprintf("bytes */%d", w.size))
	}
	w.RollingDeadlineWriter.WriteHeader(status)
}

func (w *directPlayResponseWriter) Write(p []byte) (int, error) {
	n, err := w.RollingDeadlineWriter.Write(p)
	directStreamBytesSent.Add(float64(n))
	return n, err
}

// ReadFrom keeps the sendfile path of the writer below and counts each slice
// of at most httpstream.ReadFromChunkDefault bytes as it lands, so the counter
// moves while a long response runs.
func (w *directPlayResponseWriter) ReadFrom(r io.Reader) (int64, error) {
	return httpstream.ForwardReadFrom(w.RollingDeadlineWriter, w, r, httpstream.ReadFromChunkDefault, func(n int64, _ error) {
		directStreamBytesSent.Add(float64(n))
	})
}

func directStreamRangeStart(status int, contentRange string) int64 {
	if status != http.StatusPartialContent {
		return -1
	}

	value, ok := strings.CutPrefix(strings.TrimSpace(contentRange), "bytes ")
	if !ok {
		return -1
	}
	bounds, _, ok := strings.Cut(value, "/")
	if !ok {
		return -1
	}
	start, _, ok := strings.Cut(strings.TrimSpace(bounds), "-")
	if !ok || start == "" {
		return -1
	}
	parsedStart, err := strconv.ParseInt(strings.TrimSpace(start), 10, 64)
	if err != nil || parsedStart < 0 {
		return -1
	}
	return parsedStart
}

const (
	directStreamConditionalNone                = "none"
	directStreamConditionalIfMatchPassed       = "if_match_passed"
	directStreamConditionalIfMatchFailed       = "if_match_failed"
	directStreamConditionalIfRangeMatched      = "if_range_matched"
	directStreamConditionalIfRangeMismatched   = "if_range_mismatched"
	directStreamConditionalIfRangeNotEvaluated = "if_range_not_evaluated"
)

func directStreamConditionalResult(status int, hadIfMatch, hadIfRange bool, ifRangeResult string) string {
	switch {
	case hadIfMatch && status == http.StatusPreconditionFailed:
		return directStreamConditionalIfMatchFailed
	case ifRangeResult != "" && status != http.StatusNotModified && status != http.StatusPreconditionFailed:
		return ifRangeResult
	case hadIfMatch:
		return directStreamConditionalIfMatchPassed
	case hadIfRange:
		return directStreamConditionalIfRangeNotEvaluated
	default:
		return directStreamConditionalNone
	}
}

// directStreamIfRangeResult mirrors the If-Range decision made by
// http.ServeContent before range parsing. The final status cannot encode that
// decision reliably: ServeContent may reject a matched range with 416 or
// deliberately ignore matched aggregate ranges and return 200.
func directStreamIfRangeResult(r *http.Request, etag string, modtime time.Time) string {
	if r.Method != http.MethodGet && r.Method != http.MethodHead {
		return ""
	}
	if r.Header.Get("Range") == "" {
		return ""
	}
	validator := r.Header.Get("If-Range")
	if validator == "" {
		return ""
	}
	if validatorETag := directStreamScanEntityTag(validator); validatorETag != "" {
		if validatorETag == etag && validatorETag[0] == '"' {
			return directStreamConditionalIfRangeMatched
		}
		return directStreamConditionalIfRangeMismatched
	}
	if modtime.IsZero() {
		return directStreamConditionalIfRangeMismatched
	}
	validatorTime, err := http.ParseTime(validator)
	if err == nil && validatorTime.Unix() == modtime.Unix() {
		return directStreamConditionalIfRangeMatched
	}
	return directStreamConditionalIfRangeMismatched
}

// directStreamScanEntityTag is the narrow ETag scanner needed to mirror
// net/http's unexported scanETag behavior for If-Range diagnostics.
func directStreamScanEntityTag(value string) string {
	value = textproto.TrimString(value)
	start := 0
	if strings.HasPrefix(value, "W/") {
		start = 2
	}
	if len(value[start:]) < 2 || value[start] != '"' {
		return ""
	}
	for i := start + 1; i < len(value); i++ {
		character := value[i]
		switch {
		case character == 0x21 || character >= 0x23 && character <= 0x7e || character >= 0x80:
		case character == '"':
			return value[:i+1]
		default:
			return ""
		}
	}
	return ""
}

func directStreamHeaderFingerprint(header http.Header, name string) string {
	return directStreamValidatorFingerprint(strings.Join(header.Values(name), "\x00"))
}

func directStreamValidatorFingerprint(validator string) string {
	if strings.TrimSpace(validator) == "" {
		return ""
	}
	digest := sha256.Sum256([]byte(validator))
	return fmt.Sprintf("%x", digest[:8])
}
