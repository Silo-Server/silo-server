package dialogue

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// fileStore answers one file's row and delivers its payload when complete.
type fileStore struct {
	row     *Row
	payload []byte
}

func (s *fileStore) Status(_ context.Context, ids []int, _ string) (map[int]Row, time.Time, error) {
	rows := map[int]Row{}
	if s.row != nil {
		rows[ids[0]] = *s.row
	}
	return rows, time.Now(), nil
}

func (s *fileStore) Payloads(_ context.Context, ids []int, _ string, each func(int, Identity, Source, []byte) error) error {
	if s.row == nil || s.row.State != StateComplete {
		return nil
	}
	return each(ids[0], s.row.Identity, s.row.Source, s.payload)
}

// fileQueue records the files a read queued and refuses them with err.
type fileQueue struct {
	files    []int
	pictures bool // of the last file
	err      error
}

func (q *fileQueue) Enqueue(file *models.MediaFile, _ string, pictures bool) error {
	q.files = append(q.files, file.ID)
	q.pictures = pictures
	return q.err
}

// TestTranscriptReadsOneFile pins what a one-file read answers
// and queues: a stored transcript is read, a missing one is queued, a failed
// one in its backoff is left alone, a full queue is refused, and a file with
// no subtitles is neither read nor queued.
func TestTranscriptReadsOneFile(t *testing.T) {
	payload, err := Encode(Transcript{Cues: []Cue{{Start: time.Second, End: 2 * time.Second, Text: "Hello there"}}})
	if err != nil {
		t.Fatal(err)
	}
	soon := time.Now().Add(time.Hour)
	for _, tc := range []struct {
		name       string
		subtitles  bool
		row        func(w *world) *Row
		queueErr   error
		want       FileStatus
		wantErr    error
		wantQueued bool
	}{
		{
			name: "a stored transcript is read", subtitles: true, want: FileReady,
			row: func(w *world) *Row {
				return &Row{State: StateComplete, Version: PayloadVersion, Identity: IdentityOf(w.file), Source: w.stored()}
			},
		},
		{name: "a missing transcript is queued", subtitles: true, want: FilePreparing, wantQueued: true},
		{
			name: "a failed build in its backoff is left alone", subtitles: true, want: FileFailed,
			row: func(w *world) *Row {
				return &Row{State: StateFailed, Version: PayloadVersion, Identity: IdentityOf(w.file), Source: w.stored(), RetryAfter: &soon}
			},
		},
		{name: "a full queue is refused", subtitles: true, queueErr: ErrBusy, wantErr: ErrBusy, wantQueued: true},
		{name: "a file with no subtitles is not queued", want: FileNoSubtitles},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := newWorld(t)
			if tc.subtitles {
				w.addEmbedded(0)
			}
			store := &fileStore{payload: payload}
			if tc.row != nil {
				store.row = tc.row(w)
			}
			queue := &fileQueue{err: tc.queueErr}
			svc := NewService(store, w.lister(), queue)

			got, err := svc.Transcript(t.Context(), w.file, describeLanguage)
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("error = %v, want %v", err, tc.wantErr)
			}
			if err == nil && got.Status != tc.want {
				t.Fatalf("status = %q, want %q", got.Status, tc.want)
			}
			if tc.want == FileReady && (len(got.Transcript.Cues) != 1 || got.Transcript.Cues[0].Text != "Hello there") {
				t.Fatalf("cues = %+v, want the one stored cue", got.Transcript.Cues)
			}
			var wantQueued []int
			if tc.wantQueued {
				wantQueued = []int{w.file.ID}
			}
			if !slices.Equal(queue.files, wantQueued) {
				t.Fatalf("queued files = %v, want %v", queue.files, wantQueued)
			}
		})
	}
}
