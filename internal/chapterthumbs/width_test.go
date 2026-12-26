package chapterthumbs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/models"
)

type fakeBlobQueue struct {
	scheduled []string
	delay     time.Duration
}

func (q *fakeBlobQueue) Schedule(_ context.Context, prefixes []string, delay time.Duration) error {
	q.scheduled = append(q.scheduled, prefixes...)
	q.delay = delay
	return nil
}

// widthTestService serves file 42, whose chapter 0 was made at 300 px,
// chapter 1 at 320 px, and chapter 2 has no thumbnail, with the width
// setting at 320 px.
func widthTestService(t *testing.T, extract func() ([]byte, string, error)) (*Service, *testFileRepo, *fakeBlobQueue, *[]int) {
	t.Helper()
	repo := &testFileRepo{file: &models.MediaFile{
		ID: 42, MediaFolderID: 9, FilePath: "/media/movie.mkv",
		Chapters: []models.MediaChapter{
			{Index: 0, StartSeconds: 0, EndSeconds: 10, ThumbnailPath: "chapter-images/42/0/w300.webp", ThumbnailThumbhash: "old"},
			{Index: 1, StartSeconds: 10, EndSeconds: 20, ThumbnailPath: "chapter-images/42/1/w320.webp", ThumbnailThumbhash: "current"},
			{Index: 2, StartSeconds: 20, EndSeconds: 30},
		},
	}}
	queue := &fakeBlobQueue{}
	var uploaded []int
	service := &Service{
		fileRepo:   repo,
		folderRepo: &testFolderRepo{folder: &models.MediaFolder{ID: 9, Enabled: true, ChapterThumbnailsEnabled: true}},
		settings:   testSettingsReader{values: map[string]string{config.PreviewImageWidthSettingKey: "320"}},
		blobQueue:  queue,
		clock:      func() time.Time { return time.Unix(1_700_000_000, 0).UTC() },
		extractFrameFunc: func(context.Context, *models.MediaFile, float64, string) ([]byte, string, error) {
			return extract()
		},
		uploadChapterThumbnailFunc: func(_ context.Context, fileID, chapterIndex int, _ []byte) (string, string, error) {
			uploaded = append(uploaded, chapterIndex)
			return fmt.Sprintf("chapter-images/%d/%d/w320.webp", fileID, chapterIndex), "new", nil
		},
	}
	return service, repo, queue, &uploaded
}

func TestProcessRequestKeepsTheOldImageWhenItsReplacementFails(t *testing.T) {
	service, repo, queue, _ := widthTestService(t, func() ([]byte, string, error) {
		return nil, reasonChapterExtractFailed, errors.New("seek failed")
	})

	if _, err := service.processRequest(t.Context(), ChapterThumbnailRequest{FileID: 42}, false); err != nil {
		t.Fatal(err)
	}
	chapter := repo.file.Chapters[0]
	if chapter.ThumbnailPath != "chapter-images/42/0/w300.webp" || chapter.ThumbnailThumbhash != "old" {
		t.Fatalf("chapter 0 lost its image: %+v", chapter)
	}
	if chapter.ThumbnailRetryAfter == nil || chapter.ThumbnailLastError == "" {
		t.Fatalf("chapter 0 failure not recorded: %+v", chapter)
	}
	if len(queue.scheduled) != 0 {
		t.Fatalf("retired %v with no replacement", queue.scheduled)
	}
}

func TestChapterStartWithoutAFrameOrWithADecodeFailure(t *testing.T) {
	const noPackets = "ffmpeg sampling failed (exit): exit status 234: received no packets"
	for _, tc := range []struct {
		name, reason, message string
		wantRetry             bool
	}{
		{"remote no packets", reasonChapterExtractFailed, noPackets, false},
		{"timeout after a hardware miss", reasonCPUTimeout, "hardware extraction failed: " + noPackets + "; cpu fallback failed: timeout", true},
		{"other CPU failure after a hardware miss", reasonChapterExtractFailed, "hardware extraction failed: " + noPackets + "; cpu fallback failed: read error", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, repo, _, _ := widthTestService(t, nil)
			repo.file.Chapters = repo.file.Chapters[2:]
			s.extractFrameFunc = func(_ context.Context, _ *models.MediaFile, seek float64, _ string) ([]byte, string, error) {
				if seek > 20 {
					return nil, reasonChapterExtractFailed, &remoteStatusError{message: "ffmpeg sampling failed (empty)"}
				}
				return nil, tc.reason, &remoteStatusError{message: tc.message}
			}
			if _, err := s.processRequest(t.Context(), ChapterThumbnailRequest{FileID: 42}, false); err != nil {
				t.Fatal(err)
			}
			ch := repo.file.Chapters[0]
			if (ch.ThumbnailRetryAfter != nil) != tc.wantRetry || isChapterEligible(ch, s.now().Add(48*time.Hour), 320) != tc.wantRetry {
				t.Fatalf("want retry %v, got %+v", tc.wantRetry, ch)
			}
		})
	}
}
