package companion

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	aitranslate "github.com/Silo-Server/silo-server/internal/ai/translate"
	"github.com/Silo-Server/silo-server/internal/dialogue"
)

// Translation is how the translation of a ready recap into the viewer's app
// language stands: not_started, preparing, ready or failed.
type Translation struct {
	State SectionState
	// Language is the app language the recap is translated into, as a
	// canonical translation tag.
	Language string
	// RetryAfter is what is left of a failed translation's cooldown.
	RetryAfter time.Duration
}

// translationTarget is the language the plan's recap is translated into for
// its viewer: the viewer's app language, canonicalized as AI translation
// canonicalizes a target. It is "" when the viewer has none, when no translation
// can be written into it (the en-XA pseudo-locale, a malformed tag), and when it
// is the recap's own language under dialogue.LanguageKey, so pt-BR on a pt
// recap pays nothing.
func (p RecapPlan) translationTarget() string {
	target := aitranslate.CanonicalTargetTag(p.appLanguage)
	if target == "" {
		return ""
	}
	want, err := dialogue.LanguageKey(target)
	if err != nil {
		return ""
	}
	have, err := dialogue.LanguageKey(p.language)
	if err != nil || have == want {
		return ""
	}
	return target
}

// showTranslation says, on sec, how the translation of the recap in row stands
// for the plan's viewer, and swaps in its text while it is ready. A viewer who
// asked for the original, or who needs no translation, sees the recap alone.
// The translation is read at the recap's current revision, so a recap rewritten
// since shows no old translation.
func (s *Service) showTranslation(ctx context.Context, plan RecapPlan, row Row, sec *Section) error {
	target := plan.translationTarget()
	if target == "" || plan.original {
		return nil
	}
	key := TranslationKey{RecapID: row.ID, Language: target, RecapRevision: row.Revision}
	got, err := s.cfg.Store.Read(ctx, key)
	if err != nil {
		return err
	}
	sec.translating = key
	sec.Translation = &Translation{State: SectionNotStarted, Language: target}
	switch got.State {
	case StateComplete:
		var bullets []Bullet
		if err := json.Unmarshal(got.Payload, &bullets); err != nil {
			return fmt.Errorf("decode stored translation of recap %d: %w", row.ID, err)
		}
		sec.Translation.State, sec.Bullets = SectionReady, bullets
	case StateWriting:
		sec.Translation.State, sec.RetryAfter = SectionPreparing, s.poll()
	case StateFailed:
		sec.Translation.State, sec.Translation.RetryAfter = SectionFailed, got.RetryIn
	}
	return nil
}

// requestTranslation starts the translation of the ready recap sec holds, in
// the same node queue as a recap, and answers sec with the translation
// preparing. When another run took the translation first, it answers what is
// stored.
func (s *Service) requestTranslation(ctx context.Context, st settled, sec Section) (Section, error) {
	select {
	case s.waiting <- struct{}{}:
	default:
		return Section{}, ErrQueueFull
	}
	claim, won, err := s.cfg.Store.Claim(ctx, sec.translating, s.cfg.Node)
	if err != nil || !won {
		<-s.waiting
		if err != nil {
			return Section{}, err
		}
		_, sec, err := s.stored(ctx, st)
		return sec, err
	}
	recap := sec.Bullets
	go func() {
		defer func() { <-s.waiting }()
		s.run(claim, func(ctx context.Context) error { return s.writeTranslation(ctx, claim, st.plan, recap) })
	}()
	sec.Translation.State, sec.RetryAfter = SectionPreparing, s.poll()
	return sec, nil
}

// writeTranslation translates recap into the plan's target in one provider call
// that takes a slot ahead of digest and combining calls. The translation
// replaces only the text of each bullet; the line a bullet cites and its time
// stay the recap's. A reply that is not one translated item per bullet is a
// failed call. The result is stored only while the recap is still at the
// revision it was translated from: after the recap was rewritten, or another
// run took the row, the write is refused and the claim is released, so the row
// does not stay writing for a recap that no longer exists.
func (s *Service) writeTranslation(ctx context.Context, claim *Claim, plan RecapPlan, recap []Bullet) error {
	prompt := newTranslationPrompt(plan.language, plan.translationTarget(), recap)
	raw, model, err := s.call(ctx, plan, PriorityHigh, prompt.Prompt, claim)
	if err != nil {
		return err
	}
	bullets, err := prompt.parse(raw)
	if err != nil {
		return err
	}
	payload, _ := json.Marshal(bullets) // bullets of strings, numbers and pointers to them always encode
	ok, err := claim.Complete(ctx, Result{Payload: payload, Model: model})
	if err != nil {
		return err
	}
	if !ok {
		return ErrClaimLost
	}
	return nil
}

const translateSystem = `You translate the bullets of a TV recap into %[1]s.
Translate each numbered bullet on its own, keeping its meaning and its past tense. Add nothing, drop nothing and merge nothing.
Spell every name exactly as the bullet spells it. Only when %[1]s uses another script than the bullet, write the name as it is usually written in %[1]s, or by its sound when it has no usual form; leave no name in the bullet's script.
Reply with one JSON object and nothing else: {"bullets":[{"ref":<number of the bullet>,"text":"<the translation>"}]}
Give exactly one item for each bullet, with the number of the bullet it translates.`

// translationPrompt is one call that translates the bullets of a recap.
type translationPrompt struct {
	Prompt
	source []Bullet
}

func newTranslationPrompt(from, to string, bullets []Bullet) translationPrompt {
	name := aitranslate.LanguageDisplayName(to)
	if name == "" {
		name = to
	}
	var user strings.Builder
	fmt.Fprintf(&user, "Bullets in %s:\n", aitranslate.LanguageDisplayName(from))
	for i, b := range bullets {
		fmt.Fprintf(&user, "[%d] %s\n", i+1, oneLine(b.Text))
	}
	return translationPrompt{
		Prompt: Prompt{System: fmt.Sprintf(translateSystem, name), User: user.String()},
		source: slices.Clone(bullets),
	}
}

// parse reads the reply to the prompt: one item for each bullet, each naming
// its bullet once and holding text of at most itemMaxChars. The reply supplies
// only that text; every other field of a translated bullet is the recap's.
func (p translationPrompt) parse(raw string) ([]Bullet, error) {
	items, err := readItems(raw, true)
	if err != nil {
		return nil, err
	}
	if len(items) != len(p.source) {
		return nil, fmt.Errorf("parse translation: %d usable items for %d bullets", len(items), len(p.source))
	}
	out := slices.Clone(p.source)
	seen := make([]bool, len(out))
	for _, it := range items {
		n, err := strconv.Atoi(it.cite)
		if err != nil || n < 1 || n > len(out) || seen[n-1] {
			return nil, fmt.Errorf("parse translation: item %q does not name one bullet once", it.cite)
		}
		seen[n-1] = true
		out[n-1].Text = it.text
	}
	return out, nil
}
