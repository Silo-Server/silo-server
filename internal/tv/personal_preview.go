package tv

import (
	"context"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
)

const (
	personalSamples = 3
	// Bound both the future schedule and the retained history. Even for
	// one-second files a full window reaches past the next refresh.
	personalSlots = 2048
)

func personalCounts(files []Candidate) (movies, series int) {
	seen := make(map[string]bool)
	for _, file := range files {
		if seen[file.ItemID] {
			continue
		}
		seen[file.ItemID] = true
		if file.IsEpisode() {
			series++
		} else {
			movies++
		}
	}
	return movies, series
}

func (s *PersonalService) Preview(ctx context.Context, scope access.Scope, draft PersonalDraft, channelID string, revision int64) (PersonalPreview, error) {
	var out PersonalPreview
	err := s.personalWork(ctx, scope, func(ctx context.Context) error {
		var current *Rule
		if channelID != "" {
			channel, err := s.Get(ctx, scope, channelID)
			if err != nil {
				return err
			}
			if channel.Revision != revision {
				return ErrStaleRevision
			}
			current = &channel.Rule
		}
		rule, content, err := personalRule(draft, current)
		if err != nil {
			return err
		}
		files, err := s.personalCandidates(ctx, scope, content, rule.Ordering)
		if err != nil {
			return personalField("schedule_rule", err)
		}
		out.Seed = rule.Seed
		out.Movies, out.Series = personalCounts(files)
		v, err := s.repo.personalViewer(ctx, scope)
		if err != nil {
			return err
		}
		now := time.Now().UTC().Truncate(time.Second)
		plan, err := s.repo.personalSchedule(ctx, v, rule, content, files, revision, now, personalSamples)
		if err != nil {
			return err
		}
		out.Slots = plan.next
		out.RetainedID = plan.retainedID
		return s.checkPersonalPolicy(ctx, scope)
	})
	if err != nil {
		return PersonalPreview{}, err
	}
	return out, nil
}

type personalSchedule struct {
	// The current slot and those that follow. History is never rewritten.
	next       []Program
	retainedID string
	progress   Progress
}

// Read only the owner's on-air program and bounded history. A file can be
// playable without matching the new rule, or present but no longer playable.
func (r *Repository) personalHistory(ctx context.Context, v viewer, id string, revision int64, now time.Time) ([]Program, Progress, error) {
	if id == "" {
		return nil, Progress{}, nil
	}
	var raw []byte
	var current int64
	err := r.db.QueryRow(ctx, `SELECT revision, progress FROM tv_personal_channels WHERE user_id=$1 AND profile_id=$2 AND id=$3`,
		v.userID, v.profileID, id).Scan(&current, &raw)
	if err != nil {
		return nil, Progress{}, storeError(err)
	}
	if current != revision {
		return nil, Progress{}, ErrStaleRevision
	}
	history, err := queryAll(ctx, r.db, scanPersonalProgram, `SELECT `+personalProgramColumns+`
		FROM tv_personal_programs WHERE channel_id=$1 AND start_at<=$2 AND end_at>$3
		ORDER BY start_at DESC LIMIT $4`, id, now, WindowAt(now).Start, personalSlots)
	if err != nil {
		return nil, Progress{}, err
	}
	if len(history) > 0 && history[0].Slot().OnAir(now) {
		file := *history[0].FileID
		playable, err := r.playableFileIDs(ctx, v.filter, []int{file})
		if err != nil {
			return nil, Progress{}, err
		}
		if _, ok := playable[file]; !ok {
			history = history[1:]
		}
	}
	slices.Reverse(history)
	return history, parseProgress(raw), nil
}

const personalProgramColumns = `id, channel_id, start_at, end_at, title, subtitle, season_number, episode_number,
	categories, rating, origin, file_id, turn_round, turn_place`

func scanPersonalProgram(row pgx.CollectableRow) (Program, error) {
	var p Program
	err := row.Scan(&p.ID, &p.ChannelID, &p.StartAt, &p.EndAt, &p.Title, &p.Subtitle, &p.SeasonNumber, &p.EpisodeNumber,
		&p.Categories, &p.Rating, &p.Origin, &p.FileID, &p.Turn.Round, &p.Turn.Place)
	return p, err
}

// Preview and publication have one continuation point and use the same
// scheduler. Only the persisted size of the window differs.
func (r *Repository) personalSchedule(ctx context.Context, v viewer, rule Rule, content Content, files []Candidate, revision int64, now time.Time, limit int) (personalSchedule, error) {
	history, progress, err := r.personalHistory(ctx, v, rule.ChannelID, revision, now)
	if err != nil {
		return personalSchedule{}, err
	}
	window := WindowAt(now)
	if len(history) == 0 {
		window.Start = now
	}
	var plan personalSchedule
	aired := make([]Slot, len(history))
	for i, p := range history {
		aired[i] = p.Slot()
		if aired[i].OnAir(now) {
			plan.retainedID = p.ID
			plan.next = append(plan.next, p)
		}
	}
	// A short preview need not lay out two weeks of programs. The longest
	// file bounds how far the requested number of slots can reach.
	var longest time.Duration
	if len(plan.next) > 0 {
		longest = plan.next[0].EndAt.Sub(now)
	}
	byFile := make(map[int]*Candidate, len(files))
	for i := range files {
		byFile[files[i].FileID] = &files[i]
		longest = max(longest, files[i].Duration)
	}
	// A replaced file, or another library or quality, schedules another
	// version of a program that already aired. Go on from it all the same.
	if err := r.matchAired(ctx, aired, byFile, now); err != nil {
		return personalSchedule{}, err
	}
	if longest > 0 && longest < ScheduleWindowAhead/time.Duration(limit) {
		window.End = now.Add(longest * time.Duration(limit))
	}
	var timeline []Slot
	if rotates(rule, content) {
		timeline, progress, _ = RebuildRotation(rule, *content.Rotation, files, aired, progress, now, window)
	} else {
		timeline, _ = Rebuild(rule, files, aired, now, window)
	}
	plan.progress = progress
	for _, slot := range timeline {
		if !slot.EndAt.After(now) || plan.retainedID != "" && slot.OnAir(now) {
			continue
		}
		plan.next = append(plan.next, scheduledProgram(Program{ChannelID: rule.ChannelID}, slot, byFile[slot.FileID]))
		if len(plan.next) == limit {
			break
		}
	}
	return plan, nil
}
