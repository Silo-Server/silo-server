package companion

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/dialogue"
	"github.com/Silo-Server/silo-server/internal/mediatrack"
	"github.com/Silo-Server/silo-server/internal/models"
)

const (
	// previouslyEpisodes is how many of the nearest earlier episodes of the
	// playing season "Previously on" reads.
	previouslyEpisodes = 6
	// lastSeasonEpisodes is how many closing episodes of the nearest earlier
	// season "Last season" reads.
	lastSeasonEpisodes = 3
	// pointStep is the grain of a "So far" point.
	pointStep = 30 * time.Second
	// MinSoFarPoint is the earliest point "So far" is written or read for; a
	// pause in the first two minutes has too little behind it to recap.
	MinSoFarPoint = 120 * time.Second
	// PointBinding is how far a "So far" request's position may lie from the last
	// progress sample its playback attempt accepted, in either direction.
	PointBinding = 30 * time.Second
	// synopsisMaxChars caps one synopsis in a prompt, in characters.
	synopsisMaxChars = 600
	// defaultLanguage is the recap language when the playing file offers
	// English or no text at all.
	defaultLanguage = "en"
)

// translatableLanguages are the languages a recap is read in, best first, when
// the playing file has neither English text nor text in the title's original
// language. All are written in the Latin alphabet, so names keep their spelling,
// and tell he from she.
var translatableLanguages = []string{
	"es", "fr", "de", "pt", "it", "nl", "sv", "no", "nb", "da", "pl", "cs", "sk", "ro", "hr", "sl",
}

// writtenAs are the tags subtitles in an original language also carry:
// Cantonese films are subtitled in written Chinese, and Norwegian text names
// its written form.
var writtenAs = map[string][]string{"yue": {"zh"}, "no": {"nb", "nn"}}

// EmptyReason says why a plan has no source, in the words the API uses.
type EmptyReason string

const (
	ReasonNothingEarlier EmptyReason = "nothing_earlier"
	ReasonNotAnEpisode   EmptyReason = "not_an_episode"
	ReasonNotAPremiere   EmptyReason = "not_a_premiere"
	ReasonNoSubtitles    EmptyReason = "no_subtitles"
)

// ErrNotEligible means the playing file is one a recap may not read: the
// viewer's access, a rejected probe or a missing file bars it.
var ErrNotEligible = errors.New("the playing file is not eligible for a recap")

// ErrPointTooEarly means a "So far" plan's point, after rounding and clamping
// to the file's duration, is before MinSoFarPoint.
var ErrPointTooEarly = errors.New("the point is before the first two minutes")

// Span is a stretch of a file's timeline, cut from every recap input.
type Span struct {
	Start, End time.Duration
}

// Source is one file a recap reads, with the episode it stands for.
type Source struct {
	Episode catalog.RecapEpisode
	File    *models.MediaFile
	// Synopsis is the episode's provider synopsis, capped. It is what a
	// SynopsisOnly source contributes, and what a source with no event falls
	// back to.
	Synopsis string
	// Listing holds the synopsis of every episode the file holds that has one,
	// in order: the background a digest of the file and the combining call read.
	Listing []listed
	// SynopsisOnly is true when the file has no text in the plan's language.
	SynopsisOnly bool
	// Cuts are every recap and preview occurrence of the file.
	Cuts []Span
}

// listed is one episode's synopsis under its label.
type listed struct{ label, synopsis string }

type anchor struct {
	episodeID, seasonID string
	fileID              int
}

// RecapPlan says what one recap reads. BuildPlan is the only way to make a
// non-zero one, and the prompt builders accept nothing else, so no input
// reaches a prompt that the plan did not choose.
type RecapPlan struct {
	kind     Kind
	language string
	reason   EmptyReason
	anchor   anchor
	point    time.Duration
	sources  []Source
	// library is the playing file's library: the one a recap's consent is
	// asked of.
	library int
	// appLanguage is the viewer's interface language and original is set when the
	// viewer asked for the recap as written. They say what a read shows and a
	// request starts besides the recap; no key or fingerprint holds them.
	appLanguage string
	original    bool
}

// Kind is the kind of recap the plan is for.
func (p RecapPlan) Kind() Kind { return p.kind }

// Language is the language the recap is written in.
func (p RecapPlan) Language() string { return p.language }

// Reason says why the plan has no source; "" when it has one.
func (p RecapPlan) Reason() EmptyReason { return p.reason }

// Point is the rounded pause of a "So far" plan.
func (p RecapPlan) Point() time.Duration { return p.point }

// Sources are the files the recap reads, oldest episode first.
func (p RecapPlan) Sources() []Source { return slices.Clone(p.sources) }

// Library is the library of the playing file.
func (p RecapPlan) Library() int { return p.library }

// withSynopsisOnly is the plan with the source of fileID reading its synopsis
// alone: its transcript is not usable, and the episode keeps the part of the
// recap its synopsis can give.
func (p RecapPlan) withSynopsisOnly(fileID int) RecapPlan {
	p.sources = slices.Clone(p.sources)
	for i := range p.sources {
		if p.sources[i].File.ID == fileID {
			p.sources[i].SynopsisOnly = true
		}
	}
	return p
}

func (p RecapPlan) source(fileID int) (Source, bool) {
	i := slices.IndexFunc(p.sources, func(s Source) bool { return s.File.ID == fileID })
	if i < 0 {
		return Source{}, false
	}
	return p.sources[i], true
}

// SourceKey is the lowercase hex SHA-256 of the plan's ordered (episode,
// file) pairs, one episode_id:media_file_id per line.
func (p RecapPlan) SourceKey() string {
	var b strings.Builder
	for _, s := range p.sources {
		fmt.Fprintf(&b, "%s:%d\n", s.Episode.ContentID, s.File.ID)
	}
	sum := sha256.Sum256([]byte(b.String()))
	return hex.EncodeToString(sum[:])
}

// RecapKey names the recap row of the plan. The caller adds the fingerprint
// once the transcripts settle.
func (p RecapPlan) RecapKey() RecapKey {
	key := RecapKey{Kind: p.kind, Language: p.language, SourceKey: p.SourceKey()}
	switch p.kind {
	case KindPreviously:
		key.EpisodeID = p.anchor.episodeID
	case KindLastSeason:
		key.SeasonID = p.anchor.seasonID
	case KindSoFar:
		key.MediaFileID = p.anchor.fileID
		key.PointSeconds = int(p.point / time.Second)
	}
	return key
}

// PlanInput is everything a plan reads. The caller has resolved the title
// through the access rule; the plan applies the file rules again, so a file
// the viewer may not play never becomes a source.
type PlanInput struct {
	Kind Kind
	// Playing is the file being watched and where it sits: EpisodeID is ""
	// for a movie.
	Playing catalog.DialogueFile
	// At is the paused position of a KindSoFar plan.
	At time.Duration
	// Seasons are the episodes of the playing season and the nearest earlier
	// one.
	Seasons catalog.RecapSeasons
	// Files are the files of the series the viewer may play, as
	// DetailService.DialogueFiles lists them.
	Files []catalog.DialogueFile
	// Serves lists every episode each file serves, its own and any a
	// multi-episode file spans; a file with no entry is missing.
	Serves map[int][]string
	// Languages lists the language tags of each file's text subtitles.
	Languages map[int][]string
	Access    catalog.AccessFilter
	// AppLanguage is the language the viewer reads the interface in, as the
	// profile or the client gave it, "" when neither did. The plan translates a
	// ready recap into it when it differs from the recap's.
	AppLanguage string
	// Original asks for the recap as written, with no translation.
	Original bool
}

// BuildPlan chooses what a recap of in.Kind reads. A plan with no source
// carries the reason; an error means the playing file itself is barred.
func BuildPlan(in PlanInput) (RecapPlan, error) {
	playing := in.Playing.File
	if !eligible(playing, in.Access) {
		return RecapPlan{}, ErrNotEligible
	}
	plan := RecapPlan{
		kind: in.Kind, language: recapLanguage(in.Languages[playing.ID], in.Playing.OriginalLanguage), library: playing.MediaFolderID,
		appLanguage: in.AppLanguage, original: in.Original,
	}
	switch in.Kind {
	case KindSoFar:
		plan.anchor = anchor{episodeID: in.Playing.EpisodeID, fileID: playing.ID}
		plan.point = soFarPoint(in.At, playing.Duration)
		// So far needs dialogue from this file. A synopsis could give away
		// what happens after the pause.
		if len(in.Languages[playing.ID]) == 0 {
			plan.reason = ReasonNoSubtitles
			return plan, nil
		}
		plan.sources = []Source{{
			Episode: catalog.RecapEpisode{ContentID: in.Playing.EpisodeID, Season: in.Playing.Season, Number: in.Playing.Episode},
			File:    playing,
			Cuts:    cutsOf(playing),
		}}
		return plan, nil
	case KindPreviously, KindLastSeason:
		return in.earlier(plan), nil
	default:
		return RecapPlan{}, fmt.Errorf("build plan: unknown kind %q", in.Kind)
	}
}

// earlier plans "Previously on" and "Last season".
func (in PlanInput) earlier(plan RecapPlan) RecapPlan {
	if in.Playing.EpisodeID == "" {
		plan.reason = ReasonNotAnEpisode
		return plan
	}
	plan.reason = ReasonNothingEarlier
	first := in.firstHeld()
	if first.season <= 0 {
		return plan
	}
	sameSeason := regular(in.Seasons.Current, func(e catalog.RecapEpisode) bool {
		return e.Season == first.season && posOf(e).before(first)
	})
	var window []catalog.RecapEpisode
	switch plan.kind {
	case KindPreviously:
		window = lastN(sameSeason, previouslyEpisodes)
		plan.anchor.episodeID = in.Playing.EpisodeID
	case KindLastSeason:
		if len(sameSeason) > 0 {
			plan.reason = ReasonNotAPremiere
			return plan
		}
		before := regular(in.Seasons.Previous, func(e catalog.RecapEpisode) bool { return e.Season < first.season })
		if len(before) == 0 {
			return plan
		}
		nearest := before[len(before)-1].Season
		before = slices.DeleteFunc(before, func(e catalog.RecapEpisode) bool { return e.Season != nearest })
		window = lastN(before, lastSeasonEpisodes)
		plan.anchor.seasonID = window[0].SeasonID
		if plan.anchor.seasonID == "" {
			return plan
		}
	}
	plan.sources = in.sources(window, plan.language)
	if len(plan.sources) > 0 {
		plan.reason = ""
	}
	return plan
}

// position is a place in the order a series is shown in.
type position struct{ season, number int }

func (p position) before(o position) bool {
	return cmp.Or(cmp.Compare(p.season, o.season), cmp.Compare(p.number, o.number)) < 0
}

func posOf(e catalog.RecapEpisode) position { return position{season: e.Season, number: e.Number} }

// firstHeld is the first episode, in the order the series is shown in, that
// the playing file holds: "earlier" is measured from it, so a file that holds
// E05 and E06 starts from E04.
func (in PlanInput) firstHeld() position {
	first := position{season: in.Playing.Season, number: in.Playing.Episode}
	held := in.Serves[in.Playing.File.ID]
	for _, e := range slices.Concat(in.Seasons.Current, in.Seasons.Previous) {
		if slices.Contains(held, e.ContentID) && posOf(e).before(first) {
			first = posOf(e)
		}
	}
	return first
}

// regular returns the rows that keep accepts, without specials and unlisted
// rows, in the order the series is shown in.
func regular(rows []catalog.RecapEpisode, keep func(catalog.RecapEpisode) bool) []catalog.RecapEpisode {
	var out []catalog.RecapEpisode
	for _, e := range rows {
		if e.Season > 0 && !e.Unlisted && keep(e) {
			out = append(out, e)
		}
	}
	slices.SortStableFunc(out, func(a, b catalog.RecapEpisode) int {
		return cmp.Or(cmp.Compare(a.Season, b.Season), cmp.Compare(a.Number, b.Number), cmp.Compare(a.ContentID, b.ContentID))
	})
	return out
}

func lastN[T any](items []T, n int) []T { return items[max(len(items)-n, 0):] }

// precedingInSeason lists the regular episodes of the playing season that come
// before the playing file, oldest first.
func (in PlanInput) precedingInSeason() []catalog.RecapEpisode {
	first := in.firstHeld()
	if first.season <= 0 {
		return nil
	}
	return regular(in.Seasons.Current, func(e catalog.RecapEpisode) bool {
		return e.Season == first.season && posOf(e).before(first)
	})
}

// BuildEarlier plans the "Earlier episodes" list: the episodes of the playing
// season that come before the "Previously on" window, each with the one file
// the viewer may play, chosen as BuildPlan chooses. The plan's kind is
// KindPreviously and its sources run oldest first; it is read and never
// written.
func BuildEarlier(in PlanInput) (RecapPlan, error) {
	playing := in.Playing.File
	if !eligible(playing, in.Access) {
		return RecapPlan{}, ErrNotEligible
	}
	plan := RecapPlan{kind: KindPreviously, language: recapLanguage(in.Languages[playing.ID], in.Playing.OriginalLanguage), library: playing.MediaFolderID}
	if in.Playing.EpisodeID == "" {
		plan.reason = ReasonNotAnEpisode
		return plan, nil
	}
	plan.reason = ReasonNothingEarlier
	preceding := in.precedingInSeason()
	beyond := preceding[:max(len(preceding)-previouslyEpisodes, 0)]
	if plan.sources = in.sources(beyond, plan.language); len(plan.sources) > 0 {
		plan.reason = ""
	}
	return plan, nil
}

// PreviousEpisode is the episode shown just before the playing file, across a
// season boundary: the binge rule asks whether the viewer finished it lately.
func (in PlanInput) PreviousEpisode() (catalog.RecapEpisode, bool) {
	if in.Playing.EpisodeID == "" {
		return catalog.RecapEpisode{}, false
	}
	first := in.firstHeld()
	if first.season <= 0 {
		return catalog.RecapEpisode{}, false
	}
	if same := in.precedingInSeason(); len(same) > 0 {
		return same[len(same)-1], true
	}
	before := regular(in.Seasons.Previous, func(e catalog.RecapEpisode) bool { return e.Season < first.season })
	if len(before) == 0 {
		return catalog.RecapEpisode{}, false
	}
	return before[len(before)-1], true
}

// sources picks one file for each episode of window. An episode with no
// usable file contributes nothing.
func (in PlanInput) sources(window []catalog.RecapEpisode, language string) []Source {
	ids := make([]string, len(window))
	for i, e := range window {
		ids[i] = e.ContentID
	}
	var out []Source
	for _, e := range window {
		var (
			best     *models.MediaFile
			bestText bool
		)
		for _, f := range in.Files {
			if f.EpisodeID != e.ContentID || !in.usable(f.File, ids) {
				continue
			}
			text := hasLanguage(in.Languages[f.File.ID], language)
			if best == nil || in.prefers(f.File, text, best, bestText) {
				best, bestText = f.File, text
			}
		}
		if best == nil {
			continue
		}
		src := Source{
			Episode:      e,
			File:         best,
			Synopsis:     synopsisOf(e),
			Listing:      in.listing(best, window),
			SynopsisOnly: !bestText,
			Cuts:         cutsOf(best),
		}
		if src.SynopsisOnly && src.Synopsis == "" {
			continue
		}
		out = append(out, src)
	}
	return out
}

func synopsisOf(e catalog.RecapEpisode) string {
	return clip(strings.TrimSpace(e.Synopsis), synopsisMaxChars)
}

// listing is the synopses of the episodes f holds. A usable file holds no
// episode outside window, so every plan that reads f gives the same listing, and
// one digest serves them all.
func (in PlanInput) listing(f *models.MediaFile, window []catalog.RecapEpisode) []listed {
	served := in.Serves[f.ID]
	var out []listed
	for _, e := range window {
		// Asked first: a question's window is a whole series, and clipping copies.
		if !slices.Contains(served, e.ContentID) {
			continue
		}
		if synopsis := oneLine(synopsisOf(e)); synopsis != "" {
			out = append(out, listed{label: episodeLabel(e), synopsis: synopsis})
		}
	}
	return out
}

// usable reports whether f may be a source of a recap whose window holds the
// episodes window: playable by the viewer, in the playing file's library, and
// serving no episode outside the window (the current one, a later one, a
// special, an unlisted one or one before the window).
func (in PlanInput) usable(f *models.MediaFile, window []string) bool {
	served := in.Serves[f.ID]
	return in.readable(f) &&
		len(served) > 0 &&
		!slices.ContainsFunc(served, func(id string) bool { return !slices.Contains(window, id) })
}

// readable reports whether f may be read beside the playing file: the viewer
// may play it and it is in the playing file's library.
func (in PlanInput) readable(f *models.MediaFile) bool {
	return eligible(f, in.Access) && f.MediaFolderID == in.Playing.File.MediaFolderID
}

// prefers reports whether a beats b for one episode: a file with text in the
// recap language, then one of the playing file's edition, then the lowest
// file ID.
func (in PlanInput) prefers(a *models.MediaFile, aText bool, b *models.MediaFile, bText bool) bool {
	if aText != bText {
		return aText
	}
	if aEdition, bEdition := in.sameEdition(a), in.sameEdition(b); aEdition != bEdition {
		return aEdition
	}
	return a.ID < b.ID
}

func (in PlanInput) sameEdition(f *models.MediaFile) bool {
	edition := in.Playing.File.EditionKey
	return edition != "" && f.EditionKey == edition
}

// eligible reports whether a recap may read file for this viewer.
func eligible(file *models.MediaFile, access catalog.AccessFilter) bool {
	return file != nil && catalog.FileAllowedByAccess(file, access) && !file.ProbeRejected() && file.MissingSince == nil
}

// recapLanguage is the language a recap is written in: English when the
// playing file has English text (AI translation counts) or none at all, else
// the title's original language, else the first of translatableLanguages the
// file has, else its first language in alphabetical order. Tags compare by
// dialogue.LanguageKey.
func recapLanguage(offered []string, original string) string {
	var keys []string
	for _, tag := range offered {
		if key, err := dialogue.LanguageKey(tag); err == nil && key != "" {
			keys = append(keys, key)
		}
	}
	if len(keys) == 0 || slices.Contains(keys, defaultLanguage) {
		return defaultLanguage
	}
	slices.Sort(keys)
	for _, written := range append([]string{original}, writtenAs[original]...) {
		if i := slices.IndexFunc(keys, func(key string) bool { return mediatrack.LangMatch(key, written) }); i >= 0 {
			return keys[i]
		}
	}
	for _, language := range translatableLanguages {
		if slices.Contains(keys, language) {
			return language
		}
	}
	return keys[0]
}

func hasLanguage(offered []string, language string) bool {
	return slices.ContainsFunc(offered, func(tag string) bool {
		key, err := dialogue.LanguageKey(tag)
		return err == nil && key == language
	})
}

// soFarPoint rounds a pause down to pointStep, and to the file's duration
// when that is known and shorter.
func soFarPoint(at time.Duration, durationSeconds int) time.Duration {
	point := at.Truncate(pointStep)
	if durationSeconds > 0 {
		point = min(point, (time.Duration(durationSeconds) * time.Second).Truncate(pointStep))
	}
	return max(point, 0)
}

// cutsOf lists every recap and preview occurrence of file.
func cutsOf(file *models.MediaFile) []Span {
	var out []Span
	for _, s := range models.EffectiveMarkerSegments(file) {
		if s.Kind == models.MarkerSegmentRecap || s.Kind == models.MarkerSegmentPreview {
			out = append(out, Span{Start: seconds(s.StartSeconds), End: seconds(s.EndSeconds)})
		}
	}
	return out
}

func seconds(v float64) time.Duration { return time.Duration(v * float64(time.Second)) }

// clip keeps the first limit characters of s.
func clip(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit])
}
