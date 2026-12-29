package scanner

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

func TestRepairMissingVideoRate(t *testing.T) {
	for _, tc := range []struct {
		name, container, streams, codec, rate string
		tracks                                []models.VideoTrack
	}{
		{
			name: "cover before movie", container: "mp4",
			streams: `[
				{"codec_type":"video","codec_name":"mjpeg","avg_frame_rate":"0/0","r_frame_rate":"90000/1","disposition":{"attached_pic":1}},
				{"codec_type":"audio","codec_name":"aac"},
				{"codec_type":"video","codec_name":"h264","pix_fmt":"yuv420p","width":954,"height":720,"avg_frame_rate":"2997/100"}
			]`,
			codec: "h264", rate: "29.970",
			tracks: []models.VideoTrack{{Codec: "mjpeg", ColorRange: "pc"}, {Codec: "h264", ColorRange: "tv", FrameRate: "29.970"}},
		},
		{
			name: "WMV without average", container: "asf",
			streams: `[{"codec_type":"video","codec_name":"wmv3","pix_fmt":"yuv420p","width":1280,"height":720,"avg_frame_rate":"0/0","r_frame_rate":"24000/1001"}]`,
			codec:   "wmv3", rate: "23.976",
			tracks: []models.VideoTrack{{Codec: "wmv3", ColorRange: "tv"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := time.Date(2026, time.December, 1, 0, 0, 0, 0, time.UTC)
			file := &models.MediaFile{
				ProbeSource: "local", ProbeUpdatedAt: &old, Duration: 60, Container: tc.container,
				CodecVideo: tc.tracks[0].Codec, Resolution: "720p", VideoTracks: tc.tracks, Chapters: []models.MediaChapter{},
			}
			if !NeedsCriticalProbeRepair(file) {
				t.Error("stale catalog row skipped repair")
			}
			raw := ffprobeOutput{Format: ffprobeFormat{FormatName: tc.container, Duration: "60", BitRate: "4000000"}}
			if err := json.Unmarshal([]byte(tc.streams), &raw.Streams); err != nil {
				t.Fatal(err)
			}
			applyProbeData(file, convertProbeData(&raw), "local")
			if file.CodecVideo != tc.codec || len(file.VideoTracks) != 1 || file.VideoTracks[0].FrameRate != tc.rate {
				t.Fatalf("unexpected video facts: %+v", file.VideoTracks)
			}
			if file.VideoTracks[0].BitDepth == 0 || file.Bitrate == 0 || file.VideoTracks[0].Width == 0 || file.VideoTracks[0].Height == 0 {
				t.Fatal("missing video metadata after repair")
			}
			if NeedsCriticalProbeRepair(file) {
				t.Error("repaired row requested another probe")
			}
		})
	}
}

func TestUnresolvedVideoRateDoesNotLoop(t *testing.T) {
	raw := ffprobeOutput{Format: ffprobeFormat{FormatName: "asf", Duration: "60", BitRate: "4000000"},
		Streams: []ffprobeStream{{CodecType: "video", CodecName: "wmv3", Width: 1280, Height: 720, AvgFrameRate: "0/0", RFrameRate: "90000/1"}}}
	file := &models.MediaFile{}
	applyProbeData(file, convertProbeData(&raw), "local")
	if file.VideoTracks[0].FrameRate != "" || NeedsCriticalProbeRepair(file) {
		t.Fatal("invalid base rate must stay unknown without triggering repeated probes")
	}
}
