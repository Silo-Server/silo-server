package transcodenode

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/Silo-Server/silo-server/internal/nodepool"
	"github.com/Silo-Server/silo-server/internal/nodesource"
	"github.com/Silo-Server/silo-server/internal/playback"
)

// An audiobook HLS session (Audiobookshelf-compatible transcoded playback)
// plays a book's files as one timeline (playback.TranscodeOpts.AudiobookFiles).
// The core grants each file on its own, at a start in audiobook_files and at a
// rebuild in the resolution's audiobook_source_grants, so the node opens one
// source per file, with local or core access alike, and runs FFmpeg on the
// approved inputs only. The session holds the files as one source
// (audiobookSource): a file the core withdraws ends the session, as a
// withdrawn source ends any other.

// AudiobookStartFile is one file of an audiobook HLS start, in timeline order.
type AudiobookStartFile struct {
	MediaFileID int `json:"media_file_id"`
	// SourceGrant is the core's grant for the file, naming this node.
	SourceGrant string `json:"source_grant"`
	// DurationSeconds is the file's length on the book's timeline: FFmpeg
	// cuts the file, or pads it with silence, to exactly this length.
	DurationSeconds float64 `json:"duration_seconds"`
}

// ErrAudiobookAttestationMismatch reports a node that did not confirm it runs
// a requested audiobook stream: one that predates audiobook_files ignores the
// field and transcodes only source_grant's file.
var ErrAudiobookAttestationMismatch = errors.New("transcode node did not confirm the audiobook files")

// ValidateAudiobookAttestation rejects a start whose node did not run every
// requested audiobook file. Other starts are unaffected.
func ValidateAudiobookAttestation(req TranscodeStartRequest, response TranscodeStartResponse) error {
	if len(req.AudiobookFiles) > 0 && response.AudiobookFiles != len(req.AudiobookFiles) {
		return fmt.Errorf("%w: requested %d, confirmed %d", ErrAudiobookAttestationMismatch, len(req.AudiobookFiles), response.AudiobookFiles)
	}
	return nil
}

// audiobookOpenConcurrency bounds the grant exchanges of one audiobook's
// files, so a book of many files opens quickly without a burst that spends
// the node's viewer-path budget at the core.
const audiobookOpenConcurrency = 8

// openAudiobookSource opens one source per grant, in order, and holds them as
// one. A failure closes what it opened. Transient HTTP 429 answers from the
// core during large multi-file openings are retried with bounded backoff
// honoring Retry-After.
func (s *Server) openAudiobookSource(ctx context.Context, grants []string) (*audiobookSource, error) {
	files := make([]nodesource.Source, len(grants))
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(audiobookOpenConcurrency)
	for i, grant := range grants {
		group.Go(func() error {
			source, err := s.openAudiobookPart(groupCtx, grant)
			if err != nil {
				return err
			}
			files[i] = source
			return nil
		})
	}
	if err := group.Wait(); err != nil {
		for _, source := range files {
			if source != nil {
				_ = source.Close()
			}
		}
		return nil, err
	}
	return newAudiobookSource(files), nil
}

func (s *Server) openAudiobookPart(ctx context.Context, grant string) (nodesource.Source, error) {
	const (
		maxThrottleRetries = 5
		maxRetryWait       = 5 * time.Second
	)
	delay := 150 * time.Millisecond
	for attempt := 0; ; attempt++ {
		source, err := s.openSource(ctx, grant)
		if err == nil {
			return source, nil
		}
		statusErr, ok := errors.AsType[*nodesource.StatusError](err)
		if !ok || statusErr.Status != http.StatusTooManyRequests || attempt >= maxThrottleRetries {
			return nil, err
		}
		wait := delay
		if statusErr.RetryAfter > 0 {
			wait = min(statusErr.RetryAfter, maxRetryWait)
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
		delay = min(delay*2, maxRetryWait)
	}
}

// openStartSource opens a start's input: every file of an audiobook start, or
// its one source_grant.
func (s *Server) openStartSource(ctx context.Context, req TranscodeStartRequest) (nodesource.Source, error) {
	if len(req.AudiobookFiles) == 0 {
		return s.openSource(ctx, req.SourceGrant)
	}
	grants := make([]string, len(req.AudiobookFiles))
	for i, f := range req.AudiobookFiles {
		if f.SourceGrant == "" {
			return nil, nodesource.ErrNoGrant
		}
		grants[i] = f.SourceGrant
	}
	return s.openAudiobookSource(ctx, grants)
}

// openResolvedSource opens a rebuild's input: every file of an audiobook
// recipe, one grant each, or the resolution's one source_grant.
func (s *Server) openResolvedSource(ctx context.Context, card playback.RecipeCard, grant string, audiobookGrants []string) (nodesource.Source, error) {
	if !card.IsAudiobookHLSRecipe() {
		return s.openSource(ctx, grant)
	}
	if len(audiobookGrants) != len(card.AudiobookFiles) {
		return nil, nodesource.ErrNoGrant
	}
	return s.openAudiobookSource(ctx, audiobookGrants)
}

// runAudiobook points opts' audiobook files at the inputs source approved
// and runs it in software: an audio-only encode has no use for the node's
// hardware, and a hardware backend would hold a GPU slot for nothing. opts
// without audiobook files is left as it is.
func runAudiobook(opts *playback.TranscodeOpts, source nodesource.Source) error {
	if len(opts.AudiobookFiles) == 0 {
		return nil
	}
	book, ok := source.(*audiobookSource)
	if !ok || len(book.files) != len(opts.AudiobookFiles) {
		return fmt.Errorf("%w: the audiobook's files and its sources differ", nodesource.ErrNoGrant)
	}
	files := make([]playback.AudiobookFile, len(opts.AudiobookFiles))
	for i, f := range opts.AudiobookFiles {
		f.Path = book.files[i].Input()
		files[i] = f
	}
	opts.AudiobookFiles = files
	opts.InputPath = book.Input()
	opts.HWAccel, opts.HWDevice = playback.HWAccelNone, ""
	return nil
}

// startAudiobookFiles is the timeline of an audiobook start: its files'
// durations, with the inputs runAudiobook fills in.
func startAudiobookFiles(req TranscodeStartRequest) []playback.AudiobookFile {
	if len(req.AudiobookFiles) == 0 {
		return nil
	}
	files := make([]playback.AudiobookFile, len(req.AudiobookFiles))
	for i, f := range req.AudiobookFiles {
		files[i] = playback.AudiobookFile{MediaFileID: f.MediaFileID, Duration: f.DurationSeconds}
	}
	return files
}

// startJobKind is the kind of job a start runs. An audiobook encodes only
// audio, whatever its (empty) video target says.
func startJobKind(req TranscodeStartRequest) nodepool.JobKind {
	if len(req.AudiobookFiles) > 0 {
		return nodepool.JobKindAudioTranscode
	}
	return nodepool.CodecJobKind(req.TargetCodecVideo, req.TargetCodecAudio)
}

// audiobookSource is the sources of an audiobook's files as one
// nodesource.Source: its context ends, with that file's error, when any
// file's source ends, and closing it closes them all. Input, Identity, Size
// and the times are the first file's, which only logs and caches read for an
// audiobook.
type audiobookSource struct {
	files  []nodesource.Source
	ctx    context.Context //nolint:containedctx // the source's own lifetime, which Context exposes
	cancel context.CancelCauseFunc
	stops  []func() bool
	once   sync.Once
}

func newAudiobookSource(files []nodesource.Source) *audiobookSource {
	ctx, cancel := context.WithCancelCause(context.Background())
	book := &audiobookSource{files: files, ctx: ctx, cancel: cancel}
	for _, f := range files {
		book.stops = append(book.stops, context.AfterFunc(f.Context(), func() { cancel(f.Err()) }))
	}
	return book
}

func (b *audiobookSource) Input() string            { return b.files[0].Input() }
func (b *audiobookSource) Identity() string         { return b.files[0].Identity() }
func (b *audiobookSource) Size() int64              { return b.files[0].Size() }
func (b *audiobookSource) ModTime() time.Time       { return b.files[0].ModTime() }
func (b *audiobookSource) InputModTime() time.Time  { return b.files[0].InputModTime() }
func (b *audiobookSource) Context() context.Context { return b.ctx }

func (b *audiobookSource) Err() error {
	if b.ctx.Err() == nil {
		return nil
	}
	return context.Cause(b.ctx)
}

// Close ends the source as ErrClosed, so a watcher reads it as the session's
// own teardown, then closes every file's source.
func (b *audiobookSource) Close() error {
	var err error
	b.once.Do(func() {
		for _, stop := range b.stops {
			stop()
		}
		b.cancel(nodesource.ErrClosed)
		for _, f := range b.files {
			err = errors.Join(err, f.Close())
		}
	})
	return err
}
