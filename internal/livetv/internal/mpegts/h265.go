package mpegts

import (
	"strconv"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// H.265 NAL unit types (ITU-T H.265 table 7-1). A picture's units are 0 to
// 31, and those from HEVCFirstIRAP to HEVCLastIRAP belong to a picture a
// decoder can start at.
const (
	HEVCFirstIRAP = 16
	HEVCLastIRAP  = 23
	HEVCVPS       = 32
	HEVCSPS       = 33
	HEVCPPS       = 34
	// HEVCPrefixSEI is a unit of messages ahead of a picture.
	HEVCPrefixSEI = 39
)

// HEVCUnitType is the type of the H.265 NAL unit whose header begins with b.
func HEVCUnitType(b byte) int { return int(b>>1) & 0x3F }

// HEVCIsIRAP reports a unit of a picture a decoder can start at: an IDR
// picture, or one whose leading pictures the standard has a decoder drop.
func HEVCIsIRAP(unitType int) bool {
	return unitType >= HEVCFirstIRAP && unitType <= HEVCLastIRAP
}

// Limits of an H.265 sequence parameter set (ITU-T H.265 7.4.3.2.1, 7.4.8).
const (
	maxHEVCSubLayers    = 6
	maxHEVCRefPicSets   = 64
	maxHEVCDeltaPocs    = 16
	maxHEVCLongTermRefs = 32
)

// ParseHEVCSPS reads an H.265 sequence parameter set (ITU-T H.265 7.3.2.2)
// after its two-byte NAL header for the picture size, sample format, scan
// type, dynamic range and frame rate, and answers its id.
func ParseHEVCSPS(payload []byte, info *livetv.StreamInfo) (id int, err error) {
	r := &BitReader{b: Unescape(payload)}
	r.Bits(4) // sps_video_parameter_set_id
	subLayers := int(r.Bits(3))
	r.Bit() // sps_temporal_id_nesting_flag
	if subLayers > maxHEVCSubLayers {
		return 0, errShortBits
	}
	profile, level, interlaced := hevcProfile(r, subLayers)
	id = int(r.ue())
	chroma := r.ue()
	if chroma == 3 {
		r.Bit() // whether the three planes are coded apart
	}
	width, height := int64(r.ue()), int64(r.ue())
	if r.Bit() == 1 {
		unitX, unitY := int64(1), int64(1)
		if chroma == 1 || chroma == 2 {
			unitX = 2
		}
		if chroma == 1 {
			unitY = 2
		}
		left, right, top, bottom := int64(r.ue()), int64(r.ue()), int64(r.ue()), int64(r.ue())
		width -= unitX * (left + right)
		height -= unitY * (top + bottom)
	}
	depth := 8 + max(r.ue(), r.ue())
	if r.err != nil {
		return 0, r.err
	}
	if id > 15 || chroma > 3 || depth > 16 || width <= 0 || height <= 0 || width > 8192 || height > 8192 {
		return 0, errShortBits
	}
	info.Width, info.Height, info.Interlaced = int(width), int(height), interlaced
	info.VideoProfile, info.VideoLevel = hevcProfileName(profile), level
	info.BitDepth, info.Chroma = int(depth), Chroma(chroma)
	info.DynamicRange, info.FrameRate = "", 0
	// What follows says less and is longer: a set whose rest cannot be read
	// still gives the picture.
	if skipHEVCCoding(r, subLayers) && r.Bit() == 1 {
		hevcVUI(r, info)
	}
	return id, nil
}

// hevcProfile reads profile_tier_level (7.3.3). The level is ten times its
// number, as H.264's is.
func hevcProfile(r *BitReader, subLayers int) (profile uint32, level int, interlaced bool) {
	r.Bits(3) // general_profile_space, general_tier_flag
	profile = r.Bits(5)
	r.Bits(32) // general_profile_compatibility_flags
	progressive, fields := r.Bit(), r.Bit()
	r.Bits(32) // the other constraint flags, 46 bits with the next line
	r.Bits(14)
	level = int(r.Bits(8)) / 3
	var present [maxHEVCSubLayers][2]bool
	for i := range subLayers {
		present[i] = [2]bool{r.Bit() == 1, r.Bit() == 1}
	}
	if subLayers > 0 {
		r.Bits(2 * (8 - subLayers))
	}
	for i := range subLayers {
		if present[i][0] {
			r.Bits(32)
			r.Bits(32)
			r.Bits(24)
		}
		if present[i][1] {
			r.Bits(8)
		}
	}
	return profile, level, fields == 1 && progressive == 0
}

// skipHEVCCoding reads past the coding tools between the sample format and
// the VUI parameters, and reports whether it could.
func skipHEVCCoding(r *BitReader, subLayers int) bool {
	pocBits := int(r.ue()) + 4
	if pocBits > 16 {
		return false
	}
	first := subLayers
	if r.Bit() == 1 {
		first = 0
	}
	for range subLayers - first + 1 {
		r.ue()
		r.ue()
		r.ue()
	}
	for range 6 { // block sizes and transform depths
		r.ue()
	}
	if r.Bit() == 1 { // scaling_list_enabled_flag
		if listed := r.Bit(); listed == 1 {
			skipHEVCScalingLists(r)
		}
	}
	r.Bits(2)         // amp_enabled_flag, sample_adaptive_offset_enabled_flag
	if r.Bit() == 1 { // pcm_enabled_flag
		r.Bits(8)
		r.ue()
		r.ue()
		r.Bit()
	}
	if !skipHEVCRefPicSets(r) {
		return false
	}
	if r.Bit() == 1 { // long_term_ref_pics_present_flag
		n := r.ue()
		if n > maxHEVCLongTermRefs {
			return false
		}
		for range n {
			r.Bits(pocBits + 1)
		}
	}
	r.Bits(2) // sps_temporal_mvp_enabled_flag, strong_intra_smoothing_enabled_flag
	return r.err == nil
}

// skipHEVCScalingLists reads past scaling_list_data (7.3.4).
func skipHEVCScalingLists(r *BitReader) {
	for size := range 4 {
		step := 1
		if size == 3 {
			step = 3
		}
		for matrix := 0; matrix < 6 && r.err == nil; matrix += step {
			if r.Bit() == 0 {
				r.ue()
				continue
			}
			if size > 1 {
				r.se()
			}
			for range min(64, 1<<(4+2*size)) {
				r.se()
			}
		}
	}
}

// skipHEVCRefPicSets reads past the short-term reference picture sets
// (7.3.7), each of which may be written as a change to the one before.
func skipHEVCRefPicSets(r *BitReader) bool {
	sets := r.ue()
	if sets > maxHEVCRefPicSets {
		return false
	}
	pocs := 0 // of the set before
	for i := range sets {
		if i > 0 && r.Bit() == 1 {
			pocs = changedHEVCRefPicSet(r, pocs)
		} else {
			pocs = wholeHEVCRefPicSet(r)
		}
		if r.err != nil || pocs > maxHEVCDeltaPocs {
			return false
		}
	}
	return true
}

// changedHEVCRefPicSet reads past a set written as a change to one of pocs
// pictures, and answers how many it has.
func changedHEVCRefPicSet(r *BitReader, pocs int) int {
	r.Bit() // delta_rps_sign
	r.ue()  // abs_delta_rps_minus1
	kept := 0
	for range pocs + 1 {
		used := r.Bit() == 1
		if !used {
			used = r.Bit() == 1 // use_delta_flag, only written then
		}
		if used {
			kept++
		}
	}
	return kept
}

// wholeHEVCRefPicSet reads past a set written whole, and answers how many
// pictures it has.
func wholeHEVCRefPicSet(r *BitReader) int {
	negative, positive := r.ue(), r.ue()
	if negative > maxHEVCDeltaPocs || positive > maxHEVCDeltaPocs {
		return maxHEVCDeltaPocs + 1
	}
	pocs := int(negative + positive)
	for range pocs {
		r.ue()
		r.Bit()
	}
	return pocs
}

// Transfer characteristics that make a picture HDR (ITU-T H.273 table 3).
const (
	transferPQ  = 16
	transferHLG = 18
)

// DynamicRange is what pictures with these transfer characteristics (ITU-T
// H.273 table 3) are, "" for SDR.
func DynamicRange(transfer uint32) string {
	switch transfer {
	case transferPQ:
		return livetv.DynamicRangeHDR10
	case transferHLG:
		return livetv.DynamicRangeHLG
	}
	return ""
}

// HEVCPreferredRange reads an H.265 SEI unit, after its two-byte NAL header,
// for the transfer characteristics to use in place of the parameter set's
// (alternative_transfer_characteristics, ITU-T H.265 D.2.38), and answers the
// dynamic range they make. Broadcasters send HLG so (ETSI TS 101 154): a
// receiver that knows only SDR goes by the parameter set.
func HEVCPreferredRange(payload []byte) (preferred string, ok bool) {
	const alternativeTransfer, unspecified = 147, 2
	for kind, message := range seiMessages(Unescape(payload)) {
		if kind == alternativeTransfer && len(message) > 0 && message[0] != unspecified {
			return DynamicRange(uint32(message[0])), true
		}
	}
	return "", false
}

// hevcVUI reads the VUI parameters (E.2.1) as far as the frame rate.
func hevcVUI(r *BitReader, info *livetv.StreamInfo) {
	if r.Bit() == 1 && r.Bits(8) == 255 { // aspect_ratio_idc, Extended_SAR
		r.Bits(32)
	}
	if r.Bit() == 1 { // overscan_info_present_flag
		r.Bit()
	}
	if r.Bit() == 1 { // video_signal_type_present_flag
		r.Bits(4)
		if r.Bit() == 1 { // primaries, transfer and matrix follow
			r.Bits(8)
			transfer := r.Bits(8)
			r.Bits(8)
			if r.err == nil {
				info.DynamicRange = DynamicRange(transfer)
			}
		}
	}
	if r.Bit() == 1 { // chroma_loc_info_present_flag
		r.ue()
		r.ue()
	}
	r.Bit() // neutral_chroma_indication_flag
	if r.Bit() == 1 && r.err == nil {
		info.Interlaced = true // field_seq_flag: each picture is one field
	}
	r.Bit()           // frame_field_info_present_flag
	if r.Bit() == 1 { // default_display_window_flag
		for range 4 {
			r.ue()
		}
	}
	if r.Bit() == 0 {
		return
	}
	units, scale := r.Bits(32), r.Bits(32)
	if r.err == nil && units > 0 && scale > 0 {
		info.FrameRate = float64(scale) / float64(units)
	}
}

// The profiles players take, by hevcProfileName.
const (
	HEVCMain   = "main"
	HEVCMain10 = "main10"
)

// hevcProfileName names an H.265 general_profile_idc in lower case; a
// number for one it does not name.
func hevcProfileName(profile uint32) string {
	switch profile {
	case 1:
		return HEVCMain
	case 2:
		return HEVCMain10
	}
	return strconv.FormatUint(uint64(profile), 10)
}
