package tv

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
)

// Only the transaction holding the owner's channel row may write its
// programs. Recheck every selected file against the playback policy here,
// including an on-air file the edited rule no longer selects.
func (r *Repository) writePersonalSchedule(ctx context.Context, v viewer, id string, next []Program, now time.Time) (bool, error) {
	files := make(map[int]bool)
	var ids []int
	var slots []Slot
	for _, p := range next {
		file := *p.FileID
		if !files[file] {
			files[file] = true
			ids = append(ids, file)
			slots = append(slots, p.Slot())
		}
	}
	if err := r.lockPresentFiles(ctx, slots); err != nil {
		return false, err
	}
	playable, err := r.playableFileIDs(ctx, v.filter, ids)
	if err != nil {
		return false, err
	}
	if len(playable) != len(ids) {
		return false, errFilesChanged
	}
	stored, err := queryAll(ctx, r.db, scanPersonalProgram, `
		SELECT `+personalProgramColumns+` FROM tv_personal_programs WHERE channel_id=$1 AND end_at>$2 ORDER BY start_at`, id, now)
	if err != nil {
		return false, err
	}

	// Preserve ids across an extension and an in-place label correction.
	// A different airing at the same time gets a new opaque id.
	at := make(map[int64]int, len(next))
	for i, p := range next {
		at[p.StartAt.Unix()] = i
	}
	keep := make([]bool, len(next))
	var remove []string
	var deadline time.Time
	for _, p := range stored {
		if i, ok := at[p.StartAt.Unix()]; ok && sameSlot(p.Slot(), next[i].Slot()) {
			next[i].ID = p.ID
			if personalLabelsMatch(p, next[i]) {
				keep[i] = true
				continue
			}
		}
		if deadline.IsZero() && p.StartAt.After(now) {
			deadline = p.StartAt
		}
		remove = append(remove, p.ID)
	}
	var add []Program
	for i, p := range next {
		if keep[i] {
			continue
		}
		if p.ID == "" {
			p.ID = PersonalProgramPrefix + newProgramID()
		}
		add = append(add, p)
	}
	if err := exec(ctx, r.db, `
		DELETE FROM tv_personal_programs WHERE channel_id=$1 AND (
			id=ANY($2::text[]) OR end_at<=$3 OR start_at<=(
				SELECT start_at FROM tv_personal_programs WHERE channel_id=$1 AND end_at<=$4
				ORDER BY start_at DESC OFFSET $5 LIMIT 1))`, id, remove, WindowAt(now).Start, now, personalSlots); err != nil {
		return false, err
	}
	if len(add) > 0 {
		if err := r.insertPersonalPrograms(ctx, add); err != nil {
			return false, err
		}
	}
	if !deadline.IsZero() {
		expired, err := queryOne(ctx, r.db, pgx.RowTo[bool], `SELECT clock_timestamp()>=$1`, deadline)
		if err != nil {
			return false, err
		}
		if expired {
			return false, errSlotStarted
		}
	}
	// Refilling a hole matters even if the later slots remain unchanged.
	// Extending only the far edge of the guide does not.
	filled := len(add) > 0 && (len(stored) == 0 || add[0].StartAt.Before(stored[len(stored)-1].EndAt))
	return len(remove) > 0 || filled, nil
}

func personalLabelsMatch(a, b Program) bool {
	return sameLabels(a, &Candidate{Title: b.Title, Subtitle: b.Subtitle, Rating: b.Rating, Categories: b.Categories,
		SeasonNumber: b.SeasonNumber, EpisodeNumber: b.EpisodeNumber})
}

func (r *Repository) insertPersonalPrograms(ctx context.Context, programs []Program) error {
	tx, ok := r.db.(pgx.Tx)
	if !ok {
		return errors.New("tv: private schedule writes require a transaction")
	}
	_, err := tx.CopyFrom(ctx, pgx.Identifier{"tv_personal_programs"},
		[]string{"id", "channel_id", "start_at", "end_at", "title", "subtitle", "season_number", "episode_number",
			"categories", "rating", "origin", "file_id", "turn_round", "turn_place"},
		pgx.CopyFromSlice(len(programs), func(i int) ([]any, error) {
			p := programs[i]
			return []any{p.ID, p.ChannelID, p.StartAt, p.EndAt, p.Title, p.Subtitle, p.SeasonNumber, p.EpisodeNumber,
				textArray(p.Categories), p.Rating, p.Origin, *p.FileID, p.Turn.Round, p.Turn.Place}, nil
		}))
	if err != nil {
		return storeError(err)
	}
	return nil
}
