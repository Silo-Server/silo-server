package chapterthumbs

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/mediasample"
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

// The video's last frame is at 9.958 s, its sound runs to 20 s, and chapter 2
// has already waited a day (#5317).
func TestChapterNearTheEndOfTheVideo(t *testing.T) {
	const day = 24 * time.Hour
	noFrame := (&mediasample.Error{Reason: mediasample.ReasonEmpty}).Error()
	for _, tc := range []struct {
		name      string
		start     float64
		startErr  string // the failure at the chapter's start, if not a missing frame
		lastError string
		wantWait  time.Duration
	}{
		{name: "starts on the last frame, rounded up", start: 9.9585},
		{name: "starts after the last frame", start: 15, lastError: reasonChapterNoFrame, wantWait: 30 * day},
		{name: "no frame for the first time", start: 15, lastError: reasonChapterExtractFailed, wantWait: day},
		{name: "software could not read the start", start: 9.5, lastError: reasonChapterNoFrame, wantWait: day,
			startErr: "hardware extraction failed: " + noFrame + cpuFallbackFailed + "read error"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service, repo, _, uploaded := widthTestService(t, nil)
			failed := service.now().Add(-day)
			retry := service.now()
			repo.file.Chapters = []models.MediaChapter{{
				Index: 2, StartSeconds: tc.start, EndSeconds: 20,
				ThumbnailFailedAt: &failed, ThumbnailRetryAfter: &retry, ThumbnailLastError: tc.lastError,
			}}
			service.extractFrameFunc = func(_ context.Context, _ *models.MediaFile, seek float64, _ string) ([]byte, string, error) {
				switch {
				case seek > 9.958:
					return nil, reasonChapterExtractFailed, errors.New(noFrame)
				case tc.startErr != "":
					return nil, reasonChapterExtractFailed, errors.New(tc.startErr)
				}
				return []byte("frame"), "", nil
			}
			if _, err := service.processRequest(t.Context(), ChapterThumbnailRequest{FileID: 42}, false); err != nil {
				t.Fatal(err)
			}
			chapter := repo.file.Chapters[0]
			if tc.wantWait == 0 {
				if len(*uploaded) != 1 || chapter.ThumbnailPath == "" || chapter.ThumbnailRetryAfter != nil {
					t.Fatalf("no thumbnail: %+v", chapter)
				}
				return
			}
			if chapter.ThumbnailRetryAfter == nil || chapter.ThumbnailRetryAfter.Sub(service.now()) != tc.wantWait {
				t.Fatalf("want a %v wait, got %+v", tc.wantWait, chapter)
			}
		})
	}
}
