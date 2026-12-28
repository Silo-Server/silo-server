package subtitles

import (
	"context"
	"errors"
	"testing"
	"unicode/utf16"
)

func utf16LEWithBOM(s string) []byte {
	out := []byte{0xFF, 0xFE}
	for _, u := range utf16.Encode([]rune(s)) {
		out = append(out, byte(u), byte(u>>8))
	}
	return out
}

func TestValidateSubtitleContentRejectsUnreadableFiles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		format SubtitleFormat
		data   []byte
	}{
		{"prose renamed to srt", FormatSRT, []byte("Notes for the movie night.\nBring snacks.\n")},
		{"pdf renamed to srt", FormatSRT, []byte("%PDF-1.4\n1 0 obj << /Type /Catalog >> endobj\n")},
		{"binary", FormatSRT, []byte{0x00, 0x9f, 0x13, 0xff, 0x2d, 0x2d, 0x3e, 0x01}},
		{"vtt header without cues", FormatVTT, []byte("WEBVTT\n\nnot a cue line\n")},
		{"srt timing without text", FormatSRT, []byte("1\n00:00:01,000 --> 00:00:02,000\n\n")},
		{"ass without events", FormatASS, []byte("[Script Info]\nTitle: x\n")},
		{"sub prose", FormatSUB, []byte("just some words\n")},
		{"microdvd frame rate only", FormatSUB, []byte("{1}{1}25.000\n")},
		{"microdvd frame rate only with CRLF", FormatSUB, []byte("{1}{1}25.000\r\n")},
		{"microdvd frame rate after blank lines", FormatSUB, []byte("\n\n\n{1}{1}25.000\n")},
		{"microdvd zero-frame rate only", FormatSUB, []byte("{0}{0}23.976\n")},
		{"microdvd frames without text", FormatSUB, []byte("{25}{50}\nNotes\n")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := ValidateSubtitleContent(tc.format, tc.data); !errors.Is(err, ErrUnreadableSubtitle) {
				t.Fatalf("ValidateSubtitleContent = %v, want ErrUnreadableSubtitle", err)
			}
		})
	}
}

func TestManagerUploadStoresUTF16AsUTF8(t *testing.T) {
	blobs := newMockBlobStore()
	manager := NewManager(newMockSubtitleRepo(), blobs)
	want := "WEBVTT\n\n00:01.000 --> 00:02.000\nHéllo\n"
	if _, err := manager.Upload(context.Background(), UploadRequest{
		MediaFileID: 1,
		Language:    "en",
		Filename:    "movie.vtt",
		Data:        utf16LEWithBOM(want),
	}); err != nil {
		t.Fatalf("Upload: %v", err)
	}
	if len(blobs.keys) != 1 {
		t.Fatalf("stored %d blobs, want 1", len(blobs.keys))
	}
	for _, got := range blobs.keys {
		if string(got) != want {
			t.Fatalf("stored %q, want %q", got, want)
		}
	}
}
