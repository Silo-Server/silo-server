package subtitles

import (
	"bytes"
	"testing"
)

func TestDeliveryBytesUnsupportedFormatServesStoredBytes(t *testing.T) {
	data := []byte("{1}{2}microdvd")
	got, err := DeliveryBytes(&DownloadedSubtitle{ID: 8, Format: FormatSUB, Timing: Timing{OffsetMS: 100}}, data)
	if err != nil || !bytes.Equal(got, data) {
		t.Fatalf("unsupported format: %q %v", got, err)
	}
}

func TestDeliveryBytesPreservesLegacySRTEncoding(t *testing.T) {
	// The positioning fields put this sample over the Windows-1252 threshold
	// only when the encoding probe keeps its original empty-line boundaries.
	data := []byte("1\n00:00:01,000 --> 00:00:02,000\nCaf\xe9\n \n" +
		"2\n00:00:03,000 --> 00:00:04,000 X1:1 X2:2 Y1:1 Y2:2\na\n")
	got, err := DeliveryBytes(&DownloadedSubtitle{Format: FormatSRT, Language: "fr"}, data)
	want := bytes.Replace(data, []byte{0xe9}, []byte("é"), 1)
	if err != nil || !bytes.Equal(got, want) {
		t.Fatalf("delivered subtitle: %q %v", got, err)
	}
}
