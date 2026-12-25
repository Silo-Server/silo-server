package playback

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/httpetag"
	"github.com/Silo-Server/silo-server/internal/httpstream"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

const (
	subtitleCodecPGS       = "pgs"
	subtitleCodecPGSShort  = "pgssub"
	subtitleCodecPGSFFmpeg = "hdmv_pgs_subtitle"
	subtitleCodecDVDShort  = "dvdsub"
	subtitleCodecVOBShort  = "vobsub"
	subtitleCodecDVDFFmpeg = "dvd_subtitle"
	subtitleCodecDVBShort  = "dvbsub"
	subtitleCodecDVBFFmpeg = "dvb_subtitle"
)

// bitmapSubtitleCodecs lists subtitle codecs that cannot be extracted as text
// and must be burned into the video stream.
var bitmapSubtitleCodecs = map[string]bool{
	subtitleCodecPGS:       true,
	subtitleCodecPGSFFmpeg: true,
	subtitleCodecDVDFFmpeg: true,
	subtitleCodecDVBFFmpeg: true,
}

// NeedsBurnIn reports whether the given subtitle codec is bitmap-based and
// requires burning into the video stream (cannot be extracted as text).
func NeedsBurnIn(subtitleCodec string) bool {
	return bitmapSubtitleCodecs[normalizeCodecV3(subtitleCodec)]
}

// pgsSubtitleCodecs lists PGS (Blu-ray bitmap) subtitle codec names. Unlike
// other bitmap codecs, PGS can be extracted losslessly to a .sup elementary
// stream for capable native clients, so burn-in is not the only delivery
// option. The web player burns in all bitmap codecs; DVD/DVB bitmap subs also
// require burn-in for native clients that cannot render them directly.
var pgsSubtitleCodecs = map[string]bool{
	subtitleCodecPGS:       true,
	subtitleCodecPGSFFmpeg: true,
}

// IsPGS reports whether the given subtitle codec is PGS format.
func IsPGS(codec string) bool {
	return pgsSubtitleCodecs[normalizeCodecV3(codec)]
}

// assSubtitleCodecs lists subtitle codecs that are ASS/SSA format and support
// rich styling (fonts, colors, positioning, karaoke, typesetting).
var assSubtitleCodecs = map[string]bool{
	"ass": true,
	"ssa": true,
}

// IsASS reports whether the given subtitle codec is ASS/SSA format.
func IsASS(codec string) bool {
	return assSubtitleCodecs[strings.ToLower(codec)]
}

// IsSubRip reports whether the given subtitle codec is SubRip (SRT).
func IsSubRip(codec string) bool {
	switch normalizeCodecV3(codec) {
	case subtitleFormatSRT, subtitleCodecSubRip:
		return true
	default:
		return false
	}
}

// ExtractSubtitle extracts a subtitle track from a media file using ffmpeg.
// It returns the raw subtitle data, the detected format (e.g., "srt", "ass"),
// and any error encountered.
func ExtractSubtitle(ctx context.Context, filePath string, trackIndex int, ffmpegPath ...string) ([]byte, string, error) {
	// Determine the output format based on what ffmpeg can extract.
	// We default to SRT as a safe text-based format.
	outputFormat := "srt"

	args := append([]string{"-i", filePath}, subtitleFormatOutputArgs(trackIndex, outputFormat)...)
	data, err := runSubtitleExtract(ctx, firstFFmpegPath(ffmpegPath), args, nil, trackIndex)
	if err != nil {
		return nil, "", err
	}
	return data, outputFormat, nil
}

// ExtractSubtitleWithFormat extracts a subtitle track from a media file in the
// specified output format. Only "srt" and "ass" are allowed as output formats.
func ExtractSubtitleWithFormat(ctx context.Context, filePath string, trackIndex int, outputFormat string, ffmpegPath ...string) ([]byte, error) {
	if err := checkExtractFormat(outputFormat); err != nil {
		return nil, err
	}
	args := append([]string{"-i", filePath}, subtitleFormatOutputArgs(trackIndex, outputFormat)...)
	return runSubtitleExtract(ctx, firstFFmpegPath(ffmpegPath), args, nil, trackIndex)
}

func checkExtractFormat(outputFormat string) error {
	switch outputFormat {
	case "srt", "ass":
		return nil
	}
	return fmt.Errorf("unsupported subtitle extraction format: %q (must be \"srt\" or \"ass\")", outputFormat)
}

// subtitleFormatOutputArgs are the output options of a buffered extract:
// the track, converted by the format's default encoder.
func subtitleFormatOutputArgs(trackIndex int, outputFormat string) []string {
	return []string{
		"-map", fmt.Sprintf("0:s:%d", trackIndex),
		"-f", outputFormat,
		"pipe:1",
	}
}

func firstFFmpegPath(ffmpegPath []string) string {
	if len(ffmpegPath) > 0 && ffmpegPath[0] != "" {
		return ffmpegPath[0]
	}
	return defaultFFmpegBinary
}

// runSubtitleExtract runs ffmpeg with args, feeding it in when set, and
// returns its whole output.
func runSubtitleExtract(ctx context.Context, ffmpeg string, args []string, in *SubtitlePacketInput, trackIndex int) ([]byte, error) {
	cmd := fspath.CommandContext(ctx, ffmpeg, append(extractLogLevelArgs(), args...)...)

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	wait, err := startSubtitleCommand(ctx, cmd, in)
	if err != nil {
		return nil, fmt.Errorf("start ffmpeg: %w", err)
	}
	if waitErr, feedErr := wait(); waitErr != nil {
		// A write that failed first, such as one refusing its packets, is
		// why FFmpeg failed; callers look for it.
		return nil, errors.Join(fmt.Errorf("ffmpeg subtitle extraction failed: %w (stderr: %s)",
			waitErr, truncateStderr(stderr.String())), feedErr)
	} else if feedErr != nil {
		return nil, fmt.Errorf("write subtitle packets to ffmpeg: %w", feedErr)
	}
	if _, err := sourceDemuxStopped(stderr.String()); err != nil {
		return nil, err
	}

	data := stdout.Bytes()
	if len(data) == 0 {
		return nil, fmt.Errorf("ffmpeg produced empty subtitle output for track %d", trackIndex)
	}

	return data, nil
}

// errSourceCutOff reports an FFmpeg run that exited 0 after a read of its
// input failed, so its output ends early or has a gap. A later run may read
// the whole file, so this output must not be stored as the track.
var errSourceCutOff = errors.New("ffmpeg could not read the whole source")

// ffmpegLogLineStart matches the start of an FFmpeg log line up to its
// message, such as "[in#0/mov,mp4 @ 0x1] ". At its default log level FFmpeg
// also prints the input's path and tags, which can hold the same words as a
// message. Its progress line ends in a carriage return, so a log line can
// follow one.
const ffmpegLogLineStart = `(?m)(?:^|\r)(?:\[[^\]\r\n]*\] ?)+`

var (
	// subtitleDemuxErrorLog matches FFmpeg's log line for a demux error, such
	// as "Error during demuxing: Input/output error", and captures the reason.
	subtitleDemuxErrorLog = regexp.MustCompile(ffmpegLogLineStart + ffmpegDemuxErrorLine + `: ([^\r\n]*)`)
	// contentErrorLog matches the lines that explain an "Invalid argument"
	// demux error by the file's content: Ogg files joined into one, and a
	// damaged FLV tag.
	contentErrorLog = regexp.MustCompile(ffmpegLogLineStart +
		`(?:failed to create or replace stream|ModEx size larger than remaining data!)`)
)

// extractLogLevelArgs make a buffered extract log warnings and errors only. At
// the default level FFmpeg prints tags from another thread, and a demux error
// can land in the middle of one, where subtitleDemuxErrorLog can't match it.
// contentErrorLog needs the warnings.
func extractLogLevelArgs() []string {
	return []string{ffmpegHideBannerArg, ffmpegLogLevelArg, "warning"}
}

// sourceDemuxStopped looks in the stderr of an FFmpeg run that exited 0 for a
// demux error (subtitleDemuxErrorLog). err wraps errSourceCutOff unless the
// demuxer gave up on damaged content. It does that at the same place on every
// run, so the output is all FFmpeg can get from the file, and stopped alone
// reports it.
func sourceDemuxStopped(stderr string) (stopped bool, err error) {
	line := subtitleDemuxErrorLog.FindStringSubmatch(stderr)
	if line == nil {
		return false, nil
	}
	reason := strings.TrimSpace(line[1])
	damaged := reason == "Invalid data found when processing input" ||
		// An MP4 whose sample table gives one sample an absurd size. A host
		// short of memory logs the same, which can't be told apart.
		reason == "Cannot allocate memory" ||
		// Ogg files joined into one can stop where the next file starts.
		reason == "Not yet implemented in FFmpeg, patches welcome" ||
		// A failed read can give this reason too, but rarely in a file that
		// logs one of these lines. FFmpeg can log them on opening the file,
		// so they say nothing about any other reason.
		(reason == "Invalid argument" && contentErrorLog.MatchString(stderr))
	if damaged {
		return true, nil
	}
	return true, fmt.Errorf("%w: %s", errSourceCutOff, truncateStderr(reason))
}

// LoadExternalSubtitleRaw reads an external subtitle file and returns its raw
// contents without any conversion. Used for serving ASS/SSA files directly.
func LoadExternalSubtitleRaw(subtitlePath string) ([]byte, error) {
	data, err := fspath.ReadFile(subtitlePath)
	if err != nil {
		return nil, fmt.Errorf("read external subtitle: %w", err)
	}
	return data, nil
}

// LoadExternalSubtitle reads a sidecar subtitle as clients receive it: with
// the timing correction stored for exactly these bytes applied, if any. A nil
// timings lookup returns the bytes as they are on disk.
func LoadExternalSubtitle(ctx context.Context, timings subtitles.ExternalTimingLookup, fileID int, sub models.ExternalSubtitle) ([]byte, error) {
	data, err := LoadExternalSubtitleRaw(sub.Path)
	if err != nil {
		return nil, err
	}
	return subtitles.ExternalDeliveryBytes(ctx, timings, fileID, subtitles.SubtitleFormat(sub.Format), sub.Language, data)
}

// ParseSubtitleTrackParam parses a subtitle track URL parameter that may
// contain an optional format extension (e.g. "5" or "5.ass" or "5.vtt").
// Returns the track index and the requested format (empty string if no
// extension was provided).
func ParseSubtitleTrackParam(param string) (int, string, error) {
	format := ""
	indexStr := param

	if dotIdx := strings.LastIndex(param, "."); dotIdx >= 0 {
		format = strings.ToLower(param[dotIdx+1:])
		indexStr = param[:dotIdx]
	}

	index, err := strconv.Atoi(indexStr)
	if err != nil || index < 0 {
		return 0, "", fmt.Errorf("invalid subtitle track parameter: %q", param)
	}

	return index, format, nil
}

// ServeSubtitle writes a whole subtitle document with the content type for
// its format: ASS/SSA, SRT, or else WebVTT. See ServeSubtitleBytes.
func ServeSubtitle(w http.ResponseWriter, r *http.Request, data []byte, format string) {
	contentType := "text/vtt; charset=utf-8"
	switch strings.ToLower(format) {
	case "ass", "ssa":
		contentType = "text/x-ssa; charset=utf-8"
	case "srt", "subrip":
		contentType = "application/x-subrip; charset=utf-8"
	}
	ServeSubtitleBytes(w, r, contentType, data)
}

// ServeSubtitleBytes writes a whole subtitle document with a weak ETag of its
// bytes, answering a matching If-None-Match with 304 and a Range with 206. It
// always states Content-Length: without it net/http sends a body over its
// 2 KiB buffer chunked, and Infuse drops a chunked external subtitle. The
// native API and jellycompat both answer through it.
//
// The tag is weak because the API's compressor may encode the body after it
// is set. The compressor varies the 200 on Accept-Encoding but cannot mark the
// 304, so both carry it here.
func ServeSubtitleBytes(w http.ResponseWriter, r *http.Request, contentType string, data []byte) {
	h := w.Header()
	h.Set("Content-Type", contentType)
	h.Set("ETag", httpetag.WeakContentTag(data).String())
	httpstream.AddVary(h, "Accept-Encoding")
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

// KeepSubtitleLength is the compressor's skipResponse rule (see
// httpstream.CompressWithExclusions) on each listener that encodes subtitles.
// A subtitle longer than the compressor holds stays identity-encoded so it
// keeps its Content-Length: encoded, it would go out without one, and Infuse
// and AetherEngine's ranged reader on Apple platforms can't open a
// length-less subtitle.
func KeepSubtitleLength(_ *http.Request, h http.Header) bool {
	mediaType, _, _ := strings.Cut(h.Get("Content-Type"), ";")
	switch strings.ToLower(strings.TrimSpace(mediaType)) {
	case "text/vtt", "text/x-ssa", "application/x-subrip":
		return httpstream.ExceedsHeldLength(h)
	}
	return false
}

// LoadExternalSubtitleAsVTT reads a sidecar subtitle file as UTF-8
// (subtitles.DecodeText) and converts it to WebVTT for player consumption.
func LoadExternalSubtitleAsVTT(ctx context.Context, sub models.ExternalSubtitle, ffmpegPath ...string) ([]byte, error) {
	switch strings.ToLower(strings.TrimSpace(sub.Format)) {
	case "srt", "vtt", "webvtt":
		data, err := fspath.ReadFile(sub.Path)
		if err != nil {
			return nil, fmt.Errorf("read external subtitle: %w", err)
		}
		return ConvertToVTT(subtitles.DecodeText(subtitles.SubtitleFormat(sub.Format), sub.Language, data), sub.Format)
	case string(subtitles.FormatSUB):
		raw, err := readBoundedExternalSubtitle(sub.Path, subtitles.MaxUploadSize)
		if err != nil {
			return nil, fmt.Errorf("read external subtitle: %w", err)
		}
		decoded := subtitles.DecodeText(subtitles.FormatSUB, sub.Language, raw)
		return ConvertToVTTWithFFmpeg(ctx, decoded, sub.Format, firstFFmpegPath(ffmpegPath))
	case "ass", "ssa":
		input := sub.Path
		if tmp := decodedSubtitleCopy(ctx, sub); tmp != "" {
			defer os.Remove(tmp) //nolint:errcheck // a leftover temp file is harmless
			input = tmp
		}
		// Restrict FFmpeg to the file protocol and the ass demuxer so a
		// non-ASS file saved as .ass/.ssa (such as a DASH manifest) cannot be
		// content-sniffed into another demuxer.
		args := []string{
			ffmpegProtocolWhitelistArg, ffmpegProtocolFile,
			ffmpegFormatWhitelistArg, "ass",
			"-i", input,
			"-f", "webvtt",
			"pipe:1",
		}

		cmd := fspath.CommandContext(ctx, firstFFmpegPath(ffmpegPath), args...)

		var stdout bytes.Buffer
		var stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr

		if err := cmd.Run(); err != nil {
			return nil, fmt.Errorf("ffmpeg external subtitle conversion failed: %w (stderr: %s)",
				err, truncateStderr(stderr.String()))
		}

		data := stdout.Bytes()
		if len(data) == 0 {
			return nil, fmt.Errorf("ffmpeg produced empty subtitle output for %s", sub.Path)
		}

		return data, nil
	default:
		return nil, fmt.Errorf("unsupported external subtitle format: %q", sub.Format)
	}
}

func readBoundedExternalSubtitle(path string, maxBytes int64) ([]byte, error) {
	f, err := fspath.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if info.Size() > maxBytes {
		return nil, fmt.Errorf("external subtitle exceeds %d byte text limit", maxBytes)
	}
	data, err := io.ReadAll(io.LimitReader(f, maxBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxBytes {
		return nil, fmt.Errorf("external subtitle exceeds %d byte text limit", maxBytes)
	}
	return data, nil
}

// decodedSubtitleCopy writes a sidecar that DecodeText re-encodes to a temp
// file with the same extension, since FFmpeg picks the demuxer by probing the
// file and its extension. It returns "" when the file needs no decoding, is
// too large to be text (a VobSub .sub), or the copy fails; FFmpeg then reads
// the original as before.
func decodedSubtitleCopy(ctx context.Context, sub models.ExternalSubtitle) string {
	info, err := fspath.Stat(sub.Path)
	if err != nil || info.Size() > subtitles.MaxUploadSize {
		return ""
	}
	raw, err := fspath.ReadFile(sub.Path)
	if err != nil {
		return ""
	}
	data := subtitles.DecodeText(subtitles.SubtitleFormat(sub.Format), sub.Language, raw)
	if bytes.Equal(data, raw) {
		return ""
	}
	f, err := os.CreateTemp("", "silo-subtitle-*"+filepath.Ext(sub.Path))
	if err != nil {
		slog.WarnContext(ctx, "subtitle temp file failed; converting the original", "component", "playback", "error", err)
		return ""
	}
	_, writeErr := f.Write(data)
	if err := errors.Join(writeErr, f.Close()); err != nil {
		os.Remove(f.Name()) //nolint:errcheck // already failing; a leftover temp file is harmless
		slog.WarnContext(ctx, "subtitle temp file failed; converting the original", "component", "playback", "error", err)
		return ""
	}
	return f.Name()
}

// ConvertToVTT converts subtitle data from a given format to WebVTT.
// Currently supports conversion from SRT format.
func ConvertToVTT(input []byte, fromFormat string) ([]byte, error) {
	switch strings.ToLower(fromFormat) {
	case "srt":
		return srtToVTT(input), nil
	case "vtt", "webvtt":
		// Already VTT, return as-is.
		return input, nil
	default:
		return nil, fmt.Errorf("unsupported subtitle format for VTT conversion: %s", fromFormat)
	}
}

// ConvertToVTTWithFFmpeg converts subtitle formats that require a real parser
// (notably ASS/SSA, and .sub through the demuxer subtitles.SUBDemuxer names)
// from in-memory data. It keeps downloaded subtitle conversion on the same
// executable path as external sidecar conversion.
func ConvertToVTTWithFFmpeg(ctx context.Context, input []byte, fromFormat, ffmpegPath string) ([]byte, error) {
	if converted, err := ConvertToVTT(input, fromFormat); err == nil {
		return converted, nil
	}
	inputFormat := strings.ToLower(strings.TrimSpace(fromFormat))
	switch inputFormat {
	case "ass", "ssa":
		inputFormat = "ass"
	case string(subtitles.FormatSUB):
		if inputFormat = subtitles.SUBDemuxer(input); inputFormat == "" {
			return nil, errors.New("sub subtitle is neither MicroDVD nor SubViewer text")
		}
	default:
		return nil, fmt.Errorf("unsupported subtitle format for VTT conversion: %s", fromFormat)
	}
	if strings.TrimSpace(ffmpegPath) == "" {
		ffmpegPath = "ffmpeg"
	}
	cmd := fspath.CommandContext(ctx, ffmpegPath,
		"-hide_banner", "-loglevel", "error",
		ffmpegProtocolWhitelistArg, ffmpegProtocolPipe,
		ffmpegFormatWhitelistArg, inputFormat,
		"-f", inputFormat, "-i", "pipe:0",
		"-f", "webvtt", "pipe:1",
	)
	cmd.Stdin = bytes.NewReader(input)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if err := cmd.Run(); err != nil {
		return nil, fmt.Errorf("ffmpeg subtitle conversion failed: %w (stderr: %s)", err, truncateStderr(stderr.String()))
	}
	if stdout.Len() == 0 {
		return nil, errors.New("ffmpeg produced empty subtitle output")
	}
	return stdout.Bytes(), nil
}

// srtToVTT converts SRT subtitle content to WebVTT format.
// SRT uses commas for millisecond separators; VTT uses periods.
// VTT requires a "WEBVTT" header.
//
// SRT authors place cues with ASS override blocks such as {\an8}. WebVTT has
// no such syntax, so a copied block renders as literal text on every WebVTT
// player and the placement is lost. The cue's \an alignment moves onto the
// timing line as WebVTT cue settings instead, and every override block is
// removed from the cue text. FFmpeg's SubRip decoder drops most of those
// blocks too, keeping only a leading \an.
func srtToVTT(input []byte) []byte {
	var buf bytes.Buffer
	buf.WriteString("WEBVTT\n\n")

	text := strings.TrimPrefix(string(input), "\ufeff")
	// \r\r\n (a CRLF file converted twice) is one break, and a lone \r is a
	// break in CR-only files. The longest sequence goes first so \r\r\n does
	// not become a blank line that ends the cue.
	text = strings.NewReplacer("\r\r\n", "\n", "\r\n", "\n", "\r", "\n").Replace(text)
	lines := strings.Split(text, "\n")
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		if !isSRTTimeLine(line) {
			// A whitespace-only line ends an SRT cue but not a WebVTT one.
			if strings.TrimSpace(line) == "" {
				line = ""
			}
			buf.WriteString(line)
			buf.WriteByte('\n')
			continue
		}
		// The cue text runs to the next blank line, or to the next timing
		// line when the file omits the blank line between cues. In that case
		// the line before the timing line is the next cue's number, if any.
		end := i + 1
		for end < len(lines) && strings.TrimSpace(lines[end]) != "" && !isSRTTimeLine(lines[end]) {
			end++
		}
		missingBlankLine := end < len(lines) && isSRTTimeLine(lines[end])
		if missingBlankLine && end-1 > i && isSRTCueNumber(lines[end-1]) {
			end--
		}
		alignment := 0
		cueText := make([]string, 0, end-i-1)
		for _, textLine := range lines[i+1 : end] {
			cleaned, lineAlignment := stripSRTOverrideBlocks(textLine)
			if alignment == 0 {
				alignment = lineAlignment
			}
			// A line that held only override blocks must go: left blank, it
			// would end the WebVTT cue early.
			if strings.TrimSpace(cleaned) == "" {
				continue
			}
			cueText = append(cueText, cleaned)
		}

		// SRT timestamps use comma: 00:01:23,456 --> 00:01:25,789
		// VTT timestamps use period: 00:01:23.456 --> 00:01:25.789
		buf.WriteString(strings.ReplaceAll(line, ",", "."))
		if settings := vttCueSettingsForASSAlignment(alignment); settings != "" {
			buf.WriteByte(' ')
			buf.WriteString(settings)
		}
		buf.WriteByte('\n')
		for _, textLine := range cueText {
			buf.WriteString(textLine)
			buf.WriteByte('\n')
		}
		if missingBlankLine {
			buf.WriteByte('\n')
		}
		i = end - 1
	}

	return buf.Bytes()
}

// isSRTCueNumber reports whether a line is an SRT cue number.
func isSRTCueNumber(line string) bool {
	line = strings.TrimSpace(line)
	if line == "" {
		return false
	}
	for _, r := range line {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// stripSRTOverrideBlocks removes every {\...} override block from one line of
// SRT cue text and returns the first \an alignment (1-9) the blocks named, or
// 0. An unclosed block is ordinary text, as it is to FFmpeg.
func stripSRTOverrideBlocks(line string) (string, int) {
	var out strings.Builder
	alignment := 0
	for {
		start := strings.Index(line, `{\`)
		if start < 0 {
			break
		}
		length := strings.IndexByte(line[start:], '}')
		if length < 0 {
			break
		}
		out.WriteString(line[:start])
		for tag := range strings.SplitSeq(line[start+1:start+length], `\`) {
			if alignment != 0 || len(tag) != 3 || !strings.HasPrefix(tag, "an") {
				continue
			}
			if n := int(tag[2] - '0'); n >= 1 && n <= 9 {
				alignment = n
			}
		}
		line = line[start+length+1:]
	}
	out.WriteString(line)
	return out.String(), alignment
}

// SRTAlignmentTagForVTTCueSettings returns the {\anN} tag for cue settings
// that srtToVTT produced from one, or "" for any other settings. A consumer
// that writes the converted cues back out as SRT uses it to keep the
// placement.
func SRTAlignmentTagForVTTCueSettings(settings string) string {
	settings = strings.Join(strings.Fields(settings), " ")
	if settings == "" {
		return ""
	}
	for alignment := 1; alignment <= 9; alignment++ {
		if vttCueSettingsForASSAlignment(alignment) == settings {
			return `{\an` + strconv.Itoa(alignment) + `}`
		}
	}
	return ""
}

// vttCueSettingsForASSAlignment maps an ASS \an numpad alignment onto WebVTT
// cue settings. \an2 (bottom center) is the WebVTT default and, like 0 (no
// alignment), needs none. Columns use the physical left/right values because
// \an is physical, while start/end would flip on right-to-left text.
func vttCueSettingsForASSAlignment(alignment int) string {
	switch alignment {
	case 1:
		return "align:left"
	case 3:
		return "align:right"
	case 4:
		return "line:50%,center align:left"
	case 5:
		return "line:50%,center"
	case 6:
		return "line:50%,center align:right"
	case 7:
		return "line:0 align:left"
	case 8:
		return "line:0"
	case 9:
		return "line:0 align:right"
	default:
		return ""
	}
}

// srtTimestamp matches one SRT timestamp. SRT uses a comma before the
// milliseconds; some files use a period, which FFmpeg also accepts.
var srtTimestamp = regexp.MustCompile(`^\d+:\d{1,2}:\d{1,2}[,.]\d{1,3}$`)

// isSRTTimeLine reports whether a line is an SRT timing line:
// 00:01:23,456 --> 00:01:25,789, optionally followed by coordinates. Both
// timestamps must parse, because the converter ends a cue at the next timing
// line and cue text can itself contain an arrow ("Meet at 10:30. --> go").
func isSRTTimeLine(line string) bool {
	left, right, found := strings.Cut(strings.TrimSpace(line), "-->")
	if !found {
		return false
	}
	fields := strings.Fields(right)
	return len(fields) > 0 && srtTimestamp.MatchString(strings.TrimSpace(left)) && srtTimestamp.MatchString(fields[0])
}

// truncateStderr limits stderr output to a reasonable length for error messages.
func truncateStderr(s string) string {
	const maxLen = 500
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}
