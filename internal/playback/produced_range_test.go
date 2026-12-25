package playback

import "testing"

// A seeked copy's playlist lists source time from the keyframe it starts on,
// and one FFmpeg wrote before a restart says nothing about the current run.
func TestProducedRange(t *testing.T) {
	const playlist = "#EXTM3U\n#EXT-X-MEDIA-SEQUENCE:1191\n#EXTINF:2.5,\nseg_01191.m4s\n#EXTINF:4,\nseg_01192.m4s\n"
	opts := TranscodeOpts{TargetCodecVideo: "copy", SegmentDuration: 2, StartSegmentNumber: 1191, SeekSeconds: 2386.27, StreamOriginSeconds: 2383.5, CopySeekAnchorResolved: true}
	if got, ok := realPlaylistSession(t, opts, playlist).ProducedRange(); !ok || got != (ProducedRange{StartSeconds: 2383.5, EndSeconds: 2390}) {
		t.Errorf("seeked copy = %+v, %t; want 2383.5 to 2390", got, ok)
	}
	opts.StartSegmentNumber = 1300
	if got, ok := realPlaylistSession(t, opts, playlist).ProducedRange(); ok {
		t.Errorf("playlist of an earlier run = %+v, want unknown", got)
	}
}
