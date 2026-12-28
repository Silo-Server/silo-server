package dialogue

import (
	"context"
	"log/slog"
	"time"

	"github.com/Silo-Server/silo-server/internal/models"
)

// FileStatus is what Transcript found one file's transcript to be.
type FileStatus string

const (
	// FileReady: the transcript is stored and matches the file's sources.
	FileReady FileStatus = "ready"
	// FilePreparing: a build is queued or running; ask again soon.
	FilePreparing FileStatus = "preparing"
	// FileFailed: the transcript could not be built or read; the server tries
	// again after its backoff.
	FileFailed FileStatus = "failed"
	// FileNoSubtitles: the file has no subtitles in the language that can be
	// read: none as text, and its pictures, if any, failed.
	FileNoSubtitles FileStatus = "no_subtitles"
)

// FileTranscript is one file's transcript read. Transcript is set only when
// Status is FileReady.
type FileTranscript struct {
	Status     FileStatus
	Transcript Transcript
}

// Readiness is where one file's transcript stands for a reader that queues
// nothing and only decides whether to wait for it.
type Readiness int

const (
	// TranscriptReady: the transcript is stored and matches the file's sources.
	TranscriptReady Readiness = iota
	// TranscriptPending: a build is queued or running, or none has been queued
	// yet; it can still arrive.
	TranscriptPending
	// TranscriptUnusable: no build can answer in time to matter: the file has no
	// text subtitles in the language, its build failed and waits out a backoff,
	// a newer server wrote the row, or its sources cannot be listed now.
	TranscriptUnusable
)

// TranscriptReadiness sorts one file's transcript by the rule Transcript
// decides by (classify), without queueing a build. row and found are
// the file's stored row, now is Status's clock, cur is the descriptor of the
// file's current sources and unanswered says they could not be listed. It
// folds classify's missing and preparing into pending, and its failed into
// unusable.
func TranscriptReadiness(row Row, found bool, now time.Time, file *models.MediaFile, cur Source, unanswered bool) Readiness {
	if unanswered || (cur.Chosen == nil && len(cur.Skipped) == 0) {
		return TranscriptUnusable
	}
	switch classify(row, found, now, IdentityOf(file), cur, PayloadVersion) {
	case stateReady:
		return TranscriptReady
	case stateFailed:
		return TranscriptUnusable
	default:
		return TranscriptPending
	}
}

// Transcript reads file's transcript in language, deciding by classify: a
// missing one is queued and reads FilePreparing, a full queue answers ErrBusy,
// and a file whose sources cannot be listed now reads FileFailed. The caller
// has already checked that the viewer may play file.
func (s *Service) Transcript(ctx context.Context, file *models.MediaFile, language string) (FileTranscript, error) {
	rows, now, err := s.store.Status(ctx, []int{file.ID}, language)
	if err != nil {
		return FileTranscript{}, err
	}
	row, found := rows[file.ID]
	stored := map[int]Source{}
	if found {
		stored[file.ID] = row.Source
	}
	current, unanswered, err := s.lister.Current(ctx, []*models.MediaFile{file}, language, stored)
	if err != nil {
		return FileTranscript{}, err
	}
	if unanswered[file.ID] {
		return FileTranscript{Status: FileFailed}, nil
	}
	cur := current[file.ID]
	if cur.Chosen == nil && len(cur.Skipped) == 0 {
		return FileTranscript{Status: FileNoSubtitles}, nil
	}

	switch classify(row, found, now, IdentityOf(file), cur, PayloadVersion) {
	case stateReady:
		return s.readFile(ctx, file, language, cur)
	case statePreparing:
		return FileTranscript{Status: FilePreparing}, nil
	case stateFailed:
		// Pictures that cannot be read are no subtitles in the language, so a
		// reader goes on to one the file has as text.
		if cur.Chosen == nil && startsWithPictures(cur) {
			return FileTranscript{Status: FileNoSubtitles}, nil
		}
		return FileTranscript{Status: FileFailed}, nil
	default:
		if err := s.queue.Enqueue(file, language, startsWithPictures(cur)); err != nil {
			return FileTranscript{}, err
		}
		return FileTranscript{Status: FilePreparing}, nil
	}
}

// startsWithPictures reports whether the first source a build of src reads is a
// picture track: the one chosen or, for a retry, which reads every skipped
// source again, the first of those. Text ranks before pictures, so a retry that
// starts with them has no text.
func startsWithPictures(src Source) bool {
	if src.Chosen != nil {
		return src.Chosen.Kind == KindPicture
	}
	return len(src.Skipped) > 0 && src.Skipped[0].Kind == KindPicture
}

// readFile decodes the stored transcript of file. A row rewritten since the
// status read is a build in flight and reads FilePreparing; one that does not
// decode reads FileFailed.
func (s *Service) readFile(ctx context.Context, file *models.MediaFile, language string, cur Source) (FileTranscript, error) {
	var payload []byte
	err := s.store.Payloads(ctx, []int{file.ID}, language, func(_ int, ident Identity, src Source, p []byte) error {
		if ident == IdentityOf(file) && src.Equal(cur) {
			payload = p
		}
		return nil
	})
	if err != nil {
		return FileTranscript{}, err
	}
	if payload == nil {
		return FileTranscript{Status: FilePreparing}, nil
	}
	t, err := Decode(payload)
	if err != nil {
		slog.WarnContext(ctx, "dialogue transcript unreadable", "component", "dialogue", "file_id", file.ID, "error", err)
		return FileTranscript{Status: FileFailed}, nil
	}
	return FileTranscript{Status: FileReady, Transcript: t}, nil
}
