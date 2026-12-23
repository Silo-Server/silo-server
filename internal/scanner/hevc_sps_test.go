package scanner

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// The dumps are ffprobe -show_data output for x265 test encodes tagged level
// 6.2, checked against FFmpeg's trace_headers bitstream filter.
func TestHEVCMaxDecPicBufferingFromFFprobeDump(t *testing.T) {
	for _, tc := range []struct {
		name          string
		dump          string
		width, height int
		want          int
	}{
		{
			// Matroska CodecPrivate: an hvcC record holding VPS, SPS and PPS.
			name: "hvcC record",
			dump: `
00000000: 0122 2000 0000 9000 0000 0000 baf0 00fc  ." .............
00000010: fdfa fa00 000f 0320 0001 0018 4001 0c01  ....... ....@...
00000020: ffff 2220 0000 0300 9000 0003 0000 0300  .." ............
00000030: ba9d 9809 2100 0100 2b42 0101 2220 0000  ....!...+B.." ..
00000040: 0300 9000 0003 0000 0300 baa0 0a08 0c1f  ................
00000050: 3b65 9d99 2930 bc05 a020 0000 0300 2000  ;e..)0... .... .
00000060: 0003 0301 2200 0100 0644 01c0 73c1 89    ...."....D..s..
`,
			width: 3840, height: 2160,
			want: 7,
		},
		{
			// MPEG-TS extradata is Annex B. Three temporal sub-layers put
			// sub-layer fields in profile_tier_level before the buffer.
			name: "Annex B with sub-layers",
			dump: `
00000000: 0000 0001 4001 0c04 ffff 2220 0000 0300  ....@....." ....
00000010: 9000 0003 0000 0300 ba00 0095 94ac a565  ...............e
00000020: 0240 0000 0000 0142 0104 2220 0000 0300  .@.....B.." ....
00000030: 9000 0003 0000 0300 ba00 00a0 0a08 0c1f  ................
00000040: 3b65 9594 aca5 654a 4c2f 0168 0800 0003  ;e....eJL/.h....
00000050: 0008 0000 0300 c040 0000 0000 0144 01c0  .......@.....D..
00000060: 73c1 8900                                s...
`,
			width: 3840, height: 2160,
			want: 5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hevcDecPicBuffering(parseFFprobeDataDump(tc.dump), tc.width, tc.height); got != tc.want {
				t.Fatalf("hevcDecPicBuffering = %d, want %d", got, tc.want)
			}
		})
	}
}

// A stream that crops past what playback assumes, uses tiles or has a set that
// can't be read reports no buffer, even when its first SPS declares one.
func TestHEVCNoDecPicBufferingWhenUnprovable(t *testing.T) {
	for _, tc := range []struct {
		name          string
		dump          string
		width, height int
		want          int
	}{
		{
			// A 3840x2160 encode declaring 7 pictures, cropped to 3840x1600
			// by its conformance window (hevc_metadata crop_bottom=560). Level
			// 5.1 allows a 3840x1600 picture 8 but the coded 3840x2160 one 6,
			// so the buffer is not recorded. The SEI array is removed.
			name: "hvcC record cropped past block padding",
			dump: `
00000000: 0122 2000 0000 9000 0000 0000 baf0 00fc  ." .............
00000010: fdfa fa00 000f 0320 0001 0018 4001 0c01  ....... ....@...
00000020: ffff 2220 0000 0300 9000 0003 0000 0300  .." ............
00000030: ba9d 9809 2100 0100 2d42 0101 2220 0000  ....!...-B.." ..
00000040: 0300 9000 0003 0000 0300 baa0 01e0 2002  .............. .
00000050: 1c7c 0232 d967 664a 4c2f 0168 0800 001f  .|.2.gfJL/.h....
00000060: 4800 02ee 0040 2200 0100 0644 01c0 73c1  H....@"....D..s.
00000070: 89                                       .
`,
			width: 3840, height: 1600,
		},
		{
			name: "same record stored at its coded size",
			dump: `
00000000: 0122 2000 0000 9000 0000 0000 baf0 00fc  ." .............
00000010: fdfa fa00 000f 0320 0001 0018 4001 0c01  ....... ....@...
00000020: ffff 2220 0000 0300 9000 0003 0000 0300  .." ............
00000030: ba9d 9809 2100 0100 2d42 0101 2220 0000  ....!...-B.." ..
00000040: 0300 9000 0003 0000 0300 baa0 01e0 2002  .............. .
00000050: 1c7c 0232 d967 664a 4c2f 0168 0800 001f  .|.2.gfJL/.h....
00000060: 4800 02ee 0040 2200 0100 0644 01c0 73c1  H....@"....D..s.
00000070: 89                                       .
`,
			width: 3840, height: 2160,
			want: 7,
		},
		{
			// It promises a fourth array it doesn't hold.
			name: "hvcC record cut short",
			dump: `
00000000: 0122 2000 0000 9000 0000 0000 baf0 00fc  ." .............
00000010: fdfa fa00 000f 0420 0001 0018 4001 0c01  ....... ....@...
00000020: ffff 2220 0000 0300 9000 0003 0000 0300  .." ............
00000030: ba9d 9809 2100 0100 2d42 0101 2220 0000  ....!...-B.." ..
00000040: 0300 9000 0003 0000 0300 baa0 01e0 2002  .............. .
00000050: 1c7c 0232 d967 664a 4c2f 0168 0800 001f  .|.2.gfJL/.h....
00000060: 4800 02ee 0040 2200 0100 0644 01c0 73c1  H....@"....D..s.
00000070: 89                                       .
`,
			width: 3840, height: 2160,
		},
		{
			// The first record with tiles_enabled_flag set in its PPS. Level 6
			// allows more tiles than level 5, so the buffer is not recorded.
			name: "hvcC record with tiles",
			dump: `
00000000: 0122 2000 0000 9000 0000 0000 baf0 00fc  ." .............
00000010: fdfa fa00 000f 0320 0001 0018 4001 0c01  ....... ....@...
00000020: ffff 2220 0000 0300 9000 0003 0000 0300  .." ............
00000030: ba9d 9809 2100 0100 2b42 0101 2220 0000  ....!...+B.." ..
00000040: 0300 9000 0003 0000 0300 baa0 0a08 0c1f  ................
00000050: 3b65 9d99 2930 bc05 a020 0000 0300 2000  ;e..)0... .... .
00000060: 0003 0301 2200 0100 0644 01c0 73c3 89    ...."....D..s..
`,
			width: 3840, height: 2160,
		},
		{
			name: "SPS cut short",
			dump: `
00000000: 0000 0001 4001 0c01 ffff 2220 0000 0300  ....@....." ....
00000010: 9000 0003 0000 0300 ba95 9009 0000 0000  ................
00000020: 0142 0101 2220 0000 0300 9000 0003 0000  .B.." ..........
`,
			width: 3840, height: 2160,
		},
		{
			// The Annex B dump above with a second SPS cut inside its header:
			// the stream may switch to a set nobody could read.
			name: "second SPS unreadable",
			dump: `
00000000: 0000 0001 4001 0c04 ffff 2220 0000 0300  ....@....." ....
00000010: 9000 0003 0000 0300 ba00 0095 94ac a565  ...............e
00000020: 0240 0000 0000 0142 0104 2220 0000 0300  .@.....B.." ....
00000030: 9000 0003 0000 0300 ba00 00a0 0a08 0c1f  ................
00000040: 3b65 9594 aca5 654a 4c2f 0168 0800 0003  ;e....eJL/.h....
00000050: 0008 0000 0300 c040 0000 0000 0144 01c0  .......@.....D..
00000060: 73c1 8900 0000 0142                      s......B
`,
			width: 3840, height: 2160,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := hevcDecPicBuffering(parseFFprobeDataDump(tc.dump), tc.width, tc.height); got != tc.want {
				t.Fatalf("hevcDecPicBuffering = %d, want %d", got, tc.want)
			}
		})
	}
}

// Playback's probe repair reads a 6.x-tagged HEVC track's buffer once: a
// stored 0 (parameter sets unreadable) settles it as much as a real value.
func TestPrimaryVideoTrackMissingDecPicBuffering(t *testing.T) {
	zero := 0
	for _, tc := range []struct {
		name  string
		track models.VideoTrack
		want  bool
	}{
		{name: "6.2 never read", track: models.VideoTrack{Codec: "hevc", Level: 186}, want: true},
		{name: "6.2 read but unknown", track: models.VideoTrack{Codec: "hevc", Level: 186, MaxDecPicBuffering: &zero}},
		{name: "5.1 is not read", track: models.VideoTrack{Codec: "hevc", Level: 153}},
	} {
		if got := primaryVideoTrackMissingDecPicBuffering([]models.VideoTrack{tc.track}); got != tc.want {
			t.Errorf("%s: missing = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// Opening a file repairs a Matroska row probed before the video track's own
// bitrate was read, once, and only where other audio tracks inflate its rate.
func TestNeedsPlaybackProbeRepairReadsVideoBitrateOnce(t *testing.T) {
	probed := time.Now()
	file := func(container string, audioTracks int, track models.VideoTrack) *models.MediaFile {
		track.Codec, track.ColorRange = "h264", "tv"
		return &models.MediaFile{
			Container: container, Bitrate: 12_000, Duration: 7200, FileSize: 8 << 30, ProbeSource: "local", ProbeUpdatedAt: &probed,
			CodecVideo: "h264", CodecAudio: "ac3", Resolution: "1080p", Chapters: []models.MediaChapter{},
			VideoTracks: []models.VideoTrack{track}, AudioTracks: make([]models.AudioTrack, audioTracks),
		}
	}
	unknownRate := file("mkv", 2, models.VideoTrack{})
	unknownRate.Bitrate = 0
	for _, tc := range []struct {
		name string
		file *models.MediaFile
		want bool
	}{
		{name: "never read", file: file("mkv", 2, models.VideoTrack{}), want: true},
		{name: "read but unknown", file: file("mkv", 2, models.VideoTrack{BitrateRead: true})},
		{name: "known", file: file("mkv", 2, models.VideoTrack{Bitrate: 8_000})},
		{name: "file rate unknown", file: unknownRate},
		{name: "one audio track", file: file("mkv", 1, models.VideoTrack{})},
		{name: "not Matroska", file: file("mp4", 2, models.VideoTrack{})},
	} {
		if got := needsPlaybackProbeRepair(tc.file); got != tc.want {
			t.Errorf("%s: repair = %v, want %v", tc.name, got, tc.want)
		}
		if NeedsCriticalProbeRepair(tc.file) {
			t.Errorf("%s: a scan would reprobe the file", tc.name)
		}
	}

	// The read is for a play: browsing doesn't start it. It is optional: a file
	// it fails for still plays, and later plays don't wait for it again until
	// the file changes.
	unread := file("mkv", 2, models.VideoTrack{})
	unread.ID = 7
	calls := 0
	repo := &probeRepairTestRepository{files: map[int]*models.MediaFile{unread.ID: unread}}
	ensurer := &PlaybackProbeEnsurer{
		fileRepo:    repo,
		ffprobePath: "ffprobe", timeout: time.Second,
		probeFile: func(context.Context, string, string) (*ProbeData, error) {
			calls++
			return nil, errors.New("slow storage")
		},
	}
	if _, err := ensurer.EnsureProbeOnly(t.Context(), unread); err != nil || calls != 0 {
		t.Fatalf("browsing: error %v, %d reads, want none", err, calls)
	}
	for _, step := range []struct {
		size  int64
		calls int
	}{{unread.FileSize, 1}, {unread.FileSize, 1}, {unread.FileSize + 1, 2}} {
		unread.FileSize = step.size
		if got, err := ensurer.EnsureCopySafetyCached(t.Context(), unread); err != nil || got != unread || calls != step.calls {
			t.Fatalf("size %d: file %p, error %v, %d reads, want %d", step.size, got, err, calls, step.calls)
		}
	}

	// With every probe slot busy the play goes ahead without the read. A read
	// that works stores the bitrate and nothing else.
	unread.FileSize++
	unread.Chapters = []models.MediaChapter{{Title: "One", Source: chapterSourceEmbedded, ThumbnailPath: "one.jpg"}}
	ensurer.probeFile = func(context.Context, string, string) (*ProbeData, error) {
		return &ProbeData{VideoTracks: []VideoTrackInfo{{Bitrate: 8_000}}, Chapters: []ChapterInfo{{Title: "One"}}}, nil
	}
	ensurer.probeSlots = make(chan struct{}, 1)
	ensurer.probeSlots <- struct{}{}
	if got, err := ensurer.EnsureCopySafetyCached(t.Context(), unread); err != nil || got.VideoTracks[0].BitrateRead {
		t.Fatalf("busy: tracks %+v, error %v, want the read skipped", got.VideoTracks, err)
	}
	<-ensurer.probeSlots
	// The caller's file was replaced after its access check.
	replaced := *unread
	replaced.FileSize--
	if got, err := ensurer.EnsureCopySafetyCached(t.Context(), &replaced); err != nil || got != &replaced || repo.files[unread.ID].VideoTracks[0].BitrateRead {
		t.Fatalf("replaced: file %+v, error %v, want no read", got, err)
	}
	// The row moved to another library after the caller's access check.
	held := *unread
	unread.MediaFolderID = held.MediaFolderID + 1
	got, err := ensurer.EnsureCopySafetyCached(t.Context(), &held)
	if err != nil || got.VideoTracks[0].Bitrate != 8_000 || !got.VideoTracks[0].BitrateRead {
		t.Fatalf("tracks %+v, error %v, want the bitrate read", got.VideoTracks, err)
	}
	if got.MediaFolderID != held.MediaFolderID {
		t.Fatal("the read replaced the row the caller had checked access to")
	}
	got = repo.files[unread.ID]
	if !got.VideoTracks[0].BitrateRead || len(got.AudioTracks) != 2 || len(got.Chapters) != 1 || got.Chapters[0].ThumbnailPath != "one.jpg" {
		t.Fatalf("the read changed audio %+v or chapters %+v", got.AudioTracks, got.Chapters)
	}
}
