package scanner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Silo-Server/silo-server/internal/models"
)

// FFmpeg derives a Matroska file's bit_rate from its size and duration, so
// attached fonts would count as stream data. The expectations are the rates
// FFmpeg reports for the same 154.39 s synthetic encode muxed without fonts.
func TestConvertProbeDataExcludesAttachmentsFromBitrate(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		json string
		want int
	}{
		{
			name: "fonts attached",
			json: `{"format":{"duration":"154.390000","size":"168102906","bit_rate":"8710559"},"streams":[
				{"index":0,"codec_type":"video","codec_name":"h264","avg_frame_rate":"24/1"},
				{"index":1,"codec_type":"audio","codec_name":"flac"},
				{"index":2,"codec_type":"attachment","codec_name":"ttf","extradata_size":44997364},
				{"index":3,"codec_type":"attachment","codec_name":"ttf","extradata_size":44997364}]}`,
			want: 4047,
		},
		{
			name: "no attachments",
			json: `{"format":{"duration":"154.390000","size":"78102183","bit_rate":"4047007"},"streams":[
				{"index":0,"codec_type":"video","codec_name":"h264","avg_frame_rate":"24/1"},
				{"index":1,"codec_type":"audio","codec_name":"flac"}]}`,
			want: 4047,
		},
		{
			name: "no format bitrate",
			json: `{"format":{"duration":"154.390000","size":"168102906"},"streams":[
				{"index":0,"codec_type":"video","codec_name":"h264","avg_frame_rate":"24/1"},
				{"index":1,"codec_type":"attachment","codec_name":"ttf","extradata_size":89994728}]}`,
			want: 0,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			var raw ffprobeOutput
			if err := json.Unmarshal([]byte(tt.json), &raw); err != nil {
				t.Fatal(err)
			}
			if got := convertProbeData(&raw).Bitrate; got != tt.want {
				t.Fatalf("Bitrate = %d kbps, want %d", got, tt.want)
			}
		})
	}
}

// Matroska states no video bitrate, so it comes from mkvmerge's statistics
// tag. A re-encode can keep the old tag, which then exceeds the whole file. A
// rate the stream states itself is kept: video shorter than its audio averages
// more than the file does.
func TestConvertProbeDataReadsMatroskaVideoBitrate(t *testing.T) {
	t.Parallel()

	for name, tt := range map[string]struct {
		stream string
		file   string
		want   int
	}{
		"statistics tag":    {stream: `"tags":{"BPS":"78000000"}`, file: "176000000", want: 78_000},
		"stale tag":         {stream: `"tags":{"BPS":"178000000"}`, file: "176000000", want: 0},
		"unknown file rate": {stream: `"tags":{"BPS":"78000000"}`, file: "N/A", want: 0},
		"stated rate":       {stream: `"bit_rate":"8000000"`, file: "2128000", want: 8_000},
	} {
		var raw ffprobeOutput
		if err := json.Unmarshal([]byte(`{"format":{"duration":"7200.0","bit_rate":"`+tt.file+`"},"streams":[
			{"index":0,"codec_type":"video","codec_name":"hevc",`+tt.stream+`}]}`), &raw); err != nil {
			t.Fatal(err)
		}
		track := convertProbeData(&raw).VideoTracks[0]
		if track.Bitrate != tt.want || !track.BitrateRead {
			t.Errorf("%s: bitrate = %d (read %v), want %d", name, track.Bitrate, track.BitrateRead, tt.want)
		}
	}
}

// FFprobe reports subtitle flags under disposition; Matroska never writes the
// hearing-impaired flag as a stream tag.
func TestConvertProbeDataReadsSubtitleDispositions(t *testing.T) {
	t.Parallel()

	const probe = `{"format":{"duration":"10.0"},"streams":[
		{"index":0,"codec_type":"video","codec_name":"h264"},
		{"index":2,"codec_type":"subtitle","codec_name":"subrip","disposition":{"default":0,"forced":0,"hearing_impaired":1},"tags":{"language":"eng"}},
		{"index":3,"codec_type":"subtitle","codec_name":"subrip","disposition":{"default":1,"forced":1,"hearing_impaired":0},"tags":{"language":"eng"}}]}`
	var raw ffprobeOutput
	if err := json.Unmarshal([]byte(probe), &raw); err != nil {
		t.Fatal(err)
	}

	tracks := convertProbeData(&raw).SubtitleTracks
	if len(tracks) != 2 {
		t.Fatalf("got %d subtitle tracks, want 2", len(tracks))
	}
	want := []struct{ hearingImpaired, forced, isDefault bool }{
		{hearingImpaired: true},
		{forced: true, isDefault: true},
	}
	for i, w := range want {
		got := tracks[i]
		if got.HearingImpaired != w.hearingImpaired || got.Forced != w.forced || got.Default != w.isDefault {
			t.Errorf("track %d: hearing_impaired=%v forced=%v default=%v, want %v %v %v",
				got.Index, got.HearingImpaired, got.Forced, got.Default, w.hearingImpaired, w.forced, w.isDefault)
		}
	}
}

// An audiobook container carrying an unflagged video stream (such as a chapter
// image track lacking disposition.attached_pic=1) must still populate
// AudioDetails and PreciseDuration so audiobookFolderUnchanged stays true on
// subsequent scans instead of re-probing indefinitely.
func TestProbeAudiobookWithUnflaggedVideoTrackRecordsAudioDetails(t *testing.T) {
	t.Parallel()

	const probeJSON = `{"format":{"duration":"123.45","bit_rate":"128000","format_name":"mov,mp4,m4a,3gp,3g2,mj2"},"streams":[
		{"index":0,"codec_type":"audio","codec_name":"aac","channels":2,"bit_rate":"128000","time_base":"1/44100"},
		{"index":1,"codec_type":"video","codec_name":"mjpeg","disposition":{"attached_pic":0}}]}`
	ffprobe := writeFakeFFprobeJSON(t, probeJSON)
	dir := t.TempDir()
	path := filepath.Join(dir, "book.m4b")
	if err := os.WriteFile(path, []byte("stub"), 0o600); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	book := &parsedAudiobook{}
	parts, err := probeAudiobookParts(t.Context(), ffprobe, dir, []string{path}, book)
	if err != nil {
		t.Fatalf("probeAudiobookParts: %v", err)
	}
	if len(parts) != 1 {
		t.Fatalf("got %d parts, want 1", len(parts))
	}
	got := parts[0].file
	if got.AudioDetails == nil || got.AudioDetails.Version < models.AudioFileDetailsVersion {
		t.Fatalf("AudioDetails = %+v, want version >= %d", got.AudioDetails, models.AudioFileDetailsVersion)
	}
	if got.PreciseDuration != 123.45 {
		t.Fatalf("PreciseDuration = %v, want 123.45", got.PreciseDuration)
	}
	probed, err := ProbeAudioFile(t.Context(), ffprobe, path)
	if err != nil {
		t.Fatalf("ProbeAudioFile: %v", err)
	}
	mf := &models.MediaFile{
		BaseType:       "audiobook",
		FilePath:       path,
		FileSize:       info.Size(),
		FileModifiedAt: &got.ModifiedAt,
	}
	applyProbeData(mf, probed, "local")
	if mf.HasLegacyAttachedPictureVideo() {
		t.Fatalf("HasLegacyAttachedPictureVideo() = true (codec_video=%q, video_tracks=%d), want false", mf.CodecVideo, len(mf.VideoTracks))
	}
	if got.AudioDetails.EmbeddedCoverArt != "mjpeg" {
		t.Fatalf("AudioDetails.EmbeddedCoverArt = %q, want mjpeg", got.AudioDetails.EmbeddedCoverArt)
	}
	if !audiobookFolderUnchanged([]*models.MediaFile{mf}, []audiobookDiskFile{{Path: path, Size: info.Size(), ModTime: got.ModifiedAt}}) {
		t.Fatal("audiobookFolderUnchanged = false, want true so the file is not re-probed on every scan")
	}
}

func writeFakeFFprobeJSON(t *testing.T, payload string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "ffprobe")
	script := "#!/bin/sh\ncat <<'EOF'\n" + payload + "\nEOF\n"
	if err := os.WriteFile(p, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	return p
}
