package scanner

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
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

// hevcSPSNALType is the sequence parameter set NAL unit type (H.265 table 7-1).
const hevcSPSNALType = 33

// applyPrimaryHEVCDecPicBuffering records the decoded picture buffer the
// primary video stream's sequence parameter set declares, when
// models.HEVCLevelNeedsDecPicBuffering selects the stream. A stream whose
// parameter sets are read but cannot be parsed records 0, so playback's
// probe repair does not read it again. A failed read is not fatal: the
// stream keeps no value, and the next playback repair or scan reads it
// again. A canceled or expired caller context is returned, so a
// half-finished probe is not stored.
func applyPrimaryHEVCDecPicBuffering(ctx context.Context, ffprobePath, filePath string, streams []ffprobeStream, limits probeLimits) error {
	for i := range streams {
		if !mediaprobe.IsPrimaryVideoStream(streams[i]) {
			continue
		}
		if !models.HEVCLevelNeedsDecPicBuffering(streams[i].CodecName, streams[i].Level) {
			return nil
		}
		pictures, err := probeHEVCDecPicBuffering(ctx, ffprobePath, filePath, streams[i].Index, limits)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return ctxErr
			}
			slog.WarnContext(ctx, "scanner: could not read the HEVC parameter sets; the next playback or scan reads them again",
				"component", "scanner",
				"path", filePath,
				"error", err,
			)
			return nil
		}
		streams[i].MaxDecPicBuffering = &pictures
		return nil
	}
	return nil
}

// probeHEVCDecPicBuffering asks ffprobe for one stream's extradata and returns
// the decoded picture buffer its sequence parameter set declares, or 0 when
// the extradata holds no parseable SPS. The main probe cannot ask for
// extradata: -show_data would also dump every attachment, fonts included.
func probeHEVCDecPicBuffering(ctx context.Context, ffprobePath, filePath string, streamIndex int, limits probeLimits) (int, error) {
	probeCtx, cancel := context.WithTimeout(ctx, hevcParameterSetProbeTimeout)
	defer cancel()
	args := append(append([]string{}, limits.inputOptions...),
		"-v", "error",
		"-print_format", "json",
		"-select_streams", strconv.Itoa(streamIndex),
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
			return 0, fmt.Errorf("%w: no parameter sets for %s within %s", errProbeTimeout, filePath, hevcParameterSetProbeTimeout)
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
	if len(raw.Streams) == 0 {
		return 0, nil
	}
	pictures, _ := hevcMaxDecPicBuffering(parseFFprobeDataDump(raw.Streams[0].Extradata))
	return pictures, nil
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

// hevcMaxDecPicBuffering returns the largest decoded picture buffer any base
// layer SPS in extradata declares. extradata is an hvcC configuration record
// (MP4, Matroska) or an Annex B byte stream (MPEG-TS, raw HEVC).
func hevcMaxDecPicBuffering(extradata []byte) (int, bool) {
	best := 0
	for _, nal := range hevcExtradataNALs(extradata) {
		if len(nal) < 3 || int(nal[0]>>1)&0x3f != hevcSPSNALType || (nal[0]&1)<<5|nal[1]>>3 != 0 {
			continue
		}
		if pictures, err := spsMaxDecPicBuffering(unescapeRBSP(nal[2:])); err == nil {
			best = max(best, pictures)
		}
	}
	return best, best > 0
}

// hevcExtradataNALs splits extradata into NAL units. Like FFmpeg, it reads
// anything that does not open with an Annex B start code as an hvcC record,
// whose configurationVersion some muxers write as 0.
func hevcExtradataNALs(data []byte) [][]byte {
	if len(data) < 23 || data[0] == 0 && data[1] == 0 && data[2] <= 1 {
		return splitAnnexBNALs(data)
	}
	var nals [][]byte
	pos := 23
	for range int(data[22]) {
		if pos+3 > len(data) {
			return nals
		}
		count := int(data[pos+1])<<8 | int(data[pos+2])
		pos += 3
		for range count {
			if pos+2 > len(data) {
				return nals
			}
			size := int(data[pos])<<8 | int(data[pos+1])
			pos += 2
			if pos+size > len(data) {
				return nals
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

var errSPSTruncated = errors.New("hevc: sequence parameter set ends early")

// spsMaxDecPicBuffering reads seq_parameter_set_rbsp (H.265 7.3.2.2) up to
// the sub-layer ordering info and returns sps_max_dec_pic_buffering_minus1 + 1
// for the highest sub-layer, the buffer a decoder of every layer needs.
func spsMaxDecPicBuffering(rbsp []byte) (int, error) {
	r := &spsBitReader{data: rbsp}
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
	r.ue()              // pic_width_in_luma_samples
	r.ue()              // pic_height_in_luma_samples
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
		return 0, r.err
	}
	// MaxDpbSize never exceeds 16 (A.4.2); a larger value is a misread.
	if pictures < 1 || pictures > 16 {
		return 0, fmt.Errorf("hevc: implausible decoded picture buffer %d", pictures)
	}
	return pictures, nil
}

// spsBitReader reads big-endian bits and Exp-Golomb codes, latching the first
// read past the end in err.
type spsBitReader struct {
	data []byte
	pos  int
	err  error
}

func (r *spsBitReader) bits(n int) int {
	var v int
	for range n {
		if r.pos >= len(r.data)*8 {
			r.err = errSPSTruncated
			return 0
		}
		v = v<<1 | int(r.data[r.pos/8]>>(7-r.pos%8)&1)
		r.pos++
	}
	return v
}

func (r *spsBitReader) skip(n int) {
	if r.pos+n > len(r.data)*8 {
		r.err = errSPSTruncated
	}
	r.pos += n
}

// ue reads an unsigned Exp-Golomb code. Codes longer than 31 bits are not
// valid in an SPS field read here and are treated as truncation.
func (r *spsBitReader) ue() int {
	zeros := 0
	for r.err == nil && r.bits(1) == 0 {
		zeros++
		if zeros > 31 {
			r.err = errSPSTruncated
			return 0
		}
	}
	return (1<<zeros - 1) + r.bits(zeros)
}
