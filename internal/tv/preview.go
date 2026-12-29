package tv

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
)

const (
	// PreviewWindow is how far ahead a rule preview lays the channel out.
	PreviewWindow = 24 * time.Hour
	// MaxPreviewEntries is how many entries a rule preview returns.
	MaxPreviewEntries = 1500
)

// PreviewEntry is one entry of a previewed guide row: a slot, labeled from
// its file, or a block of short slots as the guide merges them.
type PreviewEntry struct {
	StartAt time.Time
	EndAt   time.Time
	// Programs is 0 for a slot and the number of slots merged for a block,
	// which carries none of the members below.
	Programs int
	FileID   int
	// ItemID is the movie's or the series' content id.
	ItemID        string
	Title         string
	Subtitle      string
	SeasonNumber  *int
	EpisodeNumber *int
	Year          int
	Rating        string
	Episode       bool
}

// RulePreview is what a rule would schedule on a channel that has aired
// nothing yet.
type RulePreview struct {
	// CountOnly marks a preview that counted titles and read no file: only
	// Titles, Movies and Series are set, and they count every title the rule
	// selects, one with no file to play included.
	CountOnly bool
	// Candidates is how many files the rule plays, up to the number a
	// channel schedules from; Truncated reports that it selects more.
	Candidates int
	Truncated  bool
	// TotalCounted reports that the rule selects more than a channel
	// schedules from and TotalMovies and TotalSeries count every title it
	// selects, without that bound. Files are not counted past it: that
	// means choosing a file for every movie and episode, the cost the bound
	// is there to stop.
	TotalCounted             bool
	TotalMovies, TotalSeries int
	// Titles counts the movies and series among the files, Movies the movie
	// files and Episodes the episode files.
	Titles, Movies, Series, Episodes int
	// Runtime is one pass through the files that can be scheduled: how long
	// the channel plays before its order starts over.
	Runtime time.Duration
	// FirstRepeat is how long the channel plays before any file airs again,
	// and FirstRepeatTitle the title it belongs to. Zero when nothing
	// repeats in the timeline laid out.
	FirstRepeat      time.Duration
	FirstRepeatTitle string
	// Airtime is who takes the most of the timeline laid out, most first.
	Airtime []AirtimeShare
	// Capped reports files so short that the timeline would stop at the slot
	// limit, before the window's end.
	Capped bool
	// Above1080p is how many slots from From to To play a file above the 1080p
	// playback quality limit: a profile with that limit sees no program there,
	// also when the title has a smaller version (rule 6a in access.go). Each
	// slot of a block counts. A slot on air that is no longer the rule's does
	// not.
	Above1080p int
	// From and To bound the stretch Entries cover. To is earlier than
	// PreviewWindow after From when MaxPreviewEntries cut the entries.
	From, To time.Time
	// Entries are the guide row from From on, the first of which may have
	// started before it.
	Entries []PreviewEntry
}

// maxAirtimeShares is how many titles a preview names by airtime.
const maxAirtimeShares = 5

// AirtimeShare is the part of a timeline one series takes, or all its movies
// together, which have no ItemID.
type AirtimeShare struct {
	ItemID, Title string
	Share         float64
}

// PreviewOptions shape a preview.
type PreviewOptions struct {
	// GuideMinimum merges runs of slots shorter than it into blocks, as the
	// guide does for a channel with that minimum. Zero merges nothing.
	GuideMinimum time.Duration
	// CountOnly asks for the titles' counts alone.
	CountOnly bool
	// ChannelID is the channel the rule is for, when it exists: what is on
	// air stays and its shows go on from where they are, as in a build.
	ChannelID string
}

// Preview answers what rule would schedule from now on and writes nothing: it
// reads the files the rule plays, as a build does and under the same bound,
// and lays them out in memory, on the channel opts names or on one that has
// aired nothing.
func (m *Materializer) Preview(ctx context.Context, rule Rule, now time.Time, opts PreviewOptions) (RulePreview, error) {
	content, err := ParseRuleContent(rule.Selector)
	if err != nil {
		return RulePreview{}, err
	}
	now = now.UTC().Truncate(time.Second)
	out := RulePreview{From: now, To: now.Add(PreviewWindow)}
	if content.IsEmpty() {
		return out, nil
	}
	candidates, truncated, err := m.candidates.Candidates(ctx, m.repo.db, CandidateQuery{Rule: content, ListOrder: rule.Ordering == RuleOrderingCollection})
	if err != nil {
		return RulePreview{}, fmt.Errorf("tv: list schedule candidates: %w", err)
	}
	out.Candidates, out.Truncated = len(candidates), truncated
	if truncated {
		// One statement. A count that fails leaves the preview without it.
		if movies, series, err := m.CountTitles(ctx, content.Content); err == nil {
			out.TotalCounted, out.TotalMovies, out.TotalSeries = true, movies, series
		}
	}
	byFile := make(map[int]*Candidate, len(candidates))
	titles := map[string]bool{}
	for i := range candidates {
		c := &candidates[i]
		byFile[c.FileID] = c
		if c.IsEpisode() {
			out.Episodes++
		} else {
			out.Movies++
		}
		if !titles[c.ItemID] {
			titles[c.ItemID] = true
			if c.IsEpisode() {
				out.Series++
			}
		}
		if length := c.Duration.Truncate(time.Second); length > 0 {
			out.Runtime += length
		}
	}
	out.Titles = len(titles)
	var (
		timeline []Slot
		aired    []Slot
		progress Progress
	)
	if opts.ChannelID != "" {
		if aired, progress, err = m.airedOn(ctx, opts.ChannelID, byFile, now); err != nil {
			return RulePreview{}, err
		}
	}
	if rotates(rule, content.Content) {
		timeline, _, out.Capped = RebuildRotation(rule, *content.Content.Rotation, candidates, aired, progress, now, WindowAt(now))
	} else {
		timeline, out.Capped = Rebuild(rule, candidates, aired, now, WindowAt(now))
	}
	out.measure(timeline, byFile)
	// Laid out as the guide lays a row out, blocks included, over a stretch
	// wide enough that a block at either edge is whole.
	from, to := guideBlockRead(out.From, out.To, opts.GuideMinimum)
	var slots []*Program
	for _, slot := range timeline {
		if slot.EndAt.After(from) && slot.StartAt.Before(to) {
			slots = append(slots, &Program{StartAt: slot.StartAt, EndAt: slot.EndAt, FileID: &slot.FileID})
		}
	}
	for _, entry := range guideEntries(slots, opts.GuideMinimum) {
		if !entry.endAt.After(out.From) || !entry.startAt.Before(out.To) {
			continue
		}
		if len(out.Entries) == MaxPreviewEntries {
			out.To = entry.startAt
			break
		}
		preview := PreviewEntry{StartAt: entry.startAt, EndAt: entry.endAt, Programs: entry.programs}
		if entry.program != nil {
			c := byFile[*entry.program.FileID]
			preview.FileID, preview.ItemID, preview.Title, preview.Subtitle = c.FileID, c.ItemID, c.Title, c.Subtitle
			preview.SeasonNumber, preview.EpisodeNumber, preview.Year, preview.Rating, preview.Episode = c.SeasonNumber, c.EpisodeNumber, c.Year, c.Rating, c.IsEpisode()
		}
		out.Entries = append(out.Entries, preview)
	}
	slotsOf := map[int]int{} // the slots shown, by file
	for _, slot := range timeline {
		if slot.EndAt.After(out.From) && slot.StartAt.Before(out.To) && byFile[slot.FileID].ItemID != "" {
			slotsOf[slot.FileID]++
		}
	}
	above, err := m.repo.filesAbove1080p(ctx, slices.Collect(maps.Keys(slotsOf)))
	if err != nil {
		return RulePreview{}, err
	}
	for _, id := range above {
		out.Above1080p += slotsOf[id]
	}
	return out, nil
}

// filesAbove1080p returns those of fileIDs a profile limited to 1080p may not
// play, by the condition the guide and playback apply.
func (r *Repository) filesAbove1080p(ctx context.Context, fileIDs []int) ([]int, error) {
	if len(fileIDs) == 0 {
		return nil, nil
	}
	rows, _ := r.db.Query(ctx, `SELECT mf.id FROM media_files mf WHERE mf.id = ANY($1::bigint[]) AND NOT (`+
		catalog.MediaFileQualityCeilingSQL("mf", access.PlaybackQualityStandard)+`)`, fileIDs)
	above, err := pgx.CollectRows(rows, pgx.RowTo[int])
	if err != nil {
		return nil, fmt.Errorf("tv: read previewed files' quality: %w", err)
	}
	return above, nil
}

// airedOn is what a build of the channel would go on from: its slots, none of
// a channel that is off, whose timeline a rule write starts over, and its
// shows' progress. A slot whose file the previewed rule no longer plays is
// added to byFile as it was labeled, to be shown until it ends.
func (m *Materializer) airedOn(ctx context.Context, channelID string, byFile map[int]*Candidate, now time.Time) ([]Slot, Progress, error) {
	channel, err := m.repo.GetChannel(ctx, channelID)
	if err != nil {
		return nil, Progress{}, err
	}
	progress, err := m.repo.rotationProgress(ctx, channelID)
	if errors.Is(err, ErrNotFound) {
		return nil, Progress{}, nil // no rule yet
	}
	if err != nil || !channel.Enabled {
		return nil, progress, err
	}
	stored, err := m.repo.listScheduledPrograms(ctx, channelID, WindowAt(now).Start)
	if err != nil {
		return nil, Progress{}, err
	}
	slots, err := m.repo.playableSlots(ctx, stored, byFile, now)
	if err != nil {
		return nil, Progress{}, err
	}
	for _, p := range stored {
		if byFile[*p.FileID] == nil {
			byFile[*p.FileID] = &Candidate{FileID: *p.FileID, Title: p.Title, Subtitle: p.Subtitle,
				SeasonNumber: p.SeasonNumber, EpisodeNumber: p.EpisodeNumber, Rating: p.Rating}
		}
	}
	return slots, progress, nil
}

// measure sets what is said of the whole timeline from out.From on.
func (out *RulePreview) measure(timeline []Slot, byFile map[int]*Candidate) {
	type airtime struct {
		title string
		time  time.Duration
	}
	var (
		total time.Duration
		seen  = map[int]bool{}
		shows = map[string]*airtime{}
	)
	for _, slot := range timeline {
		if !slot.EndAt.After(out.From) {
			continue
		}
		c := byFile[slot.FileID]
		if seen[slot.FileID] && out.FirstRepeat == 0 {
			out.FirstRepeat, out.FirstRepeatTitle = slot.StartAt.Sub(out.From), c.Title
		}
		seen[slot.FileID] = true
		id, title := "", ""
		if c.ItemID == "" {
			continue // on air, and no longer the rule's
		}
		if c.IsEpisode() {
			id, title = c.ItemID, c.Title
		}
		if shows[id] == nil {
			shows[id] = &airtime{title: title}
		}
		length := slot.EndAt.Sub(slot.StartAt)
		shows[id].time += length
		total += length
	}
	for id, show := range shows {
		out.Airtime = append(out.Airtime, AirtimeShare{ItemID: id, Title: show.title, Share: float64(show.time) / float64(total)})
	}
	slices.SortFunc(out.Airtime, func(a, b AirtimeShare) int {
		return cmp.Or(cmp.Compare(b.Share, a.Share), cmp.Compare(a.ItemID, b.ItemID))
	})
	out.Airtime = out.Airtime[:min(len(out.Airtime), maxAirtimeShares)]
}
