package mediaprobe

import "bytes"

const (
	dolbyVisionAVCConfig  = "dvcC"
	dolbyVisionHEVCConfig = "dvvC"
)

func readDolbyVisionConfig(data []byte) (SideData, bool) {
	// Version 1.0 puts the profile, level and layer flags in the third
	// and fourth bytes. Later profiles require the compatibility byte.
	var zero [19]byte
	if len(data) < 5 || len(data) > 24 || data[0] != 1 || data[1] != 0 ||
		data[4]&15 != 0 || !bytes.Equal(data[5:], zero[:len(data)-5]) {
		return SideData{}, false
	}
	fields := be.Uint16(data[2:])
	d := SideData{
		SideDataType:        "DOVI configuration record",
		DVProfile:           int(fields >> 9),
		DVLevel:             int(fields >> 3 & 63),
		DVRPUPresent:        int(fields >> 2 & 1),
		DVElPresent:         int(fields >> 1 & 1),
		DVBlPresent:         int(fields & 1),
		DVBLCompatID:        int(data[4] >> 4),
		DVBLCompatIDPresent: true,
	}
	// Single-layer HEVC profiles have the same base-layer SPS as HEVC.
	switch d.DVProfile {
	case 5, 8:
		return d, d.DVLevel > 0 && d.DVBlPresent == 1 && d.DVRPUPresent == 1 && d.DVElPresent == 0
	default:
		return d, false
	}
}
