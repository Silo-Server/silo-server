package tmdb

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strings"
)

// PersonCredit is one movie or series a person worked on, with every role
// they had on it: characters for cast credits, then jobs for crew credits.
type PersonCredit struct {
	MediaResult
	Roles []string
}

// Talk shows, news and reality TV list people as themselves; a credit there
// is an appearance, not a part in the title.
var appearanceGenres = []int{10763, 10764, 10767}

// The credits a title keeps in the library, as the TMDB metadata plugin
// stores them: the top billed cast and the directing, writing and
// production crew, plus a series' creators. A person's missing titles follow
// the same rule, so a title they would not be credited on once added does
// not appear as missing either.
const libraryCastLimit = 20

var libraryCrewDepartments = []string{"Directing", "Writing", "Production", "Creator"}

type personCreditEntry struct {
	ID           int     `json:"id"`
	MediaType    string  `json:"media_type"`
	Title        string  `json:"title"`
	Name         string  `json:"name"`
	Overview     string  `json:"overview"`
	PosterPath   string  `json:"poster_path"`
	BackdropPath string  `json:"backdrop_path"`
	ReleaseDate  string  `json:"release_date"`
	FirstAirDate string  `json:"first_air_date"`
	Popularity   float64 `json:"popularity"`
	VoteAverage  float64 `json:"vote_average"`
	GenreIDs     []int   `json:"genre_ids"`
	Character    string  `json:"character"`
	Order        *int    `json:"order"`
	EpisodeCount *int    `json:"episode_count"`
	Job          string  `json:"job"`
	Department   string  `json:"department"`
}

// minSeriesEpisodes is the fewest episodes a series credit needs to count.
// The library keeps a series' regular cast and crew (TMDB's series-level
// credits); a guest role or an episode's director has one or two.
const minSeriesEpisodes = 3

// isGuestCredit reports a series credit for too few episodes to be one the
// library keeps. A credit without an episode count is kept.
func isGuestCredit(entry personCreditEntry) bool {
	return entry.MediaType == "tv" && entry.EpisodeCount != nil && *entry.EpisodeCount < minSeriesEpisodes
}

type personCreditsResponse struct {
	Cast []personCreditEntry `json:"cast"`
	Crew []personCreditEntry `json:"crew"`
}

// PersonCredits lists the movies and series a TMDB person is credited on,
// one entry per title, newest first and undated titles last. Only the
// credits the library keeps for a title count (see libraryCastLimit), and
// appearances as themselves or in archive footage are left out. Results are
// cached for the response cache TTL.
func (c *Client) PersonCredits(ctx context.Context, personID int) ([]PersonCredit, error) {
	if personID <= 0 {
		return nil, fmt.Errorf("tmdb: person id must be > 0 (got %d)", personID)
	}
	path := fmt.Sprintf("/person/%d/combined_credits", personID)
	credits, err := c.cachedPersonCredits(ctx, path)
	if err != nil {
		return nil, err
	}
	out := make([]PersonCredit, len(credits))
	for i, credit := range credits {
		credit.Roles = slices.Clone(credit.Roles)
		out[i] = credit
	}
	return out, nil
}

// maxPersonCreditsBody bounds a combined-credits answer, which for a
// prolific voice actor or producer runs to several megabytes with overviews.
const maxPersonCreditsBody = 16 << 20

// maxCachedPersonCredits bounds how many people's credits stay cached; any
// person page reads them, so the set is otherwise open-ended.
const maxCachedPersonCredits = 1000

// cachedPersonCredits answers from the cache, or fetches once for every
// caller waiting on the same person and caches the normalized list.
func (c *Client) cachedPersonCredits(ctx context.Context, path string) ([]PersonCredit, error) {
	if cached, ok := c.personCreditsCache.Get(path); ok {
		return *cached, nil
	}
	value, err := c.sharedFetch(ctx, "person_credits:"+path, func(ctx context.Context) (any, error) {
		var resp personCreditsResponse
		if err := c.doGetLimited(ctx, path, &resp, maxPersonCreditsBody); err != nil {
			return nil, err
		}
		credits := normalizePersonCredits(resp)
		if c.responseCacheTTL > 0 {
			c.personCreditsCache.Set(path, &credits, c.responseCacheTTL)
		}
		return credits, nil
	})
	if err != nil {
		return nil, err
	}
	credits, ok := value.([]PersonCredit)
	if !ok {
		return nil, fmt.Errorf("tmdb: person credits fetch returned %T", value)
	}
	return credits, nil
}

// Silo-facing media types of a person credit.
const (
	creditMovie  = "movie"
	creditSeries = "series"
)

func normalizePersonCredits(resp personCreditsResponse) []PersonCredit {
	type key struct {
		mediaType string
		id        int
	}
	index := map[key]int{}
	var out []PersonCredit
	add := func(entry personCreditEntry, role string) {
		var mediaType string
		switch entry.MediaType {
		case creditMovie: // TMDB and Silo both say "movie"
			mediaType = creditMovie
		case "tv":
			mediaType = creditSeries
		default:
			return
		}
		if entry.ID <= 0 {
			return
		}
		k := key{mediaType, entry.ID}
		i, seen := index[k]
		if !seen {
			title, date := entry.Title, entry.ReleaseDate
			if mediaType == creditSeries {
				title, date = entry.Name, entry.FirstAirDate
			}
			index[k] = len(out)
			out = append(out, PersonCredit{MediaResult: MediaResult{
				ID: entry.ID, MediaType: mediaType, Title: title, Overview: entry.Overview,
				PosterPath: entry.PosterPath, BackdropPath: entry.BackdropPath, ReleaseDate: date,
				Year: releaseYear(date), Popularity: entry.Popularity, VoteAverage: entry.VoteAverage,
			}})
			i = len(out) - 1
		}
		if role = strings.TrimSpace(role); role != "" && !slices.Contains(out[i].Roles, role) {
			out[i].Roles = append(out[i].Roles, role)
		}
	}
	for _, entry := range resp.Cast {
		// Series credits carry no billing order; the library keeps a series'
		// regular cast, which TMDB lists here alongside guest roles.
		if isAppearance(entry) || isGuestCredit(entry) || (entry.Order != nil && *entry.Order >= libraryCastLimit) {
			continue
		}
		add(entry, entry.Character)
	}
	for _, entry := range resp.Crew {
		if !slices.Contains(libraryCrewDepartments, entry.Department) || (entry.Department != "Creator" && isGuestCredit(entry)) {
			continue
		}
		add(entry, entry.Job)
	}
	slices.SortStableFunc(out, func(a, b PersonCredit) int {
		// Undated titles (announced, in development) sort last.
		if (a.ReleaseDate == "") != (b.ReleaseDate == "") {
			if a.ReleaseDate == "" {
				return 1
			}
			return -1
		}
		if c := cmp.Compare(b.ReleaseDate, a.ReleaseDate); c != 0 {
			return c
		}
		return cmp.Compare(b.Popularity, a.Popularity)
	})
	return out
}

// archiveFootage marks the character of a credit for footage shot for another
// title, such as "Various Roles (archive footage) (uncredited)".
const archiveFootage = "(archive footage)"

// isAppearance reports a cast credit where the person plays themselves or is
// seen only in archive footage.
func isAppearance(entry personCreditEntry) bool {
	for _, genre := range entry.GenreIDs {
		if slices.Contains(appearanceGenres, genre) {
			return true
		}
	}
	character := strings.ToLower(strings.TrimSpace(entry.Character))
	if strings.Contains(character, archiveFootage) {
		return true
	}
	for _, self := range []string{"self", "himself", "herself", "themselves", "themself"} {
		if character == self || strings.HasPrefix(character, self+" ") || strings.HasPrefix(character, self+"(") {
			return true
		}
	}
	return false
}
