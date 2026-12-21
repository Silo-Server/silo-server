package downloads

import (
	"testing"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// TestResolveDownloadsAnEbookAsItIs pins #5917: a phone sends its video
// capabilities with every download, and an EPUB's container is never among
// them, so the resolver must not send the book to a video transcode.
func TestResolveDownloadsAnEbookAsItIs(t *testing.T) {
	user := &PolicyUser{ID: 9, Policy: access.EffectiveUserPolicy{DownloadAllowed: true, DownloadTranscodeAllowed: true}}
	cfg := config.DownloadConfig{Enabled: true, TranscodeEnabled: true}
	book := &models.MediaFile{ID: 5, ContentID: "book", FilePath: "/media/books/novel.epub", Container: "epub", BaseType: "ebook"}
	phone := playback.ClientCapabilities{
		CodecsVideo:   []string{"h264", "hevc"},
		CodecsAudio:   []string{"aac", "opus"},
		Containers:    []string{"mp4", "mkv"},
		MaxResolution: "1080p",
	}
	for _, quality := range []string{QualityOriginal, Quality5Mbps} {
		decision, err := (DownloadQualityResolver{}).Resolve(t.Context(), quality, user, cfg, book, phone, true, "device-9")
		if err != nil {
			t.Fatalf("Resolve(%s) error: %v", quality, err)
		}
		if decision.RequiresArtifact || decision.DeliveryFormat != FormatOriginal || decision.EffectiveQuality != QualityOriginal {
			t.Fatalf("Resolve(%s) = %+v, want the book downloaded as it is", quality, decision)
		}
	}
}
