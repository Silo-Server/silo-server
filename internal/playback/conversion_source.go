package playback

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"math"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/fspath"
)

const (
	// conversionSourceStatTimeout bounds the stats before a run, which can hold
	// the session's lifecycle lock while a mount hangs.
	conversionSourceStatTimeout = 5 * time.Second
	// audioProfileProbeTimeout covers a cold disk or mount.
	audioProfileProbeTimeout = 5 * time.Second
	// audioShortAsk is enough for a file on a disk that is awake. In a joined
	// book it limits the first ask, before other files can be asked.
	audioShortAsk = time.Second
	// joinedReadAheadSegments is more than FFmpeg reads past the last segment
	// it finished: the segment it is writing, and what its queues hold.
	joinedReadAheadSegments = 2
	// audioLongStretchSeconds is more than messages looked up in time are about.
	// Old ones that were merged can be about any length.
	audioLongStretchSeconds = 120
)

// conversionSource is the audio one FFmpeg run converts, described before
// FFmpeg opens it. What the run finds out holds for the files as they were
// then: a file replaced during the run has another key, and the replacement
// must not inherit the answer.
type conversionSource struct {
	bin        string
	audioIndex int
	files      []conversionFile
	// key names the whole source. For a whole file it is the file's own
	// audioTrackProbeKey, which AudioTrackDecodes asks sharedAudioDecodeProbe
	// for. For an audiobook, in sharedAudiobookFailures, it names the list with
	// the length played of each file: FFmpeg decodes every file with the setup of
	// the one it started in, so a file can fail there and still decode on its
	// own, and a shorter length can leave out the part that failed. It is empty
	// when a file could not be stat'd.
	key string

	// Where a joined run started and writes, to tell which files it has read.
	seekSeconds, segmentSeconds float64
	startSegment                int
	outputDir                   string
	// inherited are the segments of the run it replaced, as they were just
	// before FFmpeg started.
	inherited map[int]time.Time
}

// audiobookFailures remembers how far a failed conversion rules out others of
// the same audiobook. The key is a conversionSource's key or setupKey, and the
// value the position on the book's timeline before which a run is refused: one
// that starts where the file that failed ends, or later, never reads it.
type audiobookFailures struct {
	mu    sync.Mutex
	until map[string]float64
}

var sharedAudiobookFailures audiobookFailures

func (f *audiobookFailures) cover(key string, startSeconds float64) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	until, failed := f.until[key]
	return failed && startSeconds < until
}

func (f *audiobookFailures) remember(key string, until float64) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.until == nil {
		f.until = make(map[string]float64)
	}
	if _, exists := f.until[key]; !exists && len(f.until) >= maxSourceProbeEntries {
		// Any of them. Forgetting one costs one more failed conversion.
		for other := range f.until {
			delete(f.until, other)
			break
		}
	}
	f.until[key] = max(f.until[key], until)
}

// conversionFile is one file of a conversionSource. start and end place it on an
// audiobook's timeline (audiobookFileEnds), and FFmpeg reads no further. Both
// are zero for a whole file.
type conversionFile struct {
	path, key  string
	start, end float64
	// xheAAC is ffprobe's answer, once profiled.
	xheAAC, profiled bool
	// opened is set once the file FFmpeg opened is known to be the one profiled.
	// A file that replaces it later is not what the run reads.
	opened bool
	// failures counts the times in a row that the file gave no answer, not
	// counting those cut short after audioShortAsk. failed is when the last one
	// ended, and slow is set if it ran out of time. All are zero after an answer.
	failures int
	failed   time.Time
	slow     bool
	// decodedFrom and decodedTo are the last stretch found to decode.
	decodedFrom, decodedTo float64
}

// decoderAnswer is what a lookup found out about messages of a missing decoder.
type decoderAnswer int

const (
	// audioHarmless is an answer from every file the messages can be about.
	audioHarmless decoderAnswer = iota
	// audioOutOfTries means that files gave no answer and had their tries.
	audioOutOfTries
	// audioSlow means that only files are left that need a long lookup.
	audioSlow
	// audioUnanswered means that another lookup can ask a file at once.
	audioUnanswered
	// audioUndecodable means that the run has to stop.
	audioUndecodable
)

// noAnswer is what a lookup says about messages that can be about f, if f gave
// no answer.
func (f *conversionFile) noAnswer() decoderAnswer {
	switch {
	case f.failures >= audioLookupTries:
		return audioOutOfTries
	case f.slow:
		return audioSlow
	default:
		return audioUnanswered
	}
}

var (
	// errConversionFileReplaced reports a file replaced or removed during the run.
	errConversionFileReplaced = errors.New("conversion source was replaced")
	// errAudioStretchTooLong reports audio not decoded in time that can have been
	// too much, which says nothing about how the disk or the file is doing.
	errAudioStretchTooLong = errors.New("too much audio to decode near the messages")
)

// newConversionSource describes a run over a single file.
func newConversionSource(ctx context.Context, bin, inputPath string, audioIndex int) *conversionSource {
	c := &conversionSource{bin: ResolveFFmpegPath(bin), audioIndex: max(audioIndex, 0), files: []conversionFile{{path: inputPath}}}
	c.identify(ctx)
	return c
}

// transcodeConversionSource describes a run of opts, or is nil when that run
// copies the audio.
func transcodeConversionSource(ctx context.Context, opts TranscodeOpts) *conversionSource {
	if !TranscodesAudio(opts.TargetCodecAudio) {
		return nil
	}
	if !audiobookHLS(opts) {
		return newConversionSource(ctx, opts.FFmpegPath, opts.InputPath, opts.AudioTrackIndex)
	}
	c := &conversionSource{
		bin:            ResolveFFmpegPath(opts.FFmpegPath), // buildAudiobookHLSArgs maps the first audio track
		seekSeconds:    roundToMillisecond(opts.SeekSeconds),
		segmentSeconds: float64(opts.SegmentDuration),
		startSegment:   opts.StartSegmentNumber,
		outputDir:      opts.OutputDir,
	}
	start := 0.0
	for i, end := range audiobookFileEnds(opts.AudiobookFiles) {
		c.files = append(c.files, conversionFile{path: opts.AudiobookFiles[i].Path, start: start, end: end})
		start = end
	}
	c.identify(ctx)
	return c
}

func (c *conversionSource) identify(ctx context.Context) {
	ctx, cancel := context.WithTimeout(ctx, conversionSourceStatTimeout)
	defer cancel()
	list := sha256.New()
	complete := true
	for i := range c.files {
		file := &c.files[i]
		file.key, _ = audioTrackProbeKey(ctx, c.bin, file.path, c.audioIndex)
		complete = complete && file.key != ""
		_, _ = list.Write([]byte(file.key + "|" + formatConcatDuration(file.end-file.start) + "\n"))
	}
	switch {
	case !complete:
	case !c.audiobook():
		c.key = c.files[0].key
	default:
		c.key = "list|" + hex.EncodeToString(list.Sum(nil))
	}
}

// audiobook reports whether the run reads a list of files with their lengths.
func (c *conversionSource) audiobook() bool { return c.files[0].end > 0 }

// knownUndecodable reports whether FFmpeg already failed on audio this run
// would read. A nil source, whose audio is copied, never did.
func (c *conversionSource) knownUndecodable() bool {
	switch {
	case c == nil:
		return false
	case c.audiobook():
		return sharedAudiobookFailures.cover(c.key, c.seekSeconds) || sharedAudiobookFailures.cover(c.setupKey(), c.seekSeconds)
	default:
		return knownUndecodable(c.key)
	}
}

// setupKey names the audiobook as FFmpeg decodes it from this run's start: with
// the setup of the file it starts in. A failure stored under it holds for the
// runs that start in the same file.
func (c *conversionSource) setupKey() string {
	return c.key + "|" + strconv.Itoa(c.startFile())
}

// confirmUndecodable reports whether messages about a missing AAC decoder mean
// that this source cannot be converted, and records that so the next plan or run
// refuses it. Segments finished from since on can then hold damaged sound. A
// damaged packet of ordinary AAC can draw the same message, and playback should
// carry on past that, so only xHE-AAC counts. Only one call runs at a time.
func (c *conversionSource) confirmUndecodable(ctx context.Context, lookup decoderLookup) (since time.Time, answer decoderAnswer) {
	messages := lookup.messages
	if c.knownUndecodable() {
		return messages.first, audioUndecodable
	}
	from, failed, answer, err := c.undecodableFrom(ctx, lookup)
	if err != nil {
		// Nothing can tell what the run was reading, so stop it without an
		// answer about either file.
		return messages.first, audioUndecodable
	}
	if answer != audioUndecodable {
		return time.Time{}, answer
	}
	c.rememberUndecodable(failed)
	since = messages.first
	if finished := c.finishedBefore(from); finished.After(since) {
		since = finished
	}
	return since, answer
}

// undecodableFrom looks for xHE-AAC that explains some messages, and returns the
// position on the book's timeline from which it failed. failed is the file that
// fails whichever file a run starts in, or nil if this run's start can be why.
//
// FFmpeg does not say which file of a joined book a message is about. It keeps
// the decoder setup of the file the run started in: if that is xHE-AAC, every
// file it goes on to needs that decoder. Otherwise the message can be about a
// damaged packet of ordinary AAC. So can the first ones after a seek, because
// FFmpeg may read the book from its beginning to get there. Then only an
// xHE-AAC file near the message that fails on its own proves anything.
//
// A file that gives no answer does not keep the others from being checked, but
// leaves the messages unanswered if none of those failed. The only error is
// errConversionFileReplaced.
func (c *conversionSource) undecodableFrom(ctx context.Context, lookup decoderLookup) (from float64, failed *conversionFile, answer decoderAnswer, err error) {
	decoded, reached := c.messageWindow(lookup.messages)
	start := &c.files[c.startFile()]
	setup := start == &c.files[0] || decoded > c.seekSeconds
	var files []*conversionFile
	for i := range c.files[c.startFile():] {
		file := &c.files[c.startFile()+i]
		if file == start && setup || max(decoded, file.start) < min(reached, file.end) {
			files = append(files, file)
		}
	}
	// Slow files come last, and those without an answer take turns.
	slices.SortStableFunc(files, func(a, b *conversionFile) int {
		if a.slow != b.slow {
			if a.slow {
				return 1
			}
			return -1
		}
		return a.failed.Compare(b.failed)
	})
	started := time.Now()
	for _, file := range files {
		asked := file.failed.After(lookup.retry)
		if asked && file.failures >= audioLookupTries {
			answer = max(answer, audioOutOfTries)
			continue
		}
		if ctx.Err() != nil {
			answer = audioUnanswered
			continue
		}
		// A file that hangs must not use up the time in which another one can
		// answer. So the first ask is short, and a long one waits until no file
		// is left that failed fast and has another try.
		joined := len(c.files) > 1
		long := !joined || asked && file.slow
		if joined && long && (!lookup.long || answer == audioUnanswered) {
			answer = max(answer, audioSlow)
			continue
		}
		// Every ask gets its whole time, or how it ends tells nothing about the
		// file. One that comes too late for that waits for the next lookup, in
		// which the files that answered before it take no time.
		limit, latest, later := audioShortAsk, audioProfileProbeTimeout-audioShortAsk, audioUnanswered
		if long {
			limit, latest, later = audioProfileProbeTimeout, audioShortAsk, audioSlow
		}
		if time.Since(started) > latest {
			answer = max(answer, later)
			continue
		}
		asking, cancel := context.WithTimeout(ctx, limit)
		xheAAC, err := c.xheAAC(asking, file)
		fails := false
		if xheAAC && (file != start || !setup) {
			from, fails, err = c.failsAlone(asking, file, decoded, reached)
		}
		timedOut := err != nil && asking.Err() != nil
		cancel()
		if xheAAC && file == start && setup {
			if start != &c.files[len(c.files)-1] && reached > start.end {
				// The message can be about the next file. Without an answer,
				// only starts in this one are refused.
				rest, cancel := context.WithDeadline(ctx, started.Add(audioProfileProbeTimeout))
				failed = c.unsupportedFile(rest, files, decoded, reached)
				cancel()
				return decoded, failed, audioUndecodable, nil
			}
			return decoded, start, audioUndecodable, nil
		}
		if errors.Is(err, errConversionFileReplaced) {
			return 0, nil, audioUndecodable, err
		}
		if err != nil && ctx.Err() != nil {
			answer = audioUnanswered // The lookup ended, not the file's time.
			continue
		}
		file.slow = timedOut
		switch {
		case err == nil:
			file.failed, file.failures = time.Time{}, 0
		case file.slow && !long:
			// Not a try. Leave it at least one.
			file.failed = time.Now()
			file.failures = min(file.failures, audioLookupTries-1)
			answer = max(answer, audioSlow)
		case errors.Is(err, errAudioStretchTooLong):
			// Newer messages, about less, can still ask it.
			file.failed = time.Now()
			answer = max(answer, audioOutOfTries)
		default:
			file.failed = time.Now()
			file.failures++
			answer = max(answer, file.noAnswer())
		}
		if fails {
			for _, other := range files {
				if !other.failed.IsZero() {
					// The messages can be about this one just as well.
					from = min(from, max(decoded, other.start))
				}
			}
			return from, file, audioUndecodable, nil
		}
	}
	return 0, nil, answer, nil
}

// unsupportedFile returns the first of files that is xHE-AAC and fails on its
// own between two positions on the book's timeline, or nil.
func (c *conversionSource) unsupportedFile(ctx context.Context, files []*conversionFile, decoded, reached float64) *conversionFile {
	for _, file := range files {
		if xheAAC, _ := c.xheAAC(ctx, file); xheAAC {
			if _, fails, _ := c.failsAlone(ctx, file, decoded, reached); fails {
				return file
			}
		}
	}
	return nil
}

// failsAlone reports whether an xHE-AAC file fails on its own between two
// positions on the book's timeline, and where in it that starts.
func (c *conversionSource) failsAlone(ctx context.Context, file *conversionFile, decoded, reached float64) (from float64, fails bool, err error) {
	from, to := max(decoded, file.start), min(reached, file.end)
	if from >= to {
		return 0, false, nil
	}
	decodes, err := c.decodes(ctx, file, from, to)
	return from, err == nil && !decodes, err
}

// decodes reports whether FFmpeg can decode the xHE-AAC of file between from
// and to, on the book's timeline, on its own. It keeps the last stretch that
// decoded: a damaged file before this one can draw a message for every packet,
// and segments are held back until all of them are checked.
func (c *conversionSource) decodes(ctx context.Context, file *conversionFile, from, to float64) (bool, error) {
	decodes := from >= file.decodedFrom && to <= file.decodedTo
	if !decodes {
		sample := strconv.FormatFloat(from-file.start, 'f', 3, 64)
		var conclusive bool
		decodes, conclusive = runAudioDecodeProbe(ctx, c.bin, file.path, c.audioIndex, []string{sample}, to-from)
		switch {
		case conclusive:
		case to-from > audioLongStretchSeconds:
			return false, errAudioStretchTooLong
		default:
			return false, errors.New("could not decode the audio near the message")
		}
	}
	if err := c.unchanged(ctx, file); err != nil {
		return false, err
	}
	if decodes {
		file.decodedFrom, file.decodedTo = from, to
	}
	return decodes, nil
}

// unchanged returns an error unless file is still the one the run was started
// for. Asked after a probe, it vouches for what the probe read. A stat that
// fails, for example on a mount that is coming back, tells nothing about the
// file unless it is gone.
func (c *conversionSource) unchanged(ctx context.Context, file *conversionFile) error {
	current, err := audioTrackProbeKey(ctx, c.bin, file.path, c.audioIndex)
	switch {
	case ctx.Err() != nil:
		return ctx.Err()
	case file.key == "":
		return nil // nothing to compare with
	case err != nil && !errors.Is(err, os.ErrNotExist):
		return err
	case current != file.key:
		return errConversionFileReplaced
	}
	return nil
}

// rememberUndecodable keeps other runs from repeating this one's failure. As for
// a file on its own, one unsupported part rules out all of the file that failed,
// down to a last segment it shares with the next one. If failed is nil, the
// audio can decode with another file's setup, so only starts in the same file
// are ruled out.
func (c *conversionSource) rememberUndecodable(failed *conversionFile) {
	switch {
	case c.key == "":
		return
	case !c.audiobook():
	case failed == nil:
		sharedAudiobookFailures.remember(c.setupKey(), math.Inf(1))
	case failed == &c.files[len(c.files)-1]:
		// Past the last file there is nothing to play.
		sharedAudiobookFailures.remember(c.key, math.Inf(1))
	default:
		sharedAudiobookFailures.remember(c.key, failed.end)
	}
	if len(c.files) == 1 {
		// Decoded with its own setup, so the whole file fails too.
		sharedAudioDecodeProbe.remember(c.files[0].key, false)
	}
}

// xheAAC reports whether a file of this source is xHE-AAC. It keeps an answer,
// because a damaged file can draw many messages.
func (c *conversionSource) xheAAC(ctx context.Context, file *conversionFile) (bool, error) {
	if file.opened {
		return file.xheAAC, nil
	}
	// Ask before the check that it is unchanged, which then holds for the file
	// FFmpeg opened.
	opened := c.hasOpened(file)
	var profile string
	var err error
	if !file.profiled {
		profile, err = audioTrackProfile(ctx, c.bin, file.path, c.audioIndex)
	}
	if changed := c.unchanged(ctx, file); changed != nil {
		return false, changed
	}
	if err != nil {
		return false, err
	}
	if !file.profiled {
		file.xheAAC, file.profiled = strings.EqualFold(profile, audioProfileXHEAAC), true
	}
	file.opened = opened
	return file.xheAAC, nil
}

// hasOpened reports whether FFmpeg is sure to have opened file. It opens the
// first of a joined book before it logs anything, also if the run starts in a
// later one. That one is open once a segment is written.
func (c *conversionSource) hasOpened(file *conversionFile) bool {
	started := c.startFile()
	if file != &c.files[started] {
		return false
	}
	if started == 0 {
		return true
	}
	for number, written := range c.segments() {
		if !written.Equal(c.inherited[number]) {
			return true
		}
	}
	return false
}

// segments returns when each segment in outputDir was written, by number.
func (c *conversionSource) segments() map[int]time.Time {
	written := make(map[int]time.Time)
	entries, _ := os.ReadDir(c.outputDir)
	for _, entry := range entries {
		if number, err := ParseSegmentNumber(entry.Name()); err == nil {
			if info, err := entry.Info(); err == nil {
				written[number] = info.ModTime()
			}
		}
	}
	return written
}

// noteInherited must run between the end of the replaced run and the start of
// this one.
func (c *conversionSource) noteInherited() {
	if c != nil && len(c.files) > 1 {
		c.inherited = c.segments()
	}
}

// messageWindow returns the part of a joined book that messages can be about, in
// seconds: from what the run had finished before the first, to what FFmpeg can
// have read by the last. For a single file, that is not needed.
func (c *conversionSource) messageWindow(messages decoderMessages) (decoded, reached float64) {
	if len(c.files) == 1 {
		return c.seekSeconds, c.seekSeconds
	}
	head, before := c.startSegment-1, c.startSegment-1
	for number, written := range c.segments() {
		// Segments after the messages count for later ones: messages can wait
		// for a lookup while the run goes on.
		if written.Equal(c.inherited[number]) || written.After(messages.last) {
			continue
		}
		head = max(head, number)
		if written.Before(messages.first.Add(-decoderMessageLag)) {
			before = max(before, number)
		}
	}
	return c.segmentEnd(before), c.segmentEnd(head) + joinedReadAheadSegments*c.segmentSeconds
}

// segmentEnd is where a segment ends on the book's timeline, give or take an
// audio frame.
func (c *conversionSource) segmentEnd(number int) float64 {
	return max(c.seekSeconds, float64(number+1)*c.segmentSeconds)
}

// finishedBefore returns when the run finished the last segment that ends by
// position, or the zero time if there is none. FFmpeg finishes them in order, so
// audio after position is in this one or in those finished since. It keeps good
// segments that came between two messages checked together.
func (c *conversionSource) finishedBefore(position float64) (finished time.Time) {
	for number, written := range c.segments() {
		if !written.Equal(c.inherited[number]) && c.segmentEnd(number) <= position && written.After(finished) {
			finished = written
		}
	}
	return finished
}

// startFile is the file the run starts in.
func (c *conversionSource) startFile() int {
	for i := range c.files[:len(c.files)-1] {
		if c.files[i].end > c.seekSeconds {
			return i
		}
	}
	return len(c.files) - 1
}

// audioTrackProfile returns the profile ffprobe reports for one audio track.
func audioTrackProfile(ctx context.Context, bin, inputPath string, audioIndex int) (string, error) {
	profile, err := fspath.CommandContext(ctx, ffprobePathFromFFmpeg(bin),
		"-v", "error",
		"-select_streams", "a:"+strconv.Itoa(audioIndex),
		"-show_entries", "stream=profile",
		"-of", "default=noprint_wrappers=1:nokey=1",
		inputPath,
	).Output()
	return strings.TrimSpace(string(profile)), err
}
