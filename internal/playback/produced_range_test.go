package playback

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

// A subtitle change keeps a growing stream only where it holds the viewer's
// position (#7050), so the range must not promise what the stream lost or will
// never produce.
func TestProducedRange(t *testing.T) {
	const playlist = "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:1191\n" +
		"#EXTINF:1,\nseg_01191.m4s\n#EXTINF:0.5,\nseg_01192.m4s\n#EXTINF:0.5,\nseg_01193.m4s\n#EXTINF:0.5,\nseg_01194.m4s\n"
	listed := ProducedRange{StartSeconds: 2383.5, EndSeconds: 2386}
	// FFmpeg starts on the keyframe before the resume position, so a player
	// that has just started asks before the playlist gets there.
	started := ProducedRange{StartSeconds: 2383.5, EndSeconds: 2386.27}
	remove := func(t *testing.T, s *TranscodeSession, name string) {
		if err := os.Remove(filepath.Join(s.outputDir, name)); err != nil {
			t.Fatal(err)
		}
	}
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *TranscodeSession)
		want  ProducedRange
		known bool
	}{
		{"finished", func(*testing.T, *TranscodeSession) {}, listed, true},
		{"running, resume position not listed yet", func(_ *testing.T, s *TranscodeSession) { s.running = true }, started, true},
		{"running, nothing listed yet", func(t *testing.T, s *TranscodeSession) {
			s.running = true
			remove(t, s, "stream.m3u8")
		}, started, true},
		{"running, playlist left by the run before", func(_ *testing.T, s *TranscodeSession) {
			s.running, s.inheritedManifest = true, statManifest(s.outputDir)
			s.opts.SeekSeconds = 2383.5
		}, ProducedRange{StartSeconds: 2383.5, EndSeconds: 2383.5}, true},
		{"finished, nothing listed", func(t *testing.T, s *TranscodeSession) { remove(t, s, "stream.m3u8") }, ProducedRange{}, false},
		{"FFmpeg failed", func(_ *testing.T, s *TranscodeSession) { s.waitErr = errors.New("exit status 1") }, ProducedRange{}, false},
		{"restarting", func(_ *testing.T, s *TranscodeSession) { s.restarting = &restartFlight{} }, ProducedRange{}, false},
		{"playlist starts at another segment", func(_ *testing.T, s *TranscodeSession) { s.opts.StartSegmentNumber = 1300 }, ProducedRange{}, false},
		{"retention deleted nothing yet", func(_ *testing.T, s *TranscodeSession) { s.opts.SegmentRetentionSeconds = 120 }, listed, true},
		// Retention keeps the startup segments, so the gap is in the middle.
		{"retention deleted a segment", func(t *testing.T, s *TranscodeSession) {
			s.opts.SegmentRetentionSeconds = 120
			remove(t, s, "seg_01193.m4s")
		}, ProducedRange{StartSeconds: 2383.5, EndSeconds: 2386, AvailableFromSeconds: 2385.5}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			session := realPlaylistSession(t, TranscodeOpts{TargetCodecVideo: "copy", SegmentDuration: 2, StartSegmentNumber: 1191,
				SeekSeconds: 2386.27, StreamOriginSeconds: 2383.5, CopySeekAnchorResolved: true}, playlist)
			writeManifestFixture(t, session.outputDir, playlist, "seg_01191.m4s", "seg_01192.m4s", "seg_01193.m4s", "seg_01194.m4s")
			tc.setup(t, session)
			if got, known := session.ProducedRange(); got != tc.want || known != tc.known {
				t.Errorf("ProducedRange() = %+v, %t; want %+v, %t", got, known, tc.want, tc.known)
			}
		})
	}
}
