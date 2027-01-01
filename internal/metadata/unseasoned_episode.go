package metadata

import (
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/models"
)

// unseasonedEpisodeIndex resolves episode-only names against metadata already
// loaded for the matched series. Episode zero, specials, and scanner fallback
// rows cannot establish the season of an otherwise unseasoned filename, and
// neither can unlisted rows, which are another order's numbering.
//
// With absolute set (an admin chose the series' episode order), a number
// counts through the regular episodes of the provider's default order
// instead: Show - 045 is its 45th episode.
type unseasonedEpisodeIndex struct {
	byNumber   map[int][]*models.Episode
	byTitle    map[string][]*models.Episode
	byAbsolute map[int]*models.Episode
}

func newUnseasonedEpisodeIndex(episodes []*models.Episode, absolute bool) unseasonedEpisodeIndex {
	index := unseasonedEpisodeIndex{
		byNumber: make(map[int][]*models.Episode),
		byTitle:  make(map[string][]*models.Episode),
	}
	if absolute {
		index.byAbsolute = absoluteEpisodePositions(episodes)
	}
	for _, episode := range episodes {
		if episode == nil || episode.Unlisted || episode.SeasonNumber <= 0 || episode.EpisodeNumber <= 0 {
			continue
		}
		source := strings.TrimSpace(episode.MetadataSource)
		if strings.EqualFold(source, "scanner_fallback") || source == "" && !episodeHasProviderMatch(episode) {
			continue
		}
		index.byNumber[episode.EpisodeNumber] = append(index.byNumber[episode.EpisodeNumber], episode)
		if !isGenericEpisodeMatchTitle(episode.Title) {
			title := normalizeTitleForScoring(episode.Title)
			index.byTitle[title] = append(index.byTitle[title], episode)
		}
	}
	return index
}

// resolve finds the episode an unseasoned file names by its number and the
// episode title after it. show says how the file names its show.
func (index unseasonedEpisodeIndex) resolve(number int, title string, show showName) (*models.Episode, bool) {
	if number <= 0 {
		return nil, false
	}
	if index.byAbsolute != nil && show != showNameOther {
		episode, ok := index.byAbsolute[number]
		return episode, ok
	}
	if isDistinctiveSingleEpisodeTitle(title) {
		// A distinctive exact title can resolve absolute numbering without
		// inventing a cumulative order from potentially incomplete seasons.
		matches := index.byTitle[normalizeTitleForScoring(title)]
		if len(matches) != 1 {
			return nil, false
		}
		if len(index.byNumber[number]) > 0 && matches[0].EpisodeNumber != number {
			return nil, false
		}
		return matches[0], true
	}
	matches := index.byNumber[number]
	if show == showNameOther || show == showNameUnconfirmed && len(matches) != 1 {
		return nil, false
	}
	// Only season 1 reads the same under absolute and per-season numbering,
	// so Show - 05 is its episode 5 even when later seasons have one too. A
	// number found only in a later season exceeds every earlier season's
	// length, so an absolute reading would place it elsewhere. Requiring
	// season 1 also defers links while its metadata has not been stored yet.
	i := slices.IndexFunc(matches, func(episode *models.Episode) bool { return episode.SeasonNumber == 1 })
	if i < 0 || !isGenericEpisodeMatchTitle(title) && normalizeTitleForScoring(title) != normalizeTitleForScoring(matches[i].Title) {
		return nil, false
	}
	return matches[i], true
}

// showName says how a file with no season names its show. Only the show itself
// makes its number an absolute one: a later season numbered from 1 (Show II -
// 05, Show Final Season - 05) and an extra the parser read a number from
// (Show - NCOP 1, Show - OVA - 01, the recap Show - 05.5) say more.
type showName int

const (
	// showNameOther names more than the series, or something else.
	showNameOther showName = iota
	// showNameUnconfirmed is a title the series doesn't carry, such as a
	// romanized one, that its show folder agrees on. It may still be a later
	// season's own title.
	showNameUnconfirmed
	// showNameSeries is the series' title or original title.
	showNameSeries
)

// sequelLabelRe matches a normalized show title that ends like a later
// season's: Show 2, Show S2, Show Part 2, Show III, Show Final Season.
var sequelLabelRe = regexp.MustCompile(`(?:\d|(?:^| )(?:i{2,3}|iv|vi{0,3}|ix|x|season|cour))$`)

// unseasonedShowName compares the show titles a file's name and its show folder
// give (naming's EpisodeShowTitle and Title) with the series it is matched to.
// A file that gives none (05.mkv) goes by its folder.
func unseasonedShowName(fileTitle, folderTitle string, series *models.MediaItem) showName {
	if series == nil {
		return showNameOther
	}
	var titles []string
	for _, title := range []string{series.Title, series.OriginalTitle} {
		// Providers tell remakes apart by year: Show (2019).
		if title = normalizeTitleForScoring(title); title != "" {
			titles = append(titles, title, strings.TrimSuffix(title, " "+strconv.Itoa(series.Year)))
		}
	}
	extendsSeries := func(name string) bool {
		return slices.ContainsFunc(titles, func(title string) bool { return strings.HasPrefix(name, title+" ") })
	}
	folder := normalizeTitleForScoring(folderTitle)
	name := normalizeTitleForScoring(fileTitle)
	if name == "" {
		name = folder
	}
	switch {
	case !slices.Contains(titles, folder) && extendsSeries(folder) && sequelLabelRe.MatchString(folder):
		return showNameOther
	case slices.Contains(titles, name):
		return showNameSeries
	case name == folder && !extendsSeries(name) && !sequelLabelRe.MatchString(name):
		return showNameUnconfirmed
	default:
		return showNameOther
	}
}

// absoluteEpisodePositions numbers the regular provider episodes 1…N in their
// provider's default order (ProviderSeasonNumber, else the shown numbers).
func absoluteEpisodePositions(episodes []*models.Episode) map[int]*models.Episode {
	type placed struct {
		season, number int
		episode        *models.Episode
	}
	var regular []placed
	for _, episode := range episodes {
		if episode == nil || episode.Unlisted || strings.EqualFold(strings.TrimSpace(episode.MetadataSource), "scanner_fallback") {
			continue
		}
		season, number := episode.ProviderNumbers()
		if season <= 0 || number <= 0 {
			continue
		}
		regular = append(regular, placed{season, number, episode})
	}
	sort.SliceStable(regular, func(i, j int) bool {
		if regular[i].season != regular[j].season {
			return regular[i].season < regular[j].season
		}
		return regular[i].number < regular[j].number
	})
	positions := make(map[int]*models.Episode, len(regular))
	for i, p := range regular {
		positions[i+1] = p.episode
	}
	return positions
}
