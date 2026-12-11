package fspath

import (
	"strings"

	"github.com/Silo-Server/silo-server/internal/mediacontainer"
)

const (
	protocolWhitelistOption = "-protocol_whitelist"
	formatWhitelistOption   = "-format_whitelist"
)

// guardLocalMediaArgs restricts every local media input of an FFmpeg or
// ffprobe launch to the file protocol and the cataloged container demuxers
// (mediacontainer.FormatWhitelist), unless that input already declares a
// format (-f or -format_whitelist). Flagged -i inputs are guarded regardless
// of binary name so custom wrapper paths configured via playback.ffmpeg_path
// cannot fail open; positional probe inputs are guarded when the binary looks
// like ffprobe or carries ffprobe inspection flags. Relayed inputs (handled by
// RelayedSources.GuardArgs), pipes, and unrelated commands pass through
// unchanged.
func guardLocalMediaArgs(binary string, args []string) []string {
	if guarded, hadInputFlag := guardFlaggedLocalInputs(args); hadInputFlag {
		return guarded
	}
	if !isProbe(binary) && !looksLikeFFprobeArgs(args) {
		return args
	}
	return guardPositionalProbeInput(args)
}

func looksLikeFFprobeArgs(args []string) bool {
	for _, arg := range args {
		switch arg {
		case "-show_format", "-show_streams", "-show_entries",
			"-show_packets", "-show_frames", "-show_chapters", "-print_format":
			return true
		}
	}
	return false
}

// guardFlaggedLocalInputs inserts local protocol and format whitelists before
// every local -i input that does not already carry -f or -format_whitelist.
func guardFlaggedLocalInputs(args []string) ([]string, bool) {
	var out []string
	copied := 0
	hadInputFlag := false
	hasFormat, hasProtocol := false, false
	for i := 0; i < len(args); i++ {
		switch args[i] {
		case "-f", formatWhitelistOption:
			hasFormat = true
			i++
		case protocolWhitelistOption:
			hasProtocol = true
			i++
		case "-i":
			if i+1 >= len(args) {
				continue
			}
			hadInputFlag = true
			if !hasFormat && !isNonLocalMediaInput(args[i+1]) {
				restrictions := localInputRestrictions(hasProtocol)
				if out == nil {
					out = make([]string, 0, len(args)+len(restrictions))
				}
				out = append(append(out, args[copied:i]...), restrictions...)
				copied = i
			}
			hasFormat, hasProtocol = false, false
			i++
		}
	}
	if out == nil {
		return args, hadInputFlag
	}
	return append(out, args[copied:]...), hadInputFlag
}

// guardPositionalProbeInput restricts ffprobe's trailing positional local
// input path when neither -f nor -format_whitelist is already set.
func guardPositionalProbeInput(args []string) []string {
	if len(args) == 0 {
		return args
	}
	hasFormat, hasProtocol := false, false
	lastIdx := len(args) - 1
	i := 0
	for i < lastIdx {
		arg := args[i]
		switch arg {
		case "-f", formatWhitelistOption:
			hasFormat = true
			i += 2
		case protocolWhitelistOption:
			hasProtocol = true
			i += 2
		default:
			if ffprobeOptionTakesValue(arg) {
				i += 2
			} else {
				i++
			}
		}
	}
	// If i advanced past lastIdx, the final token is an option value, not a
	// positional input path.
	if i != lastIdx || hasFormat {
		return args
	}
	input := args[lastIdx]
	if isNonLocalMediaInput(input) || strings.HasPrefix(input, "-") {
		return args
	}
	restrictions := localInputRestrictions(hasProtocol)
	out := make([]string, 0, len(args)+len(restrictions))
	out = append(out, args[:lastIdx]...)
	out = append(out, restrictions...)
	return append(out, input)
}

func localInputRestrictions(hasProtocol bool) []string {
	if hasProtocol {
		return []string{formatWhitelistOption, mediacontainer.FormatWhitelist()}
	}
	return []string{protocolWhitelistOption, "file", formatWhitelistOption, mediacontainer.FormatWhitelist()}
}

func isNonLocalMediaInput(input string) bool {
	return input == "" || input == "-" || strings.HasPrefix(input, "pipe:") || IsRelayed(input)
}

func ffprobeOptionTakesValue(arg string) bool {
	switch arg {
	case "-v", "-loglevel", "-print_format", "-of", "-show_entries",
		"-select_streams", "-read_intervals", "-probesize", "-analyzeduration",
		"-formatprobesize", "-h", "-help", "-http_proxy", "-seek_timestamp",
		"-sections", "-bsf", "-bitstream_filters":
		return true
	}
	return false
}
