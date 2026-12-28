package companion

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// Place is where a page of earlier episodes stops: the next page holds the
// episodes shown before it.
type Place struct {
	Season int `json:"season"`
	Number int `json:"number"`
}

func (p Place) before(e catalog.RecapEpisode) bool {
	return posOf(e).before(position{season: p.Season, number: p.Number})
}

// EarlierItem is one earlier episode: what happened in it when a digest says
// so, else its synopsis.
type EarlierItem struct {
	Episode  catalog.RecapEpisode
	Events   []DigestEvent
	Synopsis string
	// Translation says how the translation of Events into the viewer's app
	// language stands; nil when they need none. While it is ready, Events hold
	// the translated text.
	Translation *Translation
	// translating names the translation Translation reports on.
	translating DigestTranslationKey
}

// Bullets are the events as a recap shows them, each naming the episode.
func (i EarlierItem) Bullets() []Bullet {
	out := make([]Bullet, len(i.Events))
	for n, ev := range i.Events {
		out[n] = Bullet{Text: ev.Text, EpisodeID: &i.Episode.ContentID, Line: &ev.Line, StartMS: &ev.StartMS, LineText: &ev.LineText}
	}
	return out
}

// Earlier lists up to want of the plan's episodes, newest first, that have
// something to show: the events of a stored digest whose fingerprint matches
// the file's current inputs, else the episode's synopsis. before, when set,
// skips the episodes shown at or after it. It reads only: it queues no
// transcript and sends nothing. A library that is off or not opted in lists
// nothing.
func (s *Service) Earlier(ctx context.Context, plan RecapPlan, before *Place, want int) ([]EarlierItem, error) {
	open, err := s.cfg.Consent.LibraryOpen(ctx, plan.library)
	if err != nil {
		return nil, err
	}
	if !open || len(plan.sources) == 0 || want <= 0 {
		return nil, nil
	}
	left := plan.sources
	if before != nil {
		left = slices.DeleteFunc(slices.Clone(left), func(src Source) bool { return !before.before(src.Episode) })
	}
	// Settling a source can stat its sidecars, so it goes a page at a time from
	// the newest: a season of a thousand episodes reads the few it shows.
	var out []EarlierItem
	for len(left) > 0 && len(out) < want {
		start := max(len(left)-want, 0)
		page := plan
		page.sources, left = left[start:], left[:start]
		items, err := s.earlierItems(ctx, page)
		if err != nil {
			return nil, err
		}
		out = append(out, items[:min(len(items), want-len(out))]...)
	}
	return out, nil
}

// earlierItems lists the episodes of page that have something to show, newest
// first.
func (s *Service) earlierItems(ctx context.Context, page RecapPlan) ([]EarlierItem, error) {
	st, err := s.settle(ctx, page)
	if err != nil {
		return nil, err
	}
	var out []EarlierItem
	for _, src := range slices.Backward(page.sources) {
		item, err := s.earlierItem(ctx, page, st, src)
		if err != nil {
			return nil, err
		}
		if len(item.Events) == 0 && item.Synopsis == "" {
			continue
		}
		if len(item.Events) > 0 {
			item.Synopsis = ""
		}
		out = append(out, item)
	}
	return out, nil
}

// earlierItem is what plan's viewer sees of src: its stored digest, translated
// when the plan names an app language that needs it, beside its synopsis.
func (s *Service) earlierItem(ctx context.Context, plan RecapPlan, st settled, src Source) (EarlierItem, error) {
	item := EarlierItem{Episode: src.Episode, Synopsis: src.Synopsis}
	desc, ready := st.descriptors[src.File.ID]
	if !ready || src.SynopsisOnly {
		return item, nil
	}
	fp, err := plan.DigestFingerprint(src.File.ID, desc)
	if err != nil {
		return EarlierItem{}, err
	}
	if item.Events, err = s.storedDigest(ctx, plan, src, fp); err != nil || len(item.Events) == 0 {
		return item, err
	}
	target := plan.translationTarget()
	if target == "" || plan.original {
		return item, nil
	}
	item.translating = DigestTranslationKey{MediaFileID: src.File.ID, Language: plan.language, Target: target, Fingerprint: fp}
	row, err := s.cfg.Store.Read(ctx, item.translating)
	if err != nil {
		return EarlierItem{}, err
	}
	item.Translation = &Translation{State: SectionNotStarted, Language: target}
	switch row.State {
	case StateComplete:
		var events []DigestEvent
		if err := json.Unmarshal(row.Payload, &events); err != nil {
			return EarlierItem{}, fmt.Errorf("decode stored translation of the digest of file %d: %w", src.File.ID, err)
		}
		item.Translation.State, item.Events = SectionReady, events
	case StateWriting:
		item.Translation.State = SectionPreparing
	case StateFailed:
		item.Translation.State, item.Translation.RetryAfter = SectionFailed, row.RetryIn
	}
	return item, nil
}

// ErrNoEpisode means the plan does not read the episode a request names.
var ErrNoEpisode = errors.New("the recap does not cover the episode")

// RequestEpisode answers what plan's viewer sees of episode and, when its digest
// is stored in another language than theirs and no run holds or has just failed
// its translation, starts one: one provider call per digest and app language.
// It writes no digest. It returns ErrLibraryOff and ErrNoProvider before any
// work, ErrNoEpisode for an episode the plan does not read, and ErrQueueFull when
// this node cannot take the translation now.
func (s *Service) RequestEpisode(ctx context.Context, plan RecapPlan, episode string) (EarlierItem, error) {
	if err := s.Admit(ctx, plan.library); err != nil {
		return EarlierItem{}, err
	}
	i := slices.IndexFunc(plan.sources, func(src Source) bool { return src.Episode.ContentID == episode })
	if i < 0 {
		return EarlierItem{}, ErrNoEpisode
	}
	plan.sources = plan.sources[i : i+1]
	read := func() (EarlierItem, error) {
		st, err := s.settle(ctx, plan)
		if err != nil {
			return EarlierItem{}, err
		}
		return s.earlierItem(ctx, plan, st, plan.sources[0])
	}
	item, err := read()
	if err != nil || item.Translation == nil || item.Translation.State != SectionNotStarted {
		return item, err
	}
	select {
	case s.waiting <- struct{}{}:
	default:
		return EarlierItem{}, ErrQueueFull
	}
	claim, won, err := s.cfg.Store.Claim(ctx, item.translating, s.cfg.Node)
	if err != nil || !won {
		<-s.waiting
		if err != nil {
			return EarlierItem{}, err
		}
		return read()
	}
	events := item.Events
	go func() {
		defer func() { <-s.waiting }()
		s.run(claim, func(ctx context.Context) error { return s.writeDigestTranslation(ctx, claim, plan, events) })
	}()
	item.Translation.State = SectionPreparing
	return item, nil
}

// writeDigestTranslation translates events as writeTranslation does a recap: one
// call that replaces only their text, stored only while the digest is still the
// one it was translated from.
func (s *Service) writeDigestTranslation(ctx context.Context, claim *Claim, plan RecapPlan, events []DigestEvent) error {
	bullets := make([]Bullet, len(events))
	for i, ev := range events {
		bullets[i].Text = ev.Text
	}
	prompt := newTranslationPrompt(plan.language, plan.translationTarget(), bullets)
	raw, model, err := s.call(ctx, plan, PriorityHigh, prompt.Prompt, claim)
	if err != nil {
		return err
	}
	if bullets, err = prompt.parse(raw); err != nil {
		return err
	}
	out := slices.Clone(events)
	for i := range out {
		out[i].Text = bullets[i].Text
	}
	payload, _ := json.Marshal(out)
	ok, err := claim.Complete(ctx, Result{Payload: payload, Model: model})
	if err == nil && !ok {
		return ErrClaimLost
	}
	return err
}

// storedDigest is the events of src's stored digest of fingerprint fp; nil when
// there is none.
func (s *Service) storedDigest(ctx context.Context, plan RecapPlan, src Source, fp string) ([]DigestEvent, error) {
	row, err := s.cfg.Store.Read(ctx, DigestKey{MediaFileID: src.File.ID, Language: plan.language, Fingerprint: fp})
	if err != nil || row.State != StateComplete {
		return nil, err
	}
	var events []DigestEvent
	if err := json.Unmarshal(row.Payload, &events); err != nil {
		return nil, fmt.Errorf("decode stored digest of file %d: %w", src.File.ID, err)
	}
	return events, nil
}
