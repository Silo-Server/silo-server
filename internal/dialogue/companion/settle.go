package companion

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ErrNoText means a text source's transcript cannot be had (the file has no
// subtitles in the language, or its build failed) and the episode has no
// synopsis to stand in for it, so the recap has nothing to say about it.
var ErrNoText = errors.New("a source has no usable transcript and no synopsis")

// TranscriptStatus reads the state of transcripts without queueing any;
// *dialogue.Store is one.
type TranscriptStatus interface {
	Status(ctx context.Context, fileIDs []int, language string) (map[int]dialogue.Row, time.Time, error)
}

// TranscriptSources describes the sources of files as they are now;
// *dialogue.Lister is one.
type TranscriptSources interface {
	Current(ctx context.Context, files []*models.MediaFile, language string, stored map[int]dialogue.Source) (map[int]dialogue.Source, map[int]bool, error)
}

// settled is where the text sources of a plan stand.
type settled struct {
	// plan is the plan with each unusable text source reading its synopsis.
	plan RecapPlan
	// descriptors are the sources of the ready text sources, by file ID,
	// captured before their transcripts are read.
	descriptors map[int]dialogue.Source
	// pending are the text sources whose transcript is not ready yet.
	pending []*models.MediaFile
	// fellBack are the files whose episodes read their synopsis because the
	// transcript is unusable.
	fellBack []int
	// stuck is the first unusable file whose episode has no synopsis; zero
	// when none.
	stuck int
}

// known reports whether the plan's inputs are all settled, so a fingerprint
// exists.
func (s settled) known() bool { return len(s.pending) == 0 && s.stuck == 0 }

// fingerprint is the fingerprint of the settled plan, "" until known.
func (s settled) fingerprint() (string, error) {
	if !s.known() {
		return "", nil
	}
	return s.plan.Fingerprint(s.descriptors)
}

// settle reads where each text source of plan stands. An unusable one falls
// back to its episode's synopsis; with no synopsis the recap cannot be
// written (stuck). Reading and writing both go through it, so a read and the
// write it waits for fingerprint the same inputs.
func (s *Service) settle(ctx context.Context, plan RecapPlan) (settled, error) {
	out := settled{plan: plan, descriptors: map[int]dialogue.Source{}}
	var files []*models.MediaFile
	for _, src := range plan.sources {
		if !src.SynopsisOnly && !slices.ContainsFunc(files, func(f *models.MediaFile) bool { return f.ID == src.File.ID }) {
			files = append(files, src.File)
		}
	}
	if len(files) == 0 {
		return out, nil
	}
	ids := make([]int, len(files))
	for i, f := range files {
		ids[i] = f.ID
	}
	rows, now, err := s.cfg.Status.Status(ctx, ids, plan.language)
	if err != nil {
		return settled{}, err
	}
	stored := make(map[int]dialogue.Source, len(rows))
	for id, row := range rows {
		stored[id] = row.Source
	}
	current, unanswered, err := s.cfg.Sources.Current(ctx, files, plan.language, stored)
	if err != nil {
		return settled{}, err
	}
	for _, f := range files {
		row, found := rows[f.ID]
		// A read must send nothing and start nothing, so the sort is the one
		// Transcript decides by, without its queueing.
		switch dialogue.TranscriptReadiness(row, found, now, f, current[f.ID], unanswered[f.ID]) {
		case dialogue.TranscriptReady:
			out.descriptors[f.ID] = current[f.ID]
		case dialogue.TranscriptPending:
			out.pending = append(out.pending, f)
		case dialogue.TranscriptUnusable:
			out.plan = out.plan.withSynopsisOnly(f.ID)
			out.fellBack = append(out.fellBack, f.ID)
			if out.stuck == 0 && slices.ContainsFunc(out.plan.sources, func(src Source) bool {
				return src.File.ID == f.ID && src.Synopsis == ""
			}) {
				out.stuck = f.ID
			}
		}
	}
	return out, nil
}

// nudge asks the transcript service for each pending file, which queues a
// build that is missing. A full build queue answers dialogue.ErrBusy.
func (s *Service) nudge(ctx context.Context, pending []*models.MediaFile, language string) error {
	for _, f := range pending {
		if _, err := s.cfg.Transcripts.Transcript(ctx, f, language); err != nil {
			return err
		}
	}
	return nil
}

var errSettleTimeout = errors.New("the transcripts did not settle in time")

// awaitText waits, with no AI slot held, until every text source is ready or
// unusable, queueing the builds it finds missing. The wait ends with the
// settle timeout; the claim is renewed meanwhile by the caller's lease keeper.
func (s *Service) awaitText(ctx context.Context, plan RecapPlan) (settled, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, s.settleTimeout(), errSettleTimeout)
	defer cancel()
	for {
		st, err := s.settle(ctx, plan)
		if err != nil {
			return settled{}, s.cause(ctx, err)
		}
		if st.stuck != 0 {
			return settled{}, fmt.Errorf("file %d: %w", st.stuck, ErrNoText)
		}
		if len(st.pending) == 0 {
			return st, nil
		}
		// A full build queue is not a failure of this run: it asks again.
		if err := s.nudge(ctx, st.pending, plan.language); err != nil && !errors.Is(err, dialogue.ErrBusy) {
			return settled{}, s.cause(ctx, err)
		}
		if err := sleep(ctx, s.poll()); err != nil {
			return settled{}, s.cause(ctx, err)
		}
	}
}

// cause is the reason ctx ended when err is its ending, else err.
func (s *Service) cause(ctx context.Context, err error) error {
	if ctx.Err() != nil {
		return context.Cause(ctx)
	}
	return err
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}
