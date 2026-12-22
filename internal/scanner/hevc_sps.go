package scanner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/mediaprobe"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/processmetrics"
)

// hevcParameterSetProbeTimeout bounds the read of a stream's parameter sets.
// FFprobe reads them from the container header (or the first packets of a
// transport stream), so this is the same order of work as the stream probe.
const hevcParameterSetProbeTimeout = 15 * time.Second

// Parameter set NAL unit types (H.265 table 7-1).
const (
	hevcSPSNALType = 33
	hevcPPSNALType = 34
)

var (
	errHEVCConfigChanged = errors.New("HEVC parameter sets changed between FFprobe reads")
	// errHEVCReadRetryable marks a parameter set read that failed for a
	// reason other than the file's content.
	errHEVCReadRetryable = errors.New("HEVC parameter set read can be retried")
)

// applyPrimaryHEVCDecPicBuffering records the decoded picture buffer the
// primary video stream's sequence parameter set declares, when
// models.HEVCLevelNeedsDecPicBuffering selects the stream. A stream whose
// parameter sets FFprobe or the parser rejects, that uses tiles, or whose
// coded picture is larger than playback assumes (models.HEVCCodedDimension)
// records 0: playback then refuses it as it would an unread one, and its
// probe repair does not read it again on every view. A file whose bytes
// change is probed, and read, again. A read that storage failed or that timed
// out records nothing, so a later repair retries it. Cancellation or a change
// in the stream configuration aborts the probe so the caller can retry it.
func applyPrimaryHEVCDecPicBuffering(ctx context.Context, ffprobePath, filePath string, streams []ffprobeStream, audioMedia bool, limits probeLimits) error {
	for i := range streams {
		// Pick streams as convertProbeDataForKind does, so this reads the
		// stream that becomes VideoTracks[0].
		if !mediaprobe.IsPrimaryVideoStream(streams[i]) || (audioMedia && models.IsImageVideoCodec(streams[i].CodecName)) {
			continue
		}
		if !models.HEVCLevelNeedsDecPicBuffering(streams[i].CodecName, streams[i].Level) {
			return nil
		}
		pictures, err := probeHEVCDecPicBuffering(ctx, ffprobePath, filePath, streams[i], limits)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			if errors.Is(err, errHEVCConfigChanged) {
				return err
			}
			slog.WarnContext(ctx, "scanner: could not read the HEVC parameter sets; playback keeps transcoding this file for decoders below its level tag",
				"component", "scanner",
				"path", filePath,
				"error", err,
			)
			if errors.Is(err, errHEVCReadRetryable) {
				return nil
			}
		}
		streams[i].MaxDecPicBuffering = &pictures
		return nil
	}
	return nil
}

// probeHEVCDecPicBuffering asks ffprobe for one stream's extradata and returns
// the decoded picture buffer its sequence parameter set declares, or 0 as
// hevcDecPicBuffering describes. The main probe cannot ask for extradata:
// -show_data would also dump every attachment, fonts included.
func probeHEVCDecPicBuffering(ctx context.Context, ffprobePath, filePath string, stream ffprobeStream, limits probeLimits) (int, error) {
	if stream.ExtradataHash == "" {
		return 0, nil
	}
	probeCtx, cancel := context.WithTimeout(ctx, hevcParameterSetProbeTimeout)
	defer cancel()
	args := append(append([]string{}, limits.inputOptions...),
		"-v", "error",
		"-print_format", "json",
		"-select_streams", strconv.Itoa(stream.Index),
		"-show_entries", "stream=extradata",
		"-show_data",
		filePath,
	)
	cmd := fspath.CommandContext(probeCtx, ffprobePath, args...)
	cmd.WaitDelay = limits.waitDelay
	output, err := cmd.Output()
	processmetrics.Record(processmetrics.Probe, cmd.ProcessState, err, probeCtx.Err())
	if err != nil {
		if probeTimedOut(ctx, probeCtx) {
			return 0, fmt.Errorf("%w: no parameter sets for %s within %s", errHEVCReadRetryable, filePath, hevcParameterSetProbeTimeout)
		}
		// FFprobe that didn't start, was killed or couldn't read the file
		// says nothing about the content.
		var exitErr *exec.ExitError
		if !errors.As(err, &exitErr) || !exitErr.Exited() || probeStderrAccessFailure(exitErr.Stderr) != nil {
			return 0, fmt.Errorf("%w: %s: %w", errHEVCReadRetryable, filePath, err)
		}
		return 0, fmt.Errorf("ffprobe parameter set read failed for %s: %w", filePath, err)
	}
	var raw struct {
		Streams []struct {
			Extradata string `json:"extradata"`
		} `json:"streams"`
	}
	if err := json.Unmarshal(output, &raw); err != nil {
		return 0, fmt.Errorf("ffprobe parameter set JSON parse failed for %s: %w", filePath, err)
	}
	// The first probe hashed extradata, so finding none is a change too.
	var data []byte
	if len(raw.Streams) > 0 {
		data = parseFFprobeDataDump(raw.Streams[0].Extradata)
	}
	// A replacement at the same path can pair the new SPS with the old
	// bitrate and dimensions. Only use the bytes the first probe saw.
	if !strings.EqualFold(stream.ExtradataHash, fmt.Sprintf("SHA256:%x", sha256.Sum256(data))) {
		return 0, errHEVCConfigChanged
	}
	return hevcDecPicBuffering(data, stream.Width, stream.Height), nil
}

// parseFFprobeDataDump decodes the hex dump -show_data prints: lines of an
// eight-digit offset, a colon, up to 16 bytes as hex in pairs, and their
// ASCII. A line that does not match ends the dump.
func parseFFprobeDataDump(dump string) []byte {
	var out []byte
	for line := range strings.SplitSeq(dump, "\n") {
		if line == "" {
			continue
		}
		offset, rest, ok := strings.Cut(line, ": ")
		if !ok || len(offset) != 8 || len(rest) < 41 {
			break
		}
		// The hex columns are 40 wide, padded with spaces, before the ASCII.
		decoded, err := hex.DecodeString(strings.ReplaceAll(rest[:40], " ", ""))
		if err != nil {
			break
		}
		out = append(out, decoded...)
	}
	return out
}

// hevcDecPicBuffering returns the largest decoded picture buffer any base
// layer SPS in extradata declares, for a stream stored as width x height.
// extradata is an hvcC configuration record (MP4, Matroska) or an Annex B
// byte stream (MPEG-TS, raw HEVC). It returns 0 when an SPS is missing or
// doesn't parse, or when one codes a picture larger than
// models.HEVCCodedDimension assumes for the stored size: playback judges the
// buffer against that size, so a stream that crops more than coding-block
// padding for display must not pass on a buffer its coded picture does not
// fit. It also returns 0 unless every PPS rules out tiles, as
// mediaprobe.HEVCMayUseTiles describes.
func hevcDecPicBuffering(extradata []byte, width, height int) int {
	best, untiled := 0, false
	for _, nal := range hevcExtradataNALs(extradata) {
		if len(nal) < 2 || (nal[0]&1)<<5|nal[1]>>3 != 0 {
			continue
		}
		switch int(nal[0]>>1) & 0x3f {
		case hevcPPSNALType:
			if mediaprobe.HEVCMayUseTiles(nal[2:]) {
				return 0
			}
			untiled = true
			continue
		case hevcSPSNALType:
		default:
			continue
		}
		sps, err := parseHEVCSPS(unescapeRBSP(nal[2:]))
		if err != nil {
			return 0
		}
		if sps.width > models.HEVCCodedDimension(width) || sps.height > models.HEVCCodedDimension(height) {
			return 0
		}
		best = max(best, sps.maxDecPicBuffering)
	}
	if !untiled {
		return 0
	}
	return best
}

// hevcExtradataNALs splits extradata into NAL units. Like FFmpeg, it reads
// anything that does not open with an Annex B start code as an hvcC record,
// whose configurationVersion some muxers write as 0. A record that ends early
// yields nothing, since the missing part could hold a set playback must see.
func hevcExtradataNALs(data []byte) [][]byte {
	if len(data) < 23 || data[0] == 0 && data[1] == 0 && data[2] <= 1 {
		return splitAnnexBNALs(data)
	}
	var nals [][]byte
	pos := 23
	for range int(data[22]) {
		if pos+3 > len(data) {
			return nil
		}
		count := int(data[pos+1])<<8 | int(data[pos+2])
		pos += 3
		for range count {
			if pos+2 > len(data) {
				return nil
			}
			size := int(data[pos])<<8 | int(data[pos+1])
			pos += 2
			if pos+size > len(data) {
				return nil
			}
			nals = append(nals, data[pos:pos+size])
			pos += size
		}
	}
	return nals
}

// unescapeRBSP removes emulation prevention bytes (00 00 03 -> 00 00).
func unescapeRBSP(b []byte) []byte {
	out := make([]byte, 0, len(b))
	zeros := 0
	for _, c := range b {
		if zeros >= 2 && c == 3 {
			zeros = 0
			continue
		}
		if c == 0 {
			zeros++
		} else {
			zeros = 0
		}
		out = append(out, c)
	}
	return out
}

var errParameterSetTruncated = errors.New("parameter set ends early")

// hevcSPS is what playback needs from a sequence parameter set: the coded
// picture size and the decoded picture buffer.
type hevcSPS struct {
	width, height int
	// maxDecPicBuffering is sps_max_dec_pic_buffering_minus1 + 1 for the
	// highest sub-layer, the buffer a decoder of every layer needs.
	maxDecPicBuffering int
}

// parseHEVCSPS reads seq_parameter_set_rbsp (H.265 7.3.2.2) up to the
// sub-layer ordering info.
func parseHEVCSPS(rbsp []byte) (hevcSPS, error) {
	r := &bitReader{data: rbsp}
	r.skip(4) // sps_video_parameter_set_id
	maxSubLayersMinus1 := r.bits(3)
	r.skip(1) // sps_temporal_id_nesting_flag
	// profile_tier_level(1, maxSubLayersMinus1): the general profile and
	// level, then each sub-layer's present flags, padding and fields.
	r.skip(96)
	profilePresent := make([]bool, maxSubLayersMinus1)
	levelPresent := make([]bool, maxSubLayersMinus1)
	for i := range maxSubLayersMinus1 {
		profilePresent[i] = r.bits(1) == 1
		levelPresent[i] = r.bits(1) == 1
	}
	if maxSubLayersMinus1 > 0 {
		r.skip(2 * (8 - maxSubLayersMinus1))
	}
	for i := range maxSubLayersMinus1 {
		if profilePresent[i] {
			r.skip(88)
		}
		if levelPresent[i] {
			r.skip(8)
		}
	}
	r.ue()           // sps_seq_parameter_set_id
	if r.ue() == 3 { // chroma_format_idc
		r.skip(1) // the separate plane flag
	}
	width := r.ue()     // pic_width_in_luma_samples
	height := r.ue()    // pic_height_in_luma_samples
	if r.bits(1) == 1 { // conformance_window_flag
		r.ue()
		r.ue()
		r.ue()
		r.ue()
	}
	r.ue() // bit_depth_luma_minus8
	r.ue() // bit_depth_chroma_minus8
	r.ue() // log2_max_pic_order_cnt_lsb_minus4
	first := maxSubLayersMinus1
	if r.bits(1) == 1 { // sps_sub_layer_ordering_info_present_flag
		first = 0
	}
	pictures := 0
	for range maxSubLayersMinus1 - first + 1 {
		pictures = r.ue() + 1 // sps_max_dec_pic_buffering_minus1
		r.ue()                // sps_max_num_reorder_pics
		r.ue()                // sps_max_latency_increase_plus1
	}
	if r.err != nil {
		return hevcSPS{}, r.err
	}
	// MaxDpbSize never exceeds 16 (A.4.2); a larger value is a misread.
	if pictures < 1 || pictures > 16 {
		return hevcSPS{}, fmt.Errorf("hevc: implausible decoded picture buffer %d", pictures)
	}
	return hevcSPS{width: width, height: height, maxDecPicBuffering: pictures}, nil
}

// bitReader reads big-endian bits and Exp-Golomb codes from a parameter set
// (this HEVC SPS, and the H.264 PPS id in pps.go), latching the first read
// past the end in err.
type bitReader struct {
	data []byte
	pos  int
	err  error
}

func (r *bitReader) bits(n int) int {
	var v int
	for range n {
		if r.pos >= len(r.data)*8 {
			r.err = errParameterSetTruncated
			return 0
		}
		v = v<<1 | int(r.data[r.pos/8]>>(7-r.pos%8)&1)
		r.pos++
	}
	return v
}

func (r *bitReader) skip(n int) {
	if r.pos+n > len(r.data)*8 {
		r.err = errParameterSetTruncated
	}
	r.pos += n
}

// ue reads an unsigned Exp-Golomb code. Codes longer than 31 bits are not
// valid in a parameter-set field read here and are treated as truncation.
func (r *bitReader) ue() int {
	zeros := 0
	for r.err == nil && r.bits(1) == 0 {
		zeros++
		if zeros > 31 {
			r.err = errParameterSetTruncated
			return 0
		}
	}
	return (1<<zeros - 1) + r.bits(zeros)
}
