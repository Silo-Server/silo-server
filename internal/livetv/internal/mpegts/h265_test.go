package mpegts

import (
	"encoding/hex"
	"math"
	"slices"
	"testing"

	"github.com/Silo-Server/silo-server/internal/livetv"
)

// Sequence parameter sets x265 wrote, without their unit header, and what
// ffprobe says of the streams they came from. fields is one picture a field,
// which ffprobe does not report.
var hevcSets = map[string]struct {
	sps  string
	want livetv.StreamInfo
}{
	"1080p SDR": {"01016000000300900000030000030078a003c0801107cb965654a4c2f0168080000003008000000c84",
		livetv.StreamInfo{VideoProfile: "main", VideoLevel: 40, Width: 1920, Height: 1080, BitDepth: 8, Chroma: livetv.Chroma420, FrameRate: 25}},
	"2160p HDR10": {"01022000000300900000030000030099a001e020021c4d965654a4c2f016a122012080000003008000001904",
		livetv.StreamInfo{VideoProfile: "main10", VideoLevel: 51, Width: 3840, Height: 2160, BitDepth: 10, Chroma: livetv.Chroma420, FrameRate: 50,
			DynamicRange: livetv.DynamicRangeHDR10}},
	"2160p HLG, temporal layers": {"040220000003009000000300000300990000a001e020021c4d965652b295952930bc05a84890482000007d20001d4c01",
		livetv.StreamInfo{VideoProfile: "main10", VideoLevel: 51, Width: 3840, Height: 2160, BitDepth: 10, Chroma: livetv.Chroma420, FrameRate: 60000.0 / 1001,
			DynamicRange: livetv.DynamicRangeHLG}},
	"fields": {"01016000000300400000030000030078a003c080221f7965654a4c2f0168680000030008000003019040",
		livetv.StreamInfo{VideoProfile: "main", VideoLevel: 40, Width: 1920, Height: 540, BitDepth: 8, Chroma: livetv.Chroma420, FrameRate: 50, Interlaced: true}},
	"10-bit 4:2:2": {"010408000003009d08000003000078b00280802d136595952930bc05a02000007d20001d4c01",
		livetv.StreamInfo{VideoProfile: "4", VideoLevel: 40, Width: 1280, Height: 720, BitDepth: 10, Chroma: livetv.Chroma422, FrameRate: 60000.0 / 1001}},
	"scaling lists": {"0101600000030090000003000003007ba003c0801107cb965654a4f841323666d99b2350b2646ccdb33646a1c4c8d99b666c8d434991b336ccd91a8204c8d99b666c8d4132646ccdb33646a10214414a30a52840a52b0914a5650b14a5652868a52b294a1a29594a50b1594a5093294a10294a30a5105242c4288294614a50814a5612294aca16294aca50d14a5652943452b294a162b294a1265294205294614a20a48708510528c294a10294ac245295942c529594a3c1214aca528f0485652942609194a50b826294a190485287412141082404b0d10a20a5185294205295848a52b2858a52b29434529594a50d14aca52858aca5284994a50c8242943a090a08412025820214414a30a52840a52b0914a5650982429594a3ca090aca528f28246529426504c52942ec1214a1928242874a0901094904c4288294614a50814a561704852b284ca090aca51e5282465294794ac1214a132b2824285d94a090325294614a20a484990a20a5185294205295848a52b2858a52b29434529594a50d14aca52858aca5284994a50814a51852882921444288294614a50814a5612294aca16294aca50d14a5652943452b294a162b294a1265294205294614a20a4858c4288294614a50814a5612294aca16294aca51e090a56529478242b294a13048ca5285c1314a50c8242943a090a08412025850c4288294614a50814a5612294aca16294aca50d14a5652943452b294a162b294a126529432090a50e824282104809616144288294614a50814a5612294aca1304852b294794121594a51e5048ca5284ca098a5285d82429432504850e9412021292181c4288294614a50814a561704852b284ca090aca51e5282465294794ac1214a132b2824285d94a090325294614a20a484990a20a5185294205295848a52b2858a52b29434529594a50d14aca52858aca5284994a50814a518528829214310a20a5185294205295848a52b2858a52b29434529594a50d14aca52858aca5284994a50c8242943a090a084120251780b4040000003004000000c82",
		livetv.StreamInfo{VideoProfile: "main", VideoLevel: 41, Width: 1920, Height: 1080, BitDepth: 8, Chroma: livetv.Chroma420, FrameRate: 50}},
}

func TestParseHEVCSPS(t *testing.T) {
	for name, tc := range hevcSets {
		t.Run(name, func(t *testing.T) {
			sps, err := hex.DecodeString(tc.sps)
			if err != nil {
				t.Fatal(err)
			}
			var got livetv.StreamInfo
			if _, err := ParseHEVCSPS(sps, &got); err != nil {
				t.Fatal(err)
			}
			if math.Abs(got.FrameRate-tc.want.FrameRate) > 0.001 {
				t.Errorf("frame rate %v, want %v", got.FrameRate, tc.want.FrameRate)
			}
			got.FrameRate = tc.want.FrameRate
			if got != tc.want {
				t.Errorf("read %+v\nwant %+v", got, tc.want)
			}
		})
	}
}

// A set cut short, as loss in a broadcast cuts it, never claims a picture it
// did not read, and one whose end is lost keeps the picture it did.
func TestParseHEVCSPSCutShort(t *testing.T) {
	for name, tc := range hevcSets {
		sps, _ := hex.DecodeString(tc.sps)
		for n := range sps {
			var got livetv.StreamInfo
			if _, err := ParseHEVCSPS(sps[:n], &got); err != nil {
				if got != (livetv.StreamInfo{}) {
					t.Fatalf("%s cut to %d bytes: refused, but filled %+v", name, n, got)
				}
				continue
			}
			if got.Width != tc.want.Width || got.Height != tc.want.Height || got.BitDepth != tc.want.BitDepth {
				t.Fatalf("%s cut to %d bytes: read %+v", name, n, got)
			}
		}
	}
}

// A message can ask for other transfer characteristics than the parameter set
// names: broadcasters send HLG so. One that is not whole says nothing.
func TestHEVCPreferredRange(t *testing.T) {
	for name, tc := range map[string]struct {
		unit []byte
		want string
		ok   bool
	}{
		"HLG":                   {[]byte{147, 1, 18, 0x80}, livetv.DynamicRangeHLG, true},
		"HLG behind another":    {[]byte{136, 3, 0, 0, 3, 1, 147, 1, 18, 0x80}, livetv.DynamicRangeHLG, true}, // and an escaped byte
		"HLG behind a long one": {slices.Concat([]byte{5, 255, 2}, make([]byte, 257), []byte{147, 1, 18, 0x80}), livetv.DynamicRangeHLG, true},
		"BT.709":                {[]byte{147, 1, 1, 0x80}, "", true},
		"unspecified":           {[]byte{147, 1, 2, 0x80}, "", false},
		"another message":       {[]byte{137, 1, 18, 0x80}, "", false},
		"cut in the message":    {[]byte{147, 1}, "", false},
		"cut in its size":       {[]byte{147, 255}, "", false},
		"cut before it":         {[]byte{136, 24, 0, 147, 1, 18}, "", false},
		"empty":                 {nil, "", false},
	} {
		if got, ok := HEVCPreferredRange(tc.unit); got != tc.want || ok != tc.ok {
			t.Errorf("%s: %q, %v", name, got, ok)
		}
	}
}
