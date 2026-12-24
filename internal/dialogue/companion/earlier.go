package companion

import (
	"context"
	"encoding/json"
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
		events, err := s.storedDigest(ctx, page, st, src)
		if err != nil {
			return nil, err
		}
		item := EarlierItem{Episode: src.Episode, Events: events, Synopsis: src.Synopsis}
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

// storedDigest is the events of src's stored digest when its fingerprint matches
// the file's current inputs; nil when there is none, the file's transcript is
// not ready or the episode reads its synopsis.
func (s *Service) storedDigest(ctx context.Context, plan RecapPlan, st settled, src Source) ([]DigestEvent, error) {
	desc, ready := st.descriptors[src.File.ID]
	if !ready || src.SynopsisOnly {
		return nil, nil
	}
	fp, err := plan.DigestFingerprint(src.File.ID, desc)
	if err != nil {
		return nil, err
	}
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
