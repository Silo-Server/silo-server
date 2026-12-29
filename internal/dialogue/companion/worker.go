package companion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/ai/chatgpt"
	"github.com/Silo-Server/silo-server/internal/ai/llm"
	"github.com/Silo-Server/silo-server/internal/ai/usage"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	// maxWaiting is how many recaps one node holds at once, from the claim to
	// the write. The next is refused with ErrQueueFull.
	maxWaiting = 8
	// maxWaitingAsk is how many Asks one node holds at once, apart from the
	// recaps. The next is refused with ErrQueueFull.
	maxWaitingAsk = 8
	// defaultPoll is how often a run looks at the store while it waits.
	defaultPoll = 2 * time.Second
	// defaultSettleTimeout bounds a run's wait for transcripts. A build's
	// timeout is 6 minutes, so a transcript that is still not ready after this
	// is stuck.
	defaultSettleTimeout = 15 * time.Minute
	// releaseTimeout bounds giving a claim up once the run's own context ended.
	releaseTimeout = 10 * time.Second
)

// Chat is the AI text client; *llm.Client is one.
type Chat interface {
	SystemUserChat(ctx context.Context, system, user string) (string, error)
	TextConfig(ctx context.Context) (llm.Config, error)
}

// Config is what a Service reads and writes through.
type Config struct {
	// Node names this server in claims.
	Node string
	// Stop is closed when the server stops: a run outlives its request and ends
	// with the server.
	Stop        <-chan struct{}
	Store       *Store
	Status      TranscriptStatus
	Sources     TranscriptSources
	Transcripts Transcripts
	Chat        Chat
	Consent     Consent
	Slots       *Slots
	// Payloads and Freshness are what an Ask reads earlier transcripts and
	// checks them against their files through.
	Payloads  dialogue.PayloadReader
	Freshness TranscriptFreshness
	// Poll, RenewEvery and SettleTimeout default to 2 s, a third of ClaimLease
	// and 15 minutes; tests shorten them.
	Poll          time.Duration
	RenewEvery    time.Duration
	SettleTimeout time.Duration
}

// Service writes and reads "Previously on" and "Last season" recaps, and
// answers Asks.
type Service struct {
	cfg Config
	// waiting holds the recaps in hand, and asking the Asks.
	waiting, asking chan struct{}
	// digestReads is where an Ask reads stored digests: cfg.Store, or a test's
	// stand-in.
	digestReads digestReader
}

// NewService returns a Service over cfg.
func NewService(cfg Config) *Service {
	return &Service{
		cfg:     cfg,
		waiting: make(chan struct{}, maxWaiting), asking: make(chan struct{}, maxWaitingAsk),
		digestReads: cfg.Store,
	}
}

// stopped reports whether the server is stopping.
func (s *Service) stopped() bool {
	select {
	case <-s.cfg.Stop:
		return true
	default:
		return false
	}
}

// runContext is the context of one run, which ends when the server stops or the
// caller cancels it.
func (s *Service) runContext() (context.Context, context.CancelCauseFunc) {
	ctx, cancel := context.WithCancelCause(context.Background())
	go func() {
		select {
		case <-s.cfg.Stop:
			cancel(context.Canceled)
		case <-ctx.Done():
		}
	}()
	return ctx, cancel
}

func (s *Service) poll() time.Duration {
	if s.cfg.Poll > 0 {
		return s.cfg.Poll
	}
	return defaultPoll
}

func (s *Service) renewEvery() time.Duration {
	if s.cfg.RenewEvery > 0 {
		return s.cfg.RenewEvery
	}
	return ClaimLease / 3
}

func (s *Service) settleTimeout() time.Duration {
	if s.cfg.SettleTimeout > 0 {
		return s.cfg.SettleTimeout
	}
	return defaultSettleTimeout
}

// SectionState is a section as the API reports it.
type SectionState string

const (
	SectionNotStarted SectionState = "not_started"
	SectionPreparing  SectionState = "preparing"
	SectionReady      SectionState = "ready"
	SectionEmpty      SectionState = "empty"
	SectionFailed     SectionState = "failed"
	SectionOff        SectionState = "off"
)

// Range is the stretch of a season "Last season" recaps.
type Range struct {
	Season, FirstEpisode, LastEpisode int
}

// Section is one recap as a reader sees it.
type Section struct {
	State SectionState
	// Reason says why an empty section is empty.
	Reason EmptyReason
	// RetryAfter is what is left of a failure's cooldown, or how soon a
	// preparing section is worth asking again.
	RetryAfter time.Duration
	Language   string
	Bullets    []Bullet
	// Episodes are the episodes the bullets cite, by content ID.
	Episodes map[string]catalog.RecapEpisode
	// Range is set on a "Last season" section with sources.
	Range *Range
	// Point is the point of the "So far" recap Bullets hold, nil when a "So far"
	// section shows none. State is the state of the point asked for; Point is
	// earlier than it while a nearer stored point stands in.
	Point *time.Duration
	// Exact is true when Point is the point asked for.
	Exact bool
	// Translation says how the translation of a ready recap into the viewer's
	// app language stands; nil when the recap needs none. While it is ready,
	// Bullets hold the translated text.
	Translation *Translation
	// translating names the translation Translation reports on.
	translating TranslationKey
}

// Admit reports why a recap may not be written for library now: ErrLibraryOff,
// or ErrNoProvider when no text provider is set or the selected ChatGPT account
// cannot run; nil when it may.
func (s *Service) Admit(ctx context.Context, library int) error {
	open, err := s.cfg.Consent.LibraryOpen(ctx, library)
	if err != nil {
		return err
	}
	if !open {
		return ErrLibraryOff
	}
	cfg, err := s.cfg.Chat.TextConfig(ctx)
	switch {
	case accountStopped(err):
		return fmt.Errorf("%w: %w", ErrNoProvider, err)
	case err != nil:
		return fmt.Errorf("read the AI provider: %w", err)
	case !cfg.TextConfigured():
		return ErrNoProvider
	}
	return nil
}

// accountStopped reports an error that names a selected ChatGPT account which
// cannot run now: usage-paused, signed out or ineligible.
func accountStopped(err error) bool {
	return errors.Is(err, chatgpt.ErrUsageLimited) || errors.Is(err, chatgpt.ErrSignInRequired) || errors.Is(err, chatgpt.ErrPlanIneligible)
}

// ProviderState says whether the server has an AI text provider.
type ProviderState string

const (
	// ProviderNone means no text provider is selected, so no recap sends
	// subtitle text anywhere.
	ProviderNone ProviderState = "none"
	// ProviderSet means a text provider is selected. A selected ChatGPT account
	// that is usage-paused, needs sign-in or is plan-ineligible counts: recaps
	// send again once it works.
	ProviderSet ProviderState = "set"
	// ProviderUnknown means the provider settings could not be read, so the
	// server cannot say whether a provider is selected.
	ProviderUnknown ProviderState = "unknown"
)

// Provider is what the server knows of its AI text provider.
type Provider struct {
	State ProviderState
	// Usable is true when a recap can be written now: the provider is set and
	// working.
	Usable bool
}

// Provider reads the text provider once. Only a successful read says none; a
// read error says unknown, except the errors that name a selected ChatGPT
// account (paused, signed out or ineligible), which say set.
func (s *Service) Provider(ctx context.Context) Provider {
	cfg, err := s.cfg.Chat.TextConfig(ctx)
	switch {
	case err == nil && cfg.TextConfigured():
		return Provider{State: ProviderSet, Usable: true}
	case err == nil:
		return Provider{State: ProviderNone}
	case accountStopped(err):
		return Provider{State: ProviderSet}
	default:
		return Provider{State: ProviderUnknown}
	}
}

// Read answers the section of plan for a viewer. It reads only: it queues no
// transcript, sends nothing and claims nothing. A library that is off or not
// opted in, or a server Admit finds no provider on, reads off and keeps its
// rows. A "So far" point that is too early is ErrPointTooEarly either way.
func (s *Service) Read(ctx context.Context, plan RecapPlan) (Section, error) {
	if err := checkPoint(plan); err != nil {
		return Section{}, err
	}
	if err := s.Admit(ctx, plan.library); err != nil {
		if errors.Is(err, ErrLibraryOff) || errors.Is(err, ErrNoProvider) {
			return Section{State: SectionOff, Language: plan.language}, nil
		}
		return Section{}, err
	}
	if len(plan.sources) == 0 {
		return Section{State: SectionEmpty, Reason: plan.reason, Language: plan.language}, nil
	}
	st, err := s.settle(ctx, plan)
	if err != nil {
		return Section{}, err
	}
	_, sec, err := s.stored(ctx, st)
	return sec, err
}

// stored reads the row of the settled plan and says what it shows. The key
// carries the fingerprint once the inputs are settled; before that, only a
// claim or a failure shows, never a complete row.
func (s *Service) stored(ctx context.Context, st settled) (RecapKey, Section, error) {
	key := st.plan.RecapKey()
	fp, err := st.fingerprint()
	if err != nil {
		return key, Section{}, err
	}
	key.Fingerprint = fp
	row, err := s.cfg.Store.Read(ctx, key)
	if err != nil {
		return key, Section{}, err
	}
	sec := Section{Language: st.plan.language}
	switch row.State {
	case StateComplete:
		var bullets []Bullet
		if err := json.Unmarshal(row.Payload, &bullets); err != nil {
			return key, Section{}, fmt.Errorf("decode stored recap %d: %w", row.ID, err)
		}
		sec.State, sec.Bullets, sec.Episodes = SectionReady, bullets, episodesOf(st.plan)
		if err := s.showTranslation(ctx, st.plan, row, &sec); err != nil {
			return key, Section{}, err
		}
	case StateWriting:
		sec.State, sec.RetryAfter = SectionPreparing, s.poll()
	case StateFailed:
		sec.State, sec.RetryAfter = SectionFailed, row.RetryIn
	default:
		sec.State = SectionNotStarted
	}
	if st.plan.kind == KindLastSeason {
		first, last := st.plan.sources[0].Episode, st.plan.sources[len(st.plan.sources)-1].Episode
		sec.Range = &Range{Season: first.Season, FirstEpisode: first.Number, LastEpisode: last.Number}
	}
	if st.plan.kind == KindSoFar {
		err = s.showSoFar(ctx, key, &sec)
	}
	return key, sec, err
}

func episodesOf(plan RecapPlan) map[string]catalog.RecapEpisode {
	out := make(map[string]catalog.RecapEpisode, len(plan.sources))
	for _, src := range plan.sources {
		out[src.Episode.ContentID] = src.Episode
	}
	return out
}

// Age is how long ago at was by the database's clock, so that a node whose
// clock is wrong judges it as every node does.
func (s *Service) Age(ctx context.Context, at time.Time) (time.Duration, error) {
	return s.cfg.Store.Age(ctx, at)
}

// Request answers the section of plan and, when no run holds or has just
// failed it and no current row exists, starts one. A stored match spends
// nothing. It returns ErrLibraryOff and ErrNoProvider before any work, and
// ErrQueueFull or dialogue.ErrBusy when this node cannot take the recap now.
func (s *Service) Request(ctx context.Context, plan RecapPlan) (Section, error) {
	if err := s.Admit(ctx, plan.library); err != nil {
		return Section{}, err
	}
	if err := checkPoint(plan); err != nil {
		return Section{}, err
	}
	if len(plan.sources) == 0 {
		return Section{State: SectionEmpty, Reason: plan.reason, Language: plan.language}, nil
	}
	st, err := s.settle(ctx, plan)
	if err != nil {
		return Section{}, err
	}
	key, sec, err := s.stored(ctx, st)
	if err == nil && sec.State == SectionReady && sec.Translation != nil && sec.Translation.State == SectionNotStarted {
		return s.requestTranslation(ctx, st, sec)
	}
	if err != nil || sec.State != SectionNotStarted {
		return sec, err
	}

	select {
	case s.waiting <- struct{}{}:
	default:
		return Section{}, ErrQueueFull
	}
	claim, won, err := s.cfg.Store.Claim(ctx, key, s.cfg.Node)
	if err != nil || !won {
		<-s.waiting
		if err != nil {
			return Section{}, err
		}
		// Another run took it between the read and the claim.
		_, sec, err := s.stored(ctx, st)
		return sec, err
	}
	// The first queueing happens here, so a full build queue answers this
	// request, not a run no caller is waiting on.
	if err := s.nudge(ctx, st.pending, plan.language); err != nil {
		s.giveUp(claim)
		<-s.waiting
		return Section{}, err
	}
	go func() {
		defer func() { <-s.waiting }()
		s.run(claim, func(ctx context.Context) error { return s.write(ctx, claim, plan) })
	}()
	return Section{State: SectionPreparing, RetryAfter: s.poll(), Language: plan.language}, nil
}

// giveUp releases a claim without a failure, after its caller's context may
// have ended.
func (s *Service) giveUp(claim *Claim) {
	ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
	defer cancel()
	if err := claim.Release(ctx); err != nil {
		slog.WarnContext(ctx, "release recap claim", "component", "dialogue", "error", err)
	}
}

// finish ends a claim by how its run ended: a consent stop, a lost claim or
// the server shutting down releases it with no cooldown, any other error
// records a failure and starts the cooldown.
func (s *Service) finish(claim *Claim, err error) {
	switch {
	case err == nil:
	case stoppedByConsent(err) || s.stopped():
		slog.Info("recap stopped", "component", "dialogue", "reason", err)
		s.giveUp(claim)
	default:
		ctx, cancel := context.WithTimeout(context.Background(), releaseTimeout)
		defer cancel()
		slog.WarnContext(ctx, "recap failed", "component", "dialogue", "error", err)
		if _, ferr := claim.Fail(ctx, err); ferr != nil {
			slog.WarnContext(ctx, "record recap failure", "component", "dialogue", "error", ferr)
		}
	}
}

// run does one write under claim, a recap's or a translation's, renewing the
// claim while it runs and ending it by how the write ended. It holds no AI slot
// except inside a provider call.
func (s *Service) run(claim *Claim, write func(ctx context.Context) error) {
	base, end := s.runContext()
	defer end(nil)
	ctx, stop := s.keepLease(base, claim)
	defer stop()
	err := write(ctx)
	if ctx.Err() != nil && !errors.Is(err, ErrClaimLost) {
		if cause := context.Cause(ctx); errors.Is(cause, ErrClaimLost) {
			err = cause
		}
	}
	s.finish(claim, err)
}

// keepLease renews claim every renewEvery until stop is called, and ends the
// returned context with ErrClaimLost when another run has taken the claim.
func (s *Service) keepLease(parent context.Context, claim *Claim) (context.Context, func()) {
	ctx, cancel := context.WithCancelCause(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		t := time.NewTicker(s.renewEvery())
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
			ok, err := claim.Renew(ctx)
			switch {
			case ctx.Err() != nil:
				return
			case err != nil:
				// The next tick, or the gate before a send, finds out whether
				// the lease held.
				slog.WarnContext(ctx, "renew recap claim", "component", "dialogue", "error", err)
			case !ok:
				cancel(ErrClaimLost)
				return
			}
		}
	}()
	return ctx, func() {
		cancel(nil)
		<-done
	}
}

// write is the run: wait for transcripts, digest each text source, combine.
func (s *Service) write(ctx context.Context, claim *Claim, plan RecapPlan) error {
	st, err := s.awaitText(ctx, plan)
	if err != nil {
		return err
	}
	fp, err := st.fingerprint()
	if err != nil {
		return err
	}
	if len(st.fellBack) > 0 {
		slog.InfoContext(ctx, "recap reads synopses for unusable transcripts", "component", "dialogue", "files", st.fellBack)
	}
	var (
		bullets []Bullet
		model   string
	)
	if st.plan.kind == KindSoFar {
		bullets, model, err = s.soFarBullets(ctx, claim, st)
	} else {
		bullets, model, err = s.combinedBullets(ctx, claim, st)
	}
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(bullets)
	ok, err := claim.Complete(ctx, Result{Fingerprint: fp, Payload: payload, Model: model})
	if err != nil {
		return err
	}
	if !ok {
		return ErrClaimLost
	}
	return nil
}

// combinedBullets writes the bullets of a "Previously on" or "Last season"
// recap: one digest per text source, then one combining call over them.
func (s *Service) combinedBullets(ctx context.Context, claim *Claim, st settled) ([]Bullet, string, error) {
	digests, err := s.digests(ctx, claim, st)
	if err != nil {
		return nil, "", err
	}
	prompt, err := CombinePrompt(st.plan, digests)
	if err != nil {
		return nil, "", err
	}
	raw, model, err := s.call(ctx, st.plan, PriorityLow, prompt, claim)
	if err != nil {
		return nil, "", err
	}
	bullets, err := prompt.ParseBullets(raw)
	return bullets, model, err
}

// digestRun is what the digests of one recap share.
type digestRun struct {
	st    settled
	recap *Claim
	// pinned is the provider the recap set out with. A digest that gets its slot
	// after the admin changed the destination sends to neither.
	pinned llm.Config
	// stop ends every digest of the recap, for the first fault among them.
	stop context.CancelCauseFunc
}

// digests returns the events of each text source of st, by file ID. It reads the
// sources side by side, and the AI slots bound how many calls run at once. The
// first fault ends the others and is the one returned.
func (s *Service) digests(ctx context.Context, claim *Claim, st settled) (map[int][]DigestEvent, error) {
	pinned, err := s.cfg.Chat.TextConfig(ctx)
	if err != nil {
		return nil, s.cause(ctx, err)
	}
	ctx, stop := context.WithCancelCause(ctx)
	defer stop(nil)
	run := digestRun{st: st, recap: claim, pinned: pinned, stop: stop}
	var (
		mu  sync.Mutex
		wg  sync.WaitGroup
		out = map[int][]DigestEvent{}
	)
	started := map[int]bool{}
	for _, src := range st.plan.sources {
		if src.SynopsisOnly || started[src.File.ID] {
			continue
		}
		started[src.File.ID] = true
		wg.Go(func() {
			events, err := s.digest(ctx, run, src.File)
			if err != nil {
				stop(err)
				return
			}
			mu.Lock()
			defer mu.Unlock()
			out[src.File.ID] = events
		})
	}
	wg.Wait()
	if ctx.Err() != nil {
		return nil, context.Cause(ctx)
	}
	return out, nil
}

// errDigestLost means another run took a digest's claim over; the digest is
// theirs now, and this run waits for it.
var errDigestLost = errors.New("this run no longer holds the digest's claim")

// digest returns the events of one text source: the stored digest while its
// fingerprint matches, else one written under its own claim, else the one
// another run is writing.
func (s *Service) digest(ctx context.Context, run digestRun, file *models.MediaFile) ([]DigestEvent, error) {
	fp, err := run.st.plan.DigestFingerprint(file.ID, run.st.descriptors[file.ID])
	if err != nil {
		return nil, err
	}
	key := DigestKey{MediaFileID: file.ID, Language: run.st.plan.language, Fingerprint: fp}
	for {
		row, err := s.cfg.Store.Read(ctx, key)
		if err != nil {
			return nil, err
		}
		switch row.State {
		case StateComplete:
			var events []DigestEvent
			if err := json.Unmarshal(row.Payload, &events); err != nil {
				return nil, fmt.Errorf("decode stored digest of file %d: %w", file.ID, err)
			}
			return events, nil
		case StateFailed:
			return nil, fmt.Errorf("digest of file %d failed and waits out its cooldown", file.ID)
		case StateNotStarted:
			claim, won, err := s.claimDigest(ctx, key)
			if err != nil {
				return nil, err
			}
			if won {
				events, err := s.writeDigest(ctx, run, claim, file, fp)
				if !errors.Is(err, errDigestLost) {
					return events, err
				}
			}
		}
		if err := sleep(ctx, s.poll()); err != nil {
			return nil, s.cause(ctx, err)
		}
	}
}

// claimDigest claims key's row for this run. The claim outlives ctx: one cut
// short after it was committed would hold the row until its lease ended. A row
// won as ctx ended is released.
func (s *Service) claimDigest(ctx context.Context, key DigestKey) (*Claim, bool, error) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), releaseTimeout)
	defer cancel()
	claim, won, err := s.cfg.Store.Claim(cctx, key, s.cfg.Node)
	if ctx.Err() == nil {
		return claim, won, err
	}
	if won {
		s.giveUp(claim)
	}
	return nil, false, context.Cause(ctx)
}

// writeDigest writes the digest of file, fingerprint fp, under claim. It ends
// the claim itself unless it wrote: a digest this run lost to another is
// errDigestLost, and any other fault releases or fails the claim as the
// recap's own would. When ctx has ended, the fault is the recap's or another
// digest's, so the claim is released with no cooldown.
func (s *Service) writeDigest(ctx context.Context, run digestRun, claim *Claim, file *models.MediaFile, fp string) ([]DigestEvent, error) {
	dctx, stop := s.keepLease(ctx, claim)
	defer stop()
	events, model, release, err := s.digestEvents(dctx, run, claim, file)
	// Held until a fault has stopped the others, so none takes the slot and sends.
	defer release()
	if err == nil {
		payload, _ := json.Marshal(events)
		var wrote bool
		if wrote, err = claim.Complete(dctx, Result{Fingerprint: fp, Payload: payload, Model: model}); err == nil && !wrote {
			err = errDigestLost
		}
	}
	if err == nil {
		return events, nil
	}
	if ctx.Err() != nil {
		s.giveUp(claim)
		return nil, context.Cause(ctx)
	}
	if errors.Is(err, errDigestLost) || errors.Is(context.Cause(dctx), ErrClaimLost) {
		return nil, errDigestLost
	}
	run.stop(err)
	s.finish(claim, err)
	return nil, err
}

// digestEvents reads the transcript of file and asks the model for its events.
// A transcript with no line to offer has no event, and costs no call. release
// gives back the AI slot the call took, and is never nil.
func (s *Service) digestEvents(ctx context.Context, run digestRun, claim *Claim, file *models.MediaFile) (events []DigestEvent, model string, release func(), err error) {
	release = func() {}
	plan := run.st.plan
	got, err := s.cfg.Transcripts.Transcript(ctx, file, plan.language)
	if err != nil {
		return nil, "", release, err
	}
	if got.Status != dialogue.FileReady {
		return nil, "", release, fmt.Errorf("transcript of file %d is %s, not ready", file.ID, got.Status)
	}
	prompt, err := DigestPrompt(plan, file.ID, got.Transcript.Cues)
	if errors.Is(err, ErrNoLines) {
		return []DigestEvent{}, "", release, nil
	}
	if err != nil {
		return nil, "", release, err
	}
	slot, err := s.cfg.Slots.Acquire(ctx, PriorityLow)
	if err != nil {
		return nil, "", release, s.cause(ctx, err)
	}
	release = slot
	// The live settings, for a key rotated since; another destination ends the recap.
	cfg, err := s.cfg.Chat.TextConfig(ctx)
	if err != nil {
		return nil, "", release, s.cause(ctx, err)
	}
	if !sameDestination(run.pinned, cfg) {
		return nil, "", release, ErrProviderChanged
	}
	raw, model, err := s.send(ctx, cfg, plan, prompt, run.recap, claim)
	if err != nil {
		return nil, "", release, err
	}
	events, err = prompt.ParseDigest(raw)
	return events, model, release, err
}

// call sends one prompt to the provider the live settings name once it has a
// slot, and returns the reply and the model that wrote it. It takes one slot of
// the shared AI semaphore for the call alone.
func (s *Service) call(ctx context.Context, plan RecapPlan, p Priority, prompt Prompt, claims ...*Claim) (string, string, error) {
	release, err := s.cfg.Slots.Acquire(ctx, p)
	if err != nil {
		return "", "", s.cause(ctx, err)
	}
	defer release()
	cfg, err := s.cfg.Chat.TextConfig(ctx)
	if err != nil {
		return "", "", s.cause(ctx, err)
	}
	return s.send(ctx, cfg, plan, prompt, claims...)
}

// send sends one prompt to the provider of cfg for a caller that holds a slot.
// Before each HTTP attempt, retries included, the client asks the gate whether
// this run still holds its claims and whether the library, the provider the
// call is pinned to and the source files still allow the send.
func (s *Service) send(ctx context.Context, cfg llm.Config, plan RecapPlan, prompt Prompt, claims ...*Claim) (string, string, error) {
	gate := func(gctx context.Context) error {
		for i, c := range claims {
			ok, err := c.Renew(gctx)
			if err != nil {
				return err
			}
			if !ok {
				if i == 0 {
					return ErrClaimLost
				}
				return errDigestLost
			}
		}
		if err := s.stillSendsTo(ctx, cfg); err != nil {
			return err
		}
		return s.cfg.Consent.Check(gctx, plan)
	}
	cctx := llm.WithAttemptGate(llm.WithTextConfig(usage.WithFeature(ctx, usage.FeatureDialogueRecap), cfg), gate)
	raw, err := s.cfg.Chat.SystemUserChat(cctx, prompt.System, prompt.User)
	if err != nil {
		return "", "", s.cause(ctx, err)
	}
	return raw, cfg.ChatModel, nil
}

// stillSendsTo reports why a call pinned to pinned may no longer send: nil while
// the live settings still name that destination. ctx is the run's, not the
// gate's, which carries the pinned settings and would only answer with them.
func (s *Service) stillSendsTo(ctx context.Context, pinned llm.Config) error {
	live, err := s.cfg.Chat.TextConfig(ctx)
	if err != nil {
		return err
	}
	if !live.TextConfigured() {
		return ErrNoProvider
	}
	if !sameDestination(pinned, live) {
		return ErrProviderChanged
	}
	return nil
}
