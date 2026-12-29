package companion

import (
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// AskInput is everything an Ask plan reads. The caller has resolved the title
// through the access rule; as with PlanInput, the plan applies the file rules
// again, so a file the viewer may not play never becomes a source.
type AskInput struct {
	// Playing is the file being watched and where it sits: EpisodeID is "" for
	// a movie.
	Playing catalog.DialogueFile
	// Files are the files an earlier source may come from, as
	// DetailService.DialogueFiles lists them: the series' files for an episode,
	// the movie's own for a movie.
	Files []catalog.DialogueFile
	// Earlier are the episodes shown before the playing one, as
	// EpisodeRepository.EarlierSeriesEpisodes lists them; none for a movie.
	Earlier []catalog.RecapEpisode
	// Serves, Languages and Access are as in PlanInput.
	Serves    map[int][]string
	Languages map[int][]string
	Access    catalog.AccessFilter
	// At is the playhead the question is about.
	At time.Duration
	// MovieID is the movie's content ID, "" for an episode.
	MovieID string
}

// AskPlan says what one Ask may read. BuildAskPlan is the only way to make a
// non-zero one, and the prompt builders accept nothing else, so no input
// reaches a prompt that the plan did not choose.
type AskPlan struct {
	language string
	// library is the playing file's library: the one an Ask's consent is asked
	// of.
	library int
	// at is the playhead: nothing of the playing file after it may be read.
	at      time.Duration
	playing askSource
	// earlier are the finished episodes of a series, or the earlier parts of a
	// split movie, that have text to read, oldest first.
	earlier []askSource
	// total counts the earlier episodes or parts the viewer may play, those
	// with nothing to read included.
	total int
}

// askSource is one file an Ask reads. It has no synopsis, description or title
// name, so none can reach a prompt.
type askSource struct {
	// label names the source in a prompt and in a citation: S01E03, FILM or
	// PART2. No two sources of a plan share one.
	label string
	// contentID is the episode the source stands for, or the movie.
	contentID string
	// season and episode place an episode; both are 0 for a movie.
	season, episode int
	// part is the part of a split movie the file plays, 0 otherwise.
	part int
	file *models.MediaFile
	// cuts are every recap and preview occurrence of the file.
	cuts []Span
	// listing is the listingKey the file's digest was written under.
	listing string
	// covers is what reading an earlier source counts toward total: every
	// episode the file holds, or the part it plays. The playing source has none.
	covers []string
}

// BuildAskPlan chooses what a question about the story up to in.At may read:
// the playing file, and the finished episodes or movie parts before it. An
// error means the playing file itself is barred.
func BuildAskPlan(in AskInput) (AskPlan, error) {
	playing := in.Playing.File
	if !eligible(playing, in.Access) {
		return AskPlan{}, ErrNotEligible
	}
	plan := AskPlan{
		language: recapLanguage(in.Languages[playing.ID], in.Playing.OriginalLanguage),
		library:  playing.MediaFolderID,
		at:       in.At,
		playing:  askSource{file: playing, cuts: cutsOf(playing)},
	}
	// A recap's file rules are Ask's too. firstHeld looks up the episodes the
	// playing file holds in the season rows, which here are every episode
	// before the playing one.
	rules := PlanInput{
		Playing: in.Playing, Files: in.Files, Serves: in.Serves, Languages: in.Languages, Access: in.Access,
		Seasons: catalog.RecapSeasons{Current: in.Earlier},
	}
	if in.Playing.EpisodeID == "" {
		plan.addParts(rules, in.MovieID)
	} else {
		plan.addEpisodes(rules)
	}
	return plan, nil
}

// addEpisodes plans every regular episode before the first one the playing file
// holds, one file each, chosen as a recap chooses.
func (p *AskPlan) addEpisodes(rules PlanInput) {
	current := rules.Playing
	p.playing.label = episodeLabel(catalog.RecapEpisode{Season: current.Season, Number: current.Episode})
	p.playing.contentID, p.playing.season, p.playing.episode = current.EpisodeID, current.Season, current.Episode

	first := rules.firstHeld()
	reached := regular(rules.Seasons.Current, func(e catalog.RecapEpisode) bool {
		return posOf(e).before(first)
	})
	// Serves leaves out the episodes a long range holds past MaxEpisodeSpan, the
	// playing one perhaps among them, so such a file is no source.
	bounded := rules
	bounded.Files = slices.DeleteFunc(slices.Clone(rules.Files), func(f catalog.DialogueFile) bool {
		return f.File != nil && f.File.MultiEpisodeEnd-f.File.MultiEpisodeStart > catalog.MaxEpisodeSpan
	})
	for _, src := range bounded.sources(reached, p.language) {
		if src.SynopsisOnly {
			continue
		}
		e := src.Episode
		p.earlier = append(p.earlier, askSource{
			label: episodeLabel(e), contentID: e.ContentID, season: e.Season, episode: e.Number,
			file: src.File, cuts: src.Cuts, listing: listingKey(src.Listing), covers: rules.Serves[src.File.ID],
		})
	}

	playable := map[string]bool{}
	for _, f := range rules.Files {
		if !rules.readable(f.File) {
			continue
		}
		for _, id := range rules.Serves[f.File.ID] {
			playable[id] = true
		}
	}
	for _, e := range reached {
		if playable[e.ContentID] {
			p.total++
		}
	}
}

// addParts plans the earlier parts of a split movie, one file each: a version
// of the playing file's presentation group and edition. A movie in one file has
// none.
func (p *AskPlan) addParts(rules PlanInput, movieID string) {
	current := rules.Playing.File
	p.playing.label, p.playing.contentID = "FILM", movieID
	// A lone file with a part in its title has a part number but no total.
	if current.PresentationGroupKey == "" || current.PresentationPartIndex <= 0 || current.PresentationPartTotal <= 1 {
		return
	}
	p.playing.part = current.PresentationPartIndex
	p.playing.label = partLabel(p.playing.part)

	versions := map[int][]*models.MediaFile{}
	for _, candidate := range rules.Files {
		f := candidate.File
		if rules.readable(f) &&
			f.PresentationGroupKey == current.PresentationGroupKey &&
			f.EditionKey == current.EditionKey &&
			f.PresentationPartIndex > 0 && f.PresentationPartIndex < current.PresentationPartIndex {
			versions[f.PresentationPartIndex] = append(versions[f.PresentationPartIndex], f)
		}
	}
	p.total = len(versions)

	text := func(f *models.MediaFile) bool { return hasLanguage(rules.Languages[f.ID], p.language) }
	for _, part := range slices.Sorted(maps.Keys(versions)) {
		best := versions[part][0]
		for _, f := range versions[part][1:] {
			if rules.prefers(f, text(f), best, text(best)) {
				best = f
			}
		}
		if !text(best) {
			continue
		}
		p.earlier = append(p.earlier, askSource{
			label: partLabel(part), contentID: movieID, part: part,
			file: best, cuts: cutsOf(best), covers: []string{partLabel(part)},
		})
	}
}

func partLabel(part int) string { return fmt.Sprintf("PART%d", part) }
