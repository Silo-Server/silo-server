package dialogue

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"sync"
	"time"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/embeddedsub"
	"github.com/Silo-Server/silo-server/internal/fspath"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/playback"
	"github.com/Silo-Server/silo-server/internal/subtitles"
)

const (
	// sidecarMaxBytes bounds a sidecar read: keptsub's kept-text cap. A
	// larger file is a failed source.
	sidecarMaxBytes = 16 << 20
	// queueSize is how many keys each lane of a node's queue holds; the rest
	// are refused.
	queueSize = 512
	// queueWorkers is how many builds of text a node runs at once, and
	// pictureWorkers how many of pictures. A picture build takes up to a
	// minute or more where text takes seconds, and one uses every Tesseract
	// process the node runs.
	queueWorkers, pictureWorkers = 2, 1
	// pictureEvery is the most time per subtitle, averaged over the file, a
	// picture track may have. Dialogue has several a minute; a track of signs
	// and titles alone can have one.
	pictureEvery = 45 * time.Second
	// failureWriteTimeout bounds recording a failure after the build's own
	// context has ended.
	failureWriteTimeout = 10 * time.Second
)

var (
	// ErrBusy means the node's build queue is full.
	ErrBusy = errors.New("dialogue: build queue is full")
	// ErrNoSource means a file has no subtitle source in the language, so
	// there is nothing to build.
	ErrNoSource = errors.New("dialogue: file has no subtitle source in the language")
	// errSidecarTooLarge is a sidecar over sidecarMaxBytes.
	errSidecarTooLarge = errors.New("sidecar subtitle is over the size limit")
	// errNoDownloads is a downloaded source on a server that has no reader
	// for it, a failed source like any other.
	errNoDownloads = errors.New("no downloaded-subtitle reader is configured")
	// errNoPictures is a picture source on a server that has no reader for it.
	errNoPictures = errors.New("no picture-subtitle reader is configured")
	// errFewPictures is a picture track too sparse to be the dialogue, such as
	// one that only translates signs.
	errFewPictures = errors.New("picture subtitles are too few to be the dialogue")
	// errNoCues is a source whose cues are all empty once cleaned.
	errNoCues = errors.New("subtitle has no dialogue cues")
)

// Queue accepts a file and language whose transcript should be built. pictures
// says the source to read first is a picture track.
type Queue interface {
	Enqueue(file *models.MediaFile, language string, pictures bool) error
}

// BuildStore is the part of Store a build writes through.
type BuildStore interface {
	Status(ctx context.Context, fileIDs []int, language string) (map[int]Row, time.Time, error)
	Claim(ctx context.Context, key Key, node string, ident Identity, src Source, seen time.Time) (bool, error)
	Complete(ctx context.Context, key Key, node string, ident Identity, src Source, payload []byte, cueCount int) (bool, error)
	RecordFailure(ctx context.Context, key Key, node string, ident Identity, src Source, cause error) error
}

// KeptTexts finds an embedded track the playback side already kept.
// *keptsub.Store implements it.
type KeptTexts interface {
	KeptText(ctx context.Context, path string, ref playback.EmbeddedSubtitleRef) (*playback.SubtitlePacketInput, bool, error)
}

// IndexTexts reads an embedded text track through the source's index.
// *keptsub.IndexReader implements it.
type IndexTexts interface {
	ReadText(ctx context.Context, path string, ref playback.EmbeddedSubtitleRef) (*playback.SubtitlePacketInput, error)
}

// PictureTracks reads an embedded PGS track through the source's index.
// *keptsub.IndexReader implements it.
type PictureTracks interface {
	ReadPictures(ctx context.Context, path string, ref playback.EmbeddedSubtitleRef) (*playback.SubtitlePacketInput, error)
}

// PictureText reads the text of PGS packets. *pgstext.Reader implements it.
type PictureText interface {
	ReadCues(ctx context.Context, packets []embeddedsub.Packet, language string) ([]subtitles.SubtitleCue, error)
}

// Deliveries reads a downloaded subtitle as a client receives it.
// *subtitles.Manager implements it.
type Deliveries interface {
	GetDeliveryContent(ctx context.Context, sub *subtitles.DownloadedSubtitle) ([]byte, error)
}

// BuilderConfig holds what a Builder reads and writes through.
type BuilderConfig struct {
	// Node names this server in the build lease.
	Node   string
	Store  BuildStore
	Lister *Lister
	// Kept is optional: a server with no kept-track store has none.
	Kept      KeptTexts
	Index     IndexTexts
	Downloads Deliveries
	// Pictures and PictureText read picture tracks; both are nil on a server
	// that reads none.
	Pictures    PictureTracks
	PictureText PictureText
	FFmpegPath  func() string
}

// Builder builds transcripts. It never writes to a subtitle row, a kept track
// or the media.
type Builder struct {
	cfg BuilderConfig
}

// NewBuilder returns a Builder over cfg.
func NewBuilder(cfg BuilderConfig) *Builder { return &Builder{cfg: cfg} }

func (b *Builder) ffmpeg() string {
	if b.cfg.FFmpegPath != nil {
		if p := b.cfg.FFmpegPath(); p != "" {
			return p
		}
	}
	return "ffmpeg"
}

// Ensure builds the transcript of file in language when it is missing: it
// lists the sources, captures the descriptor before reading, claims the build
// and reads the first source that answers, falling to the next in the same
// language when one fails. It returns nil when another node holds the build,
// when the row changed after it was read and when the row is current,
// ErrNoSource when the file has no source, and an error only for a fault of its
// own (the store, the context); a source that cannot be read is recorded as a
// failure with its backoff.
func (b *Builder) Ensure(ctx context.Context, file *models.MediaFile, language string) error {
	began := time.Now()
	key := Key{MediaFileID: file.ID, Language: language}
	ident := IdentityOf(file)
	// The lease holder is one build, not the node: two builds of a key on one
	// node (a queue worker and a direct caller) cannot complete or fail each
	// other's row.
	holder := b.cfg.Node + "/" + uuid.NewString()

	rows, _, err := b.cfg.Store.Status(ctx, []int{file.ID}, language)
	if err != nil {
		return err
	}
	stored := rows[file.ID]
	lists, err := b.cfg.Lister.Candidates(ctx, []*models.MediaFile{file}, language, map[int]Source{file.ID: stored.Source})
	if err != nil {
		return err
	}
	candidates := lists[file.ID]
	refs := refsOf(candidates)
	if len(candidates) == 0 {
		return ErrNoSource
	}

	// A source that failed before and has not changed since stays skipped
	// while a later one answers: the stored row's Skipped carries over, and
	// the claim is made with the descriptor a read compares (Describe over
	// the stored Skipped). For a failed row that descriptor equals the stored
	// one while nothing changed, so the claim statement's backoff clause
	// decides: a build inside the backoff reads nothing and leaves the
	// failure count alone. A new or changed source differs from it and wins.
	// A building row of the same file carries it too: another node's claim
	// that landed after this node's read stored that descriptor, and a claim
	// with any other would take the live lease and read a failed source again.
	var carried []SourceRef
	if stored.Identity == ident && (stored.State == StateComplete || stored.State == StateFailed || stored.State == StateBuilding) {
		carried = slices.Clone(stored.Source.Skipped)
	}
	src := Describe(refs, carried)
	if !b.cfg.Lister.readsPictures(language) {
		// Pictures are listed here only when the row holds, or will hold, what
		// another server read from them. It is not this server's to replace,
		// and a build of newer text must not record them as failed.
		if src.Chosen != nil && src.Chosen.Kind == KindPicture {
			return ErrNoSource
		}
		candidates = slices.DeleteFunc(candidates, func(c Candidate) bool { return c.Ref.Kind == KindPicture })
		refs = refsOf(candidates)
	}
	won, err := b.cfg.Store.Claim(ctx, key, holder, ident, src, stored.UpdatedAt)
	if err != nil || !won {
		return err
	}
	// A failed row's sources are all tried again, its backoff having run out.
	// So are those of a row that chose none: the claim of a failed row's
	// retry carries every source as skipped, and a retry the server stopped
	// leaves the row building with it. No read of those sources failed.
	failed := carried
	if stored.State == StateFailed || stored.Source.Chosen == nil {
		failed = nil
	}

	var lastErr error
	for {
		src := Describe(refs, failed)
		if src.Chosen == nil {
			if lastErr == nil {
				lastErr = ErrNoSource
			}
			return b.fail(ctx, key, holder, ident, src, lastErr)
		}
		c := candidates[slices.Index(refs, *src.Chosen)]
		cues, done, err := b.read(ctx, file, c, language)
		if err == nil {
			// An encode failure (a transcript over the payload limit) is a
			// failed source like a parse failure: the next source is tried,
			// and none left ends in a failure with a backoff.
			var transcript Transcript
			var payload []byte
			if transcript, err = cleanTranscript(cues); err == nil {
				if payload, err = Encode(transcript); err == nil {
					src.Chosen = &done
					return b.complete(ctx, key, holder, ident, src, payload, len(transcript.Cues), began)
				}
			}
		}
		slog.WarnContext(ctx, "dialogue source unreadable", "component", "dialogue", "file_id", file.ID,
			"language", language, "source", c.Ref.Kind, "error", err)
		lastErr = fmt.Errorf("%s source: %w", c.Ref.Kind, err)
		if ctxErr := ctx.Err(); ctxErr != nil {
			// A build that ran out of time failed on this source; one the
			// server stopped is no failure of the file's.
			if errors.Is(ctxErr, context.DeadlineExceeded) {
				return errors.Join(ctxErr, b.fail(ctx, key, holder, ident, Source{Skipped: refs}, lastErr))
			}
			return ctxErr
		}
		failed = append(failed, c.Ref)
	}
}

// complete stores the encoded transcript of cues cues.
func (b *Builder) complete(ctx context.Context, key Key, holder string, ident Identity, src Source, payload []byte, cues int, began time.Time) error {
	wrote, err := b.cfg.Store.Complete(ctx, key, holder, ident, src, payload, cues)
	if err != nil {
		return err
	}
	slog.InfoContext(ctx, "built dialogue transcript", "component", "dialogue", "file_id", key.MediaFileID,
		"language", key.Language, "source", src.Chosen.Kind, "cues", cues, "bytes", len(payload),
		"elapsed_ms", time.Since(began).Milliseconds(), "stored", wrote)
	return nil
}

// fail records that no source could be read, with the backoff the store
// applies. It writes after the build's context has ended.
func (b *Builder) fail(ctx context.Context, key Key, holder string, ident Identity, src Source, cause error) error {
	writeCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), failureWriteTimeout)
	defer cancel()
	return b.cfg.Store.RecordFailure(writeCtx, key, holder, ident, src, cause)
}

// read returns the cues of c as the player shows them, and the ref that
// records what was read (a sidecar's ref gains the hash and correction of the
// bytes).
func (b *Builder) read(ctx context.Context, file *models.MediaFile, c Candidate, language string) ([]subtitles.SubtitleCue, SourceRef, error) {
	var (
		data   []byte
		format subtitles.SubtitleFormat
		done   = c.Ref
		err    error
	)
	switch c.Ref.Kind {
	case KindEmbedded:
		data, format, err = b.readEmbedded(ctx, file, c)
	case KindSidecar:
		data, format, done, err = b.readSidecar(ctx, file, c)
	case KindDownloaded:
		if b.cfg.Downloads == nil {
			err = errNoDownloads
			break
		}
		data, err = b.cfg.Downloads.GetDeliveryContent(ctx, c.Download)
		format = c.Download.Format
	case KindPicture:
		cues, err := b.readPictures(ctx, file, c, language)
		return cues, done, err
	default:
		err = fmt.Errorf("unknown source kind %q", c.Ref.Kind)
	}
	if err != nil {
		return nil, SourceRef{}, err
	}
	cues, err := subtitles.ParseCuesForFormat(format, data)
	if err != nil {
		return nil, SourceRef{}, fmt.Errorf("parse %s subtitle: %w", format, err)
	}
	return cues, done, nil
}

// readEmbedded converts an embedded track to SubRip, or to ASS for an ASS
// track, the two formats the conversion accepts. The kept track is used when
// the playback side has one; otherwise the track is read through the index.
func (b *Builder) readEmbedded(ctx context.Context, file *models.MediaFile, c Candidate) ([]byte, subtitles.SubtitleFormat, error) {
	ref := trackRef(file, c)
	var in *playback.SubtitlePacketInput
	if b.cfg.Kept != nil {
		kept, ok, err := b.cfg.Kept.KeptText(ctx, file.FilePath, ref)
		if err != nil {
			slog.WarnContext(ctx, "kept subtitle lookup failed; reading the index", "component", "dialogue",
				"file_id", file.ID, "stream_index", ref.StreamIndex, "error", err)
		} else if ok {
			in = kept
		}
	}
	if in == nil {
		var err error
		if in, err = b.cfg.Index.ReadText(ctx, file.FilePath, ref); err != nil {
			return nil, "", err
		}
	}
	format, out := subtitles.FormatSRT, "srt"
	if playback.SubtitleCodecFamilyV3(ref.Codec) == string(subtitles.FormatASS) {
		format, out = subtitles.FormatASS, string(subtitles.FormatASS)
	}
	data, err := playback.ExtractSubtitlePacketsWithFormat(ctx, in, out, b.ffmpeg())
	if err != nil {
		return nil, "", err
	}
	return data, format, nil
}

func trackRef(file *models.MediaFile, c Candidate) playback.EmbeddedSubtitleRef {
	return playback.EmbeddedSubtitleRef{
		MediaFileID:      file.ID,
		StreamIndex:      c.Ref.StreamIndex,
		ContainerTrackID: c.Ref.ContainerTrackID,
		Codec:            c.Ref.Codec,
		IndexOnly:        c.Track.IndexOnly,
	}
}

// readPictures reads the text of a PGS track, on the timeline FFmpeg gives the
// other sources: the file's start time is subtracted.
func (b *Builder) readPictures(ctx context.Context, file *models.MediaFile, c Candidate, language string) ([]subtitles.SubtitleCue, error) {
	if b.cfg.Pictures == nil || b.cfg.PictureText == nil {
		return nil, errNoPictures
	}
	in, err := b.cfg.Pictures.ReadPictures(ctx, file.FilePath, trackRef(file, c))
	if err != nil {
		return nil, err
	}
	cues, err := b.cfg.PictureText.ReadCues(ctx, in.Packets, language)
	if err != nil {
		return nil, err
	}
	if len(cues) < int(time.Duration(file.Duration)*time.Second/pictureEvery) {
		return nil, fmt.Errorf("%w: %d", errFewPictures, len(cues))
	}
	for i := range cues {
		cues[i].Start -= in.SourceStartTime
		cues[i].End -= in.SourceStartTime
	}
	return cues, nil
}

// fixedTiming answers a timing lookup with the row already read for the
// sidecar's bytes, so the descriptor and the delivered text come from one read.
type fixedTiming struct{ row *subtitles.ExternalTiming }

func (f fixedTiming) ExternalTiming(context.Context, int, string) (*subtitles.ExternalTiming, error) {
	return f.row, nil
}

// readSidecar reads a sidecar, at most 16 MiB, and delivers it as a client
// receives it: the text decoded, the correction stored for these bytes applied.
func (b *Builder) readSidecar(ctx context.Context, file *models.MediaFile, c Candidate) ([]byte, subtitles.SubtitleFormat, SourceRef, error) {
	data, err := readCapped(ctx, c.Sidecar.Path, sidecarMaxBytes)
	if err != nil {
		return nil, "", SourceRef{}, err
	}
	sha := subtitles.ContentSHA256(data)
	key := subtitles.ExternalTimingKey{MediaFileID: file.ID, ContentSHA256: sha}
	rows, err := b.cfg.Lister.Reads.ExternalTimingsByContent(ctx, []subtitles.ExternalTimingKey{key})
	if err != nil {
		return nil, "", SourceRef{}, fmt.Errorf("read sidecar subtitle timing: %w", err)
	}
	row := rows[key]
	format := subtitles.SubtitleFormat(c.Sidecar.Format)
	out, err := subtitles.ExternalDeliveryBytes(ctx, fixedTiming{row}, file.ID, format, c.Sidecar.Language, data)
	if err != nil {
		return nil, "", SourceRef{}, err
	}
	return out, format, withContent(c.Ref, sha, row), nil
}

// readCapped reads the file at path, which may be at most limit bytes. It
// returns when ctx ends even while the read is still blocked, as it can be on
// a stalled network mount, so a build's worker is never held past its
// timeout; the read keeps its goroutine until the kernel returns.
func readCapped(ctx context.Context, path string, limit int64) ([]byte, error) {
	type result struct {
		data []byte
		err  error
	}
	done := make(chan result, 1)
	go func() {
		data, err := readCappedFile(path, limit)
		done <- result{data, err}
	}()
	select {
	case r := <-done:
		return r.data, r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func readCappedFile(path string, limit int64) ([]byte, error) {
	f, err := fspath.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%w: over %d bytes", errSidecarTooLarge, limit)
	}
	return data, nil
}

// cleanTranscript turns parsed cues into a transcript: each line cleaned
// (subtitles.CleanCueText) and the lines joined with one space, a cue empty
// after cleaning dropped, the rest in start order.
func cleanTranscript(cues []subtitles.SubtitleCue) (Transcript, error) {
	var t Transcript
	for _, cue := range cues {
		var text string
		for _, line := range cue.Lines {
			if line = subtitles.CleanCueText(line); line == "" {
				continue
			}
			if text != "" {
				text += " "
			}
			text += line
		}
		if text != "" {
			t.Cues = append(t.Cues, Cue{Start: cue.Start, End: cue.End, Text: text})
		}
	}
	if len(t.Cues) == 0 {
		return Transcript{}, errNoCues
	}
	slices.SortStableFunc(t.Cues, func(a, b Cue) int { return cmp.Compare(a.Start, b.Start) })
	return t, nil
}

var (
	_ Queue   = (*NodeQueue)(nil)
	_ Ensurer = (*Builder)(nil)
)

// Ensurer builds one transcript; *Builder is one.
type Ensurer interface {
	Ensure(ctx context.Context, file *models.MediaFile, language string) error
}

// NodeQueue is a node's build queue. It has two lanes, text and pictures, so
// that slow picture builds never hold up text; each admits up to 512 keys and
// has its own workers. A key is in the queue at most once while it is queued or
// running, and a build runs under buildTimeout, detached from the request that
// queued it. It implements Queue.
type NodeQueue struct {
	ensure Ensurer
	// text and pictures are the lanes. A text build whose sources all fail
	// still goes on to the pictures in its own lane.
	text, pictures chan job

	mu   sync.Mutex
	keys map[Key]struct{} // queued or running
}

type job struct {
	file     *models.MediaFile
	language string
}

// NewNodeQueue starts the queue's workers; they stop when root ends.
func NewNodeQueue(root context.Context, ensure Ensurer) *NodeQueue {
	q := &NodeQueue{ensure: ensure, text: make(chan job, queueSize), pictures: make(chan job, queueSize), keys: map[Key]struct{}{}}
	for range queueWorkers {
		go q.work(root, q.text)
	}
	for range pictureWorkers {
		go q.work(root, q.pictures)
	}
	return q
}

// Enqueue queues the build of file in language and returns at once. A key
// already queued or running is not queued again; a full lane returns ErrBusy.
func (q *NodeQueue) Enqueue(file *models.MediaFile, language string, pictures bool) error {
	lane := q.text
	if pictures {
		lane = q.pictures
	}
	key := Key{MediaFileID: file.ID, Language: language}
	q.mu.Lock()
	defer q.mu.Unlock()
	if _, ok := q.keys[key]; ok {
		return nil
	}
	select {
	case lane <- job{file: file, language: language}:
		q.keys[key] = struct{}{}
		return nil
	default:
		return ErrBusy
	}
}

func (q *NodeQueue) work(root context.Context, lane <-chan job) {
	for {
		select {
		case <-root.Done():
			return
		case j := <-lane:
			q.run(root, j)
		}
	}
}

func (q *NodeQueue) run(root context.Context, j job) {
	ctx, cancel := context.WithTimeout(root, buildTimeout)
	defer cancel()
	defer func() {
		q.mu.Lock()
		delete(q.keys, Key{MediaFileID: j.file.ID, Language: j.language})
		q.mu.Unlock()
	}()
	if err := q.ensure.Ensure(ctx, j.file, j.language); err != nil && !errors.Is(err, ErrNoSource) {
		slog.WarnContext(ctx, "dialogue build failed", "component", "dialogue", "file_id", j.file.ID,
			"language", j.language, "error", err)
	}
}
