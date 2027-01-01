package companion

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/Silo-Server/silo-server/internal/dialogue"
)

// checkPoint refuses a "So far" plan whose point is before MinSoFarPoint. The
// plan already holds the point rounded to pointStep and clamped to the file's
// duration, so a file shorter than two minutes never gets a recap.
func checkPoint(plan RecapPlan) error {
	if plan.kind == KindSoFar && plan.point < MinSoFarPoint {
		return ErrPointTooEarly
	}
	return nil
}

// soFarBullets writes the events of a "So far" recap: one call over every line
// of the playing file that ended by the plan's point. The call takes a slot
// ahead of digest and combining calls, since a viewer is waiting at the pause
// card.
func (s *Service) soFarBullets(ctx context.Context, claim *Claim, st settled) ([]Bullet, string, error) {
	file := st.plan.sources[0].File
	got, err := s.cfg.Transcripts.Transcript(ctx, file, st.plan.language)
	if err != nil {
		return nil, "", err
	}
	if got.Status != dialogue.FileReady {
		return nil, "", fmt.Errorf("transcript of file %d is %s, not ready", file.ID, got.Status)
	}
	prompt, err := SoFarPrompt(st.plan, got.Transcript.Cues)
	if err != nil {
		return nil, "", err
	}
	raw, model, err := s.call(ctx, st.plan, PriorityHigh, prompt, claim)
	if err != nil {
		return nil, "", err
	}
	bullets, err := prompt.ParseBullets(raw)
	return bullets, model, err
}

// showSoFar says which point sec shows. A stored exact point shows itself.
// Otherwise the nearest complete earlier point of the same file, language and
// fingerprint stands in under the exact point's own state, so a viewer pausing
// again sees something at once while the exact point is written. key carries
// the fingerprint of the settled inputs; with none, nothing stored can match.
func (s *Service) showSoFar(ctx context.Context, key RecapKey, sec *Section) error {
	point := time.Duration(key.PointSeconds) * time.Second
	if sec.State == SectionReady {
		sec.Point, sec.Exact = &point, true
		return nil
	}
	if key.Fingerprint == "" {
		return nil
	}
	row, ok, err := s.cfg.Store.NearestSoFar(ctx, key)
	if err != nil || !ok {
		return err
	}
	var bullets []Bullet
	if err := json.Unmarshal(row.Payload, &bullets); err != nil {
		return fmt.Errorf("decode stored so far recap %d: %w", row.ID, err)
	}
	earlier := time.Duration(row.PointSeconds) * time.Second
	sec.Bullets, sec.Point = bullets, &earlier
	return nil
}
