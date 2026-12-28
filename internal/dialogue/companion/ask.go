package companion

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/ai/chatgpt"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/ai/usage"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	// askReadTime and askReadBytes bound what one Ask reads: the time its reads
	// take, provider calls not counted, and the inflated bytes of the
	// transcripts.
	askReadTime  = 2 * time.Second
	askReadBytes = 100_000_000
	// askDigestBatch is how many stored digests one query reads.
	askDigestBatch = 50
	// askWindowReach is how far to each side of a line that holds a term its
	// window reaches, which makes a window of 60 s.
	askWindowReach = 30 * time.Second
	// askRequestedChars is how much of Call 2 the sources Call 1 named take
	// before the windows of the others.
	askRequestedChars = 40_000
	// askMaxPairs caps the rune pairs one term is scored by, so the units of
	// askMaxTerms terms fit the 64 bits a line is marked in.
	askMaxPairs = 15
)

// The routes an Ask takes, as its log line names them.
const (
	routeDirect   = "direct"
	routePlanned  = "planned"
	routeFallback = "fallback"
)

// ErrAskUnavailable means an Ask cannot be answered now: a store, a setting,
// the provider or its reply failed. The cause is wrapped with it.
var ErrAskUnavailable = errors.New("the question cannot be answered now")

// errAskEnough ends a payload read that has what it needs.
var errAskEnough = errors.New("enough has been read")

// TranscriptFreshness describes files' sources as they are now;
// *dialogue.Lister is one.
type TranscriptFreshness interface {
	CurrentByLanguage(ctx context.Context, files []*models.MediaFile, languages map[int]string,
		stored map[int]dialogue.Source, deadline time.Duration) (map[int]dialogue.Source, map[int]bool, error)
}

// digestReader reads stored digests; *Store is one.
type digestReader interface {
	ReadDigests(ctx context.Context, keys []DigestKey) (map[int][]DigestEvent, error)
}

// PlayingRead is the playing file's transcript as one Ask read it.
type PlayingRead struct {
	Status   dialogue.FileStatus
	Language string
	// Transcript is set only when Status is dialogue.FileReady.
	Transcript dialogue.Transcript
}

// AskResult is one Ask's answer and how much of the story it was read from.
type AskResult struct {
	AskAnswer
	// EpisodesTotal counts the earlier episodes, or parts of a split movie, the
	// viewer may play, and EpisodesRead those with a line or a summary offered
	// to a call of this Ask.
	EpisodesTotal, EpisodesRead int
}

// AskPlaying reads the transcript of the playing file once, in the language a
// plan reads for the offered ones. A missing transcript is queued and reads
// dialogue.FilePreparing; a full queue answers dialogue.ErrBusy.
func (s *Service) AskPlaying(ctx context.Context, playing catalog.DialogueFile, offered []string) (PlayingRead, error) {
	language := recapLanguage(offered, playing.OriginalLanguage)
	got, err := s.cfg.Transcripts.Transcript(ctx, playing.File, language)
	if err != nil {
		err = askError(ctx, err)
		slog.WarnContext(ctx, "dialogue ask could not read the playing file",
			"component", "dialogue", "class", askClass(ctx, err))
		return PlayingRead{}, err
	}
	return PlayingRead{Status: got.Status, Language: language, Transcript: got.Transcript}, nil
}

// AdmitAsk takes one of the node's Ask places without waiting and returns the
// function that gives it back. It answers ErrQueueFull when all are taken.
func (s *Service) AdmitAsk() (release func(), err error) {
	select {
	case s.asking <- struct{}{}:
		return func() { <-s.asking }, nil
	default:
		return nil, ErrQueueFull
	}
}

// Ask answers question about the story up to the plan's playhead. playing is
// what AskPlaying read; the playing file is not read again. Lines that all fit
// one call are sent to it whole. Otherwise a first call answers from the recent
// lines or names what to read for a second one. Nothing is stored, and neither
// the question nor the answer is logged.
func (s *Service) Ask(ctx context.Context, plan AskPlan, playing PlayingRead, question string) (AskResult, error) {
	started := time.Now()
	run := &askRun{
		s: s, plan: plan, question: question, route: routeDirect,
		rows: map[int]dialogue.Source{}, stored: map[int]dialogue.Source{}, cues: map[int][]dialogue.Cue{},
		offered: map[int]bool{}, dropped: map[int]bool{},
		timeLeft: askReadTime, bytesLeft: askReadBytes,
	}
	if playing.Status == dialogue.FileReady {
		run.cues[plan.playing.file.ID] = playing.Transcript.Cues
	}
	answer, err := run.answerQuestion(ctx)
	if err != nil {
		err = askError(ctx, err)
	}
	run.log(ctx, time.Since(started), err)
	if err != nil {
		return AskResult{}, err
	}
	return AskResult{AskAnswer: answer, EpisodesTotal: plan.total, EpisodesRead: run.episodesRead()}, nil
}

// askError is err as a caller of Ask sees it: the context's cause once ctx
// ended, a named reason as it is, and anything else under ErrAskUnavailable.
func askError(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	for _, named := range []error{ErrLibraryOff, ErrNoProvider, ErrProviderChanged, ErrSourceGone, dialogue.ErrBusy} {
		if errors.Is(err, named) {
			return err
		}
	}
	return fmt.Errorf("%w: %w", ErrAskUnavailable, err)
}

// askClass names a failure for the log. A log line never holds an error's text:
// a provider's error carries part of its reply, which can repeat the question.
func askClass(ctx context.Context, err error) string {
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "deadline"
	case ctx.Err() != nil:
		return "canceled"
	case errors.Is(err, ErrLibraryOff):
		return "library_off"
	case errors.Is(err, ErrNoProvider):
		return "no_provider"
	case errors.Is(err, ErrProviderChanged):
		return "provider_changed"
	case errors.Is(err, ErrSourceGone):
		return "source_gone"
	case errors.Is(err, dialogue.ErrBusy):
		return "busy"
	case errors.Is(err, ErrBadReply):
		return "bad_reply"
	case errors.Is(err, chatgpt.ErrUsageLimited), errors.Is(err, chatgpt.ErrSignInRequired), errors.Is(err, llm.ErrPlanIneligible):
		return "chatgpt_plan"
	}
	if _, ok := errors.AsType[*llm.HTTPError](err); ok {
		return "provider_http"
	}
	return "unavailable"
}

// askRun is what one Ask has read and offered so far.
type askRun struct {
	s        *Service
	plan     AskPlan
	question string
	route    string
	// ready are the earlier sources with a usable transcript, oldest first, and
	// rows the source each one's row records.
	ready []askSource
	rows  map[int]dialogue.Source
	// cues are the transcripts read, by file ID, and stored the source each
	// earlier one was stored with.
	cues   map[int][]dialogue.Cue
	stored map[int]dialogue.Source
	// offered holds the earlier files a call was offered a line or a summary
	// of, and dropped those found to have changed since.
	offered, dropped map[int]bool
	// timeLeft and bytesLeft are what is left of the read budget.
	timeLeft  time.Duration
	bytesLeft int
}

func (r *askRun) answerQuestion(ctx context.Context) (AskAnswer, error) {
	if err := r.findReady(ctx); err != nil {
		return AskAnswer{}, err
	}
	picks, fits, err := r.retrieveDirect(ctx)
	if err != nil {
		return AskAnswer{}, err
	}
	if !fits {
		r.route = routePlanned
		var answered *AskAnswer
		answered, picks, err = r.retrievePlanned(ctx)
		if err != nil {
			return AskAnswer{}, err
		}
		if answered != nil {
			return *answered, nil
		}
	}
	return r.answerFrom(ctx, picks)
}

// findReady keeps the earlier sources whose stored transcript is complete, at
// this server's payload version and read from the file as it is now recorded.
// An Ask queues no build for the others.
func (r *askRun) findReady(ctx context.Context) error {
	if len(r.plan.earlier) == 0 {
		return nil
	}
	ids := make([]int, len(r.plan.earlier))
	for i, src := range r.plan.earlier {
		ids[i] = src.file.ID
	}
	rows, _, err := r.s.cfg.Status.Status(ctx, ids, r.plan.language)
	if err != nil {
		return err
	}
	for _, src := range r.plan.earlier {
		row, ok := rows[src.file.ID]
		if !ok || row.State != dialogue.StateComplete || row.Version != dialogue.PayloadVersion ||
			row.Identity != dialogue.IdentityOf(src.file) {
			continue
		}
		r.ready = append(r.ready, src)
		r.rows[src.file.ID] = row.Source
	}
	return nil
}

// reading runs one read under what is left of the read time and counts the time
// it took. A read the time cuts short is no failure: what it did not reach
// stays unread.
func (r *askRun) reading(ctx context.Context, read func(context.Context) error) error {
	if r.timeLeft <= 0 {
		return nil
	}
	started := time.Now()
	rctx, cancel := context.WithTimeout(ctx, r.timeLeft)
	defer cancel()
	err := read(rctx)
	r.timeLeft -= time.Since(started)
	if ctx.Err() == nil && rctx.Err() != nil {
		return nil // the read time cut it
	}
	return err
}

// decode reads the stored transcripts of the sources not read yet, in order,
// while the read budget lasts and more, told of each one read, asks for more.
func (r *askRun) decode(ctx context.Context, sources []askSource, more func(askSource, []dialogue.Cue) bool) error {
	var ids []int
	byID := map[int]askSource{}
	for _, src := range sources {
		if _, read := r.cues[src.file.ID]; !read {
			ids = append(ids, src.file.ID)
			byID[src.file.ID] = src
		}
	}
	if len(ids) == 0 {
		return nil
	}
	return r.reading(ctx, func(ctx context.Context) error {
		err := r.s.cfg.Payloads.Payloads(ctx, ids, r.plan.language,
			func(id int, ident dialogue.Identity, source dialogue.Source, payload []byte) error {
				src := byID[id]
				if ident != dialogue.IdentityOf(src.file) {
					return nil
				}
				if r.bytesLeft <= 0 {
					return errAskEnough
				}
				if r.unpack(ctx, id, source, payload) && !more(src, r.cues[id]) {
					return errAskEnough
				}
				return nil
			})
		if errors.Is(err, errAskEnough) {
			return nil
		}
		return err
	})
}

// unpack keeps the transcript in payload as that of file id and counts what it
// inflated to. It reports false for a damaged one, which stays unread.
func (r *askRun) unpack(ctx context.Context, id int, source dialogue.Source, payload []byte) bool {
	got, size, err := dialogue.DecodeSized(payload)
	if err != nil {
		slog.WarnContext(ctx, "dialogue transcript unreadable", "component", "dialogue", "file_id", id)
		return false
	}
	r.bytesLeft -= size
	r.cues[id], r.stored[id] = got.Cues, source
	return true
}

// retrieveDirect reads what may be read, the playing file and then the earlier
// sources in story order, while it fits in one call, and returns it as that
// call's picks. fits is false once the lines pass the cap.
func (r *askRun) retrieveDirect(ctx context.Context) (picks []AskPick, fits bool, err error) {
	used := 0
	add := func(src askSource, cues []dialogue.Cue) bool {
		idx := r.plan.readable(src.file.ID, cues)
		for _, i := range idx {
			used += askCost(src.label, i, cues[i])
		}
		picks = append(picks, AskPick{FileID: src.file.ID, Cues: idx})
		return used <= askInputChars
	}
	if add(r.plan.playing, r.cues[r.plan.playing.file.ID]) {
		if err := r.decode(ctx, r.ready, add); err != nil {
			return nil, false, err
		}
	}
	return picks, used <= askInputChars, nil
}

// retrievePlanned makes Call 1 and reads what it asks for. It returns Call 1's
// answer when that answered, and otherwise the picks of Call 2. A reply that
// does not parse is replaced by a search for the words of the question and the
// recent lines.
func (r *askRun) retrievePlanned(ctx context.Context) (*AskAnswer, []AskPick, error) {
	digests, err := r.readDigests(ctx)
	if err != nil {
		return nil, nil, err
	}
	playing := r.cues[r.plan.playing.file.ID]
	prompt, err := AskRoutePrompt(r.plan, playing, digests, r.question)
	if err != nil {
		return nil, nil, err
	}
	r.offer(prompt)
	raw, err := r.s.askCall(ctx, r.plan, prompt)
	if err != nil {
		return nil, nil, err
	}
	route, err := prompt.ParseRoute(raw)
	switch {
	case err != nil:
		r.route = routeFallback
		var tail []string
		for _, i := range r.plan.recentTail(playing) {
			tail = append(tail, lineText(playing[i]))
		}
		route = AskRoute{Terms: fallbackTerms(r.question, strings.Join(tail, " "))}
	case !route.LookUp:
		return &route.Answer, nil, nil
	}
	picks, err := r.lookUp(ctx, route.Episodes, route.Terms)
	return nil, picks, err
}

// readDigests reads the stored digests of the ready earlier sources, newest
// first, in batches.
func (r *askRun) readDigests(ctx context.Context) (map[int][]DigestEvent, error) {
	out := map[int][]DigestEvent{}
	for end := len(r.ready); end > 0; end -= askDigestBatch {
		var keys []DigestKey
		for _, src := range slices.Backward(r.ready[max(end-askDigestBatch, 0):end]) {
			keys = append(keys, DigestKey{
				MediaFileID: src.file.ID, Language: r.plan.language,
				Fingerprint: digestFingerprint(src.file, src.cuts, src.listing, r.rows[src.file.ID]),
			})
		}
		err := r.reading(ctx, func(ctx context.Context) error {
			got, err := r.s.digestReads.ReadDigests(ctx, keys)
			maps.Copy(out, got)
			return err
		})
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

// lookUp reads the sources Call 1 named, then searches the playing file before
// its recent tail and the other ready sources, newest first, for the terms. It
// returns the picks of Call 2, the named sources first.
func (r *askRun) lookUp(ctx context.Context, labels, terms []string) ([]AskPick, error) {
	var named, rest []askSource
	for _, label := range labels {
		if i := slices.IndexFunc(r.ready, func(s askSource) bool { return s.label == label }); i >= 0 {
			named = append(named, r.ready[i])
		}
	}
	for _, src := range slices.Backward(r.ready) {
		if !slices.Contains(labels, src.label) {
			rest = append(rest, src)
		}
	}
	all := func(askSource, []dialogue.Cue) bool { return true }
	if err := r.decode(ctx, named, all); err != nil {
		return nil, err
	}
	if err := r.scan(ctx, rest, terms); err != nil {
		return nil, err
	}

	var searched []askLines
	add := func(fileID int, idx []int) {
		searched = append(searched, askLines{fileID: fileID, cues: r.cues[fileID], idx: idx})
	}
	isNamed := map[int]bool{}
	for _, src := range named {
		isNamed[src.file.ID] = true
		add(src.file.ID, r.plan.readable(src.file.ID, r.cues[src.file.ID]))
	}
	playing := r.plan.playing.file.ID
	heardIdx := r.plan.readable(playing, r.cues[playing])
	add(playing, heardIdx[:len(heardIdx)-len(r.plan.recentTail(r.cues[playing]))])
	for _, src := range rest {
		add(src.file.ID, r.plan.readable(src.file.ID, r.cues[src.file.ID]))
	}
	windows, err := rankWindows(searched, terms)
	if err != nil {
		return nil, err
	}

	var first, others []AskPick
	for _, w := range windows {
		if isNamed[w.FileID] {
			first = append(first, w)
		} else {
			others = append(others, w)
		}
	}
	// A named source is read even where no term is in it.
	for _, src := range named {
		first = append(first, AskPick{FileID: src.file.ID, Cues: r.plan.readable(src.file.ID, r.cues[src.file.ID])})
	}
	return slices.Concat(r.within(first, askRequestedChars), others, first), nil
}

// scan searches the stored transcripts of the sources not read yet, in order,
// and keeps those that hold a term.
func (r *askRun) scan(ctx context.Context, sources []askSource, terms []string) error {
	var files []*models.MediaFile
	for _, src := range sources {
		if _, read := r.cues[src.file.ID]; !read {
			files = append(files, src.file)
		}
	}
	// ScanTerms reads its first batch whatever is left of the bytes.
	if len(files) == 0 || len(terms) == 0 || r.bytesLeft <= 0 || r.timeLeft <= 0 {
		return nil
	}
	started := time.Now()
	found, err := dialogue.ScanTerms(ctx, r.s.cfg.Payloads, files, r.plan.language, terms,
		dialogue.ReadBudget{Deadline: started.Add(r.timeLeft), Bytes: r.bytesLeft})
	r.timeLeft -= time.Since(started)
	if err != nil {
		return err
	}
	for _, f := range found.Files {
		r.cues[f.FileID], r.stored[f.FileID] = f.Cues, f.Source
	}
	return nil
}

// within returns the leading lines of picks, each once, that cost at most limit
// characters.
func (r *askRun) within(picks []AskPick, limit int) []AskPick {
	var out []AskPick
	taken := map[[2]int]bool{}
	used := 0
	for _, pick := range picks {
		src, _, ok := r.plan.source(pick.FileID)
		if !ok {
			continue
		}
		var kept []int
		for _, i := range pick.Cues {
			if taken[[2]int{pick.FileID, i}] {
				continue
			}
			used += askCost(src.label, i, r.cues[pick.FileID][i])
			if used > limit {
				return append(out, AskPick{FileID: pick.FileID, Cues: kept})
			}
			taken[[2]int{pick.FileID, i}] = true
			kept = append(kept, i)
		}
		out = append(out, AskPick{FileID: pick.FileID, Cues: kept})
	}
	return out
}

// answerFrom makes the call that answers from picks. Every earlier file whose
// lines the call would offer is first checked against its sources as they are
// now; a changed one is left out and the prompt is built again.
func (r *askRun) answerFrom(ctx context.Context, picks []AskPick) (AskAnswer, error) {
	checked := map[int]bool{}
	for {
		prompt, err := AskAnswerPrompt(r.plan, r.cues, picks, r.question)
		if errors.Is(err, ErrNoLines) {
			return AskAnswer{Sources: []AskCitation{}}, nil
		}
		if err != nil {
			return AskAnswer{}, err
		}
		var unchecked []*models.MediaFile
		for _, src := range r.ready {
			if prompt.read[src.file.ID] && !checked[src.file.ID] {
				checked[src.file.ID] = true
				unchecked = append(unchecked, src.file)
			}
		}
		if len(unchecked) == 0 {
			r.offer(prompt)
			// The prompt holds every line it offers, so let the transcripts go
			// before the call, which can wait most of a minute. The playing
			// file's stays with the caller.
			r.cues = nil
			raw, err := r.s.askCall(ctx, r.plan, prompt)
			if err != nil {
				return AskAnswer{}, err
			}
			return prompt.ParseAsk(raw)
		}
		if err := r.dropStale(ctx, unchecked); err != nil {
			return AskAnswer{}, err
		}
	}
}

// dropStale forgets the lines of each of files whose source is no longer the one
// its stored transcript was read from, or is not known in the read time left.
func (r *askRun) dropStale(ctx context.Context, files []*models.MediaFile) error {
	languages := make(map[int]string, len(files))
	for _, f := range files {
		languages[f.ID] = r.plan.language
	}
	started := time.Now()
	current, _, err := r.s.cfg.Freshness.CurrentByLanguage(ctx, files, languages, r.stored, r.timeLeft)
	r.timeLeft -= time.Since(started)
	if err != nil {
		return err
	}
	for _, f := range files {
		if now, answered := current[f.ID]; !answered || !now.Equal(r.stored[f.ID]) {
			delete(r.cues, f.ID)
			r.dropped[f.ID] = true
		}
	}
	return nil
}

// offer records the earlier files a call's prompt was built from.
func (r *askRun) offer(prompt AskPrompt) {
	for id := range prompt.read {
		r.offered[id] = true
	}
}

// episodesRead counts the earlier episodes or parts offered to a call.
func (r *askRun) episodesRead() int {
	read := map[string]bool{}
	for _, src := range r.plan.earlier {
		if r.offered[src.file.ID] && !r.dropped[src.file.ID] {
			for _, id := range src.covers {
				read[id] = true
			}
		}
	}
	return len(read)
}

// log writes an Ask's one log line. It names the question's length, never its
// text, and nothing of the answer.
func (r *askRun) log(ctx context.Context, took time.Duration, err error) {
	attrs := []slog.Attr{
		slog.String("component", "dialogue"),
		slog.Int("question_length", utf8.RuneCountInString(r.question)),
		slog.String("route", r.route),
		slog.Duration("latency", took),
	}
	if err == nil {
		slog.LogAttrs(ctx, slog.LevelInfo, "dialogue ask answered", attrs...)
		return
	}
	attrs = append(attrs, slog.String("class", askClass(ctx, err)))
	if refused, ok := errors.AsType[*llm.HTTPError](err); ok {
		attrs = append(attrs, slog.Int("status", refused.StatusCode))
	}
	level := slog.LevelWarn
	if errors.Is(ctx.Err(), context.Canceled) {
		level = slog.LevelInfo // the viewer left
	}
	slog.LogAttrs(ctx, level, "dialogue ask ended without an answer", attrs...)
}

// fileIDs lists every file the plan reads.
func (p *AskPlan) fileIDs() []int {
	ids := []int{p.playing.file.ID}
	for _, src := range p.earlier {
		ids = append(ids, src.file.ID)
	}
	return ids
}

// askCall sends one prompt of an Ask and returns the reply. It takes one slot
// of the shared AI semaphore for the call alone, and before each HTTP attempt,
// retries included, the client asks the gate whether the settings still send
// where the call was pinned to and whether the library and the plan's files
// still allow the send. An Ask holds no claim and writes no row.
func (s *Service) askCall(ctx context.Context, plan AskPlan, prompt AskPrompt) (string, error) {
	release, err := s.cfg.Slots.Acquire(ctx, PriorityHigh)
	if err != nil {
		return "", err
	}
	defer release()
	cfg, err := s.cfg.Chat.TextConfig(ctx)
	if err != nil {
		return "", fmt.Errorf("read the AI text settings: %w", err)
	}
	ids := plan.fileIDs()
	gate := func(gctx context.Context) error {
		if err := s.stillSendsTo(ctx, cfg); err != nil {
			return err
		}
		return s.cfg.Consent.checkFiles(gctx, plan.library, ids)
	}
	cctx := llm.WithAttemptGate(llm.WithTextConfig(usage.WithFeature(ctx, usage.FeatureDialogueAsk), cfg), gate)
	return s.cfg.Chat.SystemUserChat(cctx, prompt.System, prompt.User)
}

// askLines are the lines of one file a search looks through: the cues at idx.
type askLines struct {
	fileID int
	cues   []dialogue.Cue
	idx    []int
}

// searchUnit is something a window is scored for holding.
type searchUnit struct {
	text   string
	weight float64
}

// searchUnits are what windows are scored by: each term, a phrase weighing
// twice a word, and the rune pairs of a Han or kana term, which share one
// word's weight, so a wording that differs from the term still ranks.
func searchUnits(terms []string) []searchUnit {
	var units []searchUnit
	for _, term := range terms {
		weight := 1.0
		if strings.Contains(term, " ") {
			weight = 2
		}
		units = append(units, searchUnit{term, weight})
		pairs := dialogue.RunePairs(term)
		if len(pairs) < 2 {
			continue
		}
		pairs = pairs[:min(len(pairs), askMaxPairs)]
		for _, pair := range pairs {
			units = append(units, searchUnit{pair, 1 / float64(len(pairs))})
		}
	}
	return units
}

// markLines marks each line of file with the units that start in it: bit u is
// units[u].
func markLines(file askLines, units []searchUnit) ([]uint64, error) {
	lines := make([]dialogue.Cue, len(file.idx))
	for j, i := range file.idx {
		lines[j] = file.cues[i]
	}
	marks := make([]uint64, len(lines))
	// MatchTerms takes 8 terms at once.
	for from := 0; from < len(units); from += 8 {
		var terms []string
		for _, unit := range units[from:min(from+8, len(units))] {
			terms = append(terms, unit.text)
		}
		held, err := dialogue.MatchTerms(lines, terms)
		if err != nil {
			return nil, fmt.Errorf("search the lines of file %d: %w", file.fileID, err)
		}
		for j, bits := range held {
			marks[j] |= uint64(bits) << from
		}
	}
	return marks, nil
}

// rankWindows returns the 60 s windows around the lines that hold a term, best
// first, and in the order of files among equals. A window scores by the units
// it holds, each weighted by how few lines hold it.
func rankWindows(files []askLines, terms []string) ([]AskPick, error) {
	units := searchUnits(terms)
	marks := make([][]uint64, len(files))
	holding := make([]int, len(units)) // the lines that hold each unit
	total := 0
	for f, file := range files {
		var err error
		if marks[f], err = markLines(file, units); err != nil {
			return nil, err
		}
		total += len(marks[f])
		for _, mark := range marks[f] {
			for u := range units {
				if mark&(1<<u) != 0 {
					holding[u]++
				}
			}
		}
	}

	type window struct {
		pick  AskPick
		score float64
	}
	var found []window
	for f, file := range files {
		start := func(j int) time.Duration { return file.cues[file.idx[j]].Start }
		for j, mark := range marks[f] {
			if mark == 0 {
				continue
			}
			from, to := j, j+1
			for from > 0 && start(from-1) >= start(j)-askWindowReach {
				from--
			}
			for to < len(file.idx) && start(to) < start(j)+askWindowReach {
				to++
			}
			var held uint64
			for _, m := range marks[f][from:to] {
				held |= m
			}
			score := 0.0
			for u, unit := range units {
				if held&(1<<u) != 0 {
					score += unit.weight * math.Log1p(float64(total)/float64(holding[u]))
				}
			}
			found = append(found, window{pick: AskPick{FileID: file.fileID, Cues: file.idx[from:to]}, score: score})
		}
	}
	slices.SortStableFunc(found, func(a, b window) int { return cmp.Compare(b.score, a.score) })
	out := make([]AskPick, len(found))
	for i, w := range found {
		out[i] = w.pick
	}
	return out, nil
}

// askWords splits text into the words a search can use: each Han or kana run as
// its rune pairs, since it has no word breaks, and other words of 3 runes or
// more.
func askWords(text string) []string {
	var out []string
	for _, word := range strings.Fields(dialogue.Normalize(text)) {
		if pairs := dialogue.RunePairs(word); len(pairs) > 0 {
			out = append(out, pairs...)
		} else if utf8.RuneCountInString(word) >= 3 {
			out = append(out, word)
		}
	}
	return out
}

// fallbackTerms picks what to search for when Call 1 named nothing: the words of
// the question, those the recent lines use least first and then the longest,
// filled up with the longest words the recent lines repeat.
func fallbackTerms(question, tail string) []string {
	used := map[string]int{}
	var repeated []string
	for _, word := range askWords(tail) {
		used[word]++
		if used[word] == 2 {
			repeated = append(repeated, word)
		}
	}
	longer := func(a, b string) int { return cmp.Compare(utf8.RuneCountInString(b), utf8.RuneCountInString(a)) }
	asked := askWords(question)
	slices.SortStableFunc(asked, func(a, b string) int { return cmp.Or(cmp.Compare(used[a], used[b]), longer(a, b)) })
	slices.SortStableFunc(repeated, longer)
	return keep(append(asked, repeated...), askMaxTerms, func(s string) (string, bool) { return s, true })
}
