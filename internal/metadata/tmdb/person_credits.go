package tmdb

import (
	"context"
	"fmt"
	"slices"
	"strings"
)

// PersonCredit is one movie or series a person worked on, with their roles on
// it: characters, then crew jobs.
type PersonCredit struct {
	MediaResult
	Roles []string
}

// A person's titles follow the credits the TMDB metadata plugin stores for a
// library title, so that a title listed here usually credits the person once
// the library has it: the top billed cast, the directing, writing and
// production crew, and a series' creators. For a series it is an estimate. A
// filmography gives episode counts instead of billing, so one or two episodes
// count as a guest role, and the plugin stores only the credits TMDB gives for
// the series as a whole.
const (
	libraryCastLimit  = 20
	minSeriesEpisodes = 3
	// maxCachedPersonCredits bounds the cache: any person page can fill it.
	maxCachedPersonCredits = 1000
)

var (
	libraryCrewDepartments = []string{"Directing", "Writing", "Production", "Creator"}
	// News, reality and talk shows credit people as themselves.
	appearanceGenres = []int{10763, 10764, 10767}
	selfRoles        = []string{"self", "himself", "herself", "themselves", "themself"}
)

type personCredit struct {
	mediaMultiSearchResponse
	Adult        bool   `json:"adult"`
	GenreIDs     []int  `json:"genre_ids"`
	Order        *int   `json:"order"`
	EpisodeCount *int   `json:"episode_count"`
	Character    string `json:"character"`
	Job          string `json:"job"`
	Department   string `json:"department"`
}

type personCreditsResponse struct {
	Cast []personCredit `json:"cast"`
	Crew []personCredit `json:"crew"`
}

// PersonCredits lists the movies and series a TMDB person is credited on, one
// entry per title in no particular order. Appearances as themselves or in
// archive footage are left out, and so are adult titles, which this endpoint
// has no parameter to exclude. The answer is cached and shared: callers must
// not change it.
func (c *Client) PersonCredits(ctx context.Context, personID int) ([]PersonCredit, error) {
	if personID <= 0 {
		return nil, fmt.Errorf("tmdb: person id must be > 0 (got %d)", personID)
	}
	path := fmt.Sprintf("/person/%d/combined_credits", personID)
	if cached, ok := c.personCreditsCache.Get(path); ok {
		return *cached, nil
	}
	value, err := c.sharedFetch(ctx, "person_credits:"+path, func(ctx context.Context) (any, error) {
		var resp personCreditsResponse
		if err := c.doGetLimited(ctx, path, &resp, maxAggregateCreditsBody); err != nil {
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

func normalizePersonCredits(resp personCreditsResponse) []PersonCredit {
	type titleKey struct {
		mediaType string
		id        int
	}
	index := map[titleKey]int{}
	out := []PersonCredit{}
	add := func(credit personCredit, role string) {
		if credit.Adult {
			return
		}
		for _, title := range appendMultiResults(nil, []mediaMultiSearchResponse{credit.mediaMultiSearchResponse}) {
			key := titleKey{title.MediaType, title.ID}
			i, seen := index[key]
			if !seen {
				i = len(out)
				index[key] = i
				out = append(out, PersonCredit{MediaResult: title})
			}
			if role = strings.TrimSpace(role); role != "" && !slices.Contains(out[i].Roles, role) {
				out[i].Roles = append(out[i].Roles, role)
			}
		}
	}
	for _, credit := range resp.Cast {
		billedLow := credit.Order != nil && *credit.Order >= libraryCastLimit
		if !billedLow && !isGuestCredit(credit) && !isAppearance(credit) {
			add(credit, credit.Character)
		}
	}
	for _, credit := range resp.Crew {
		if slices.Contains(libraryCrewDepartments, credit.Department) &&
			(credit.Department == "Creator" || !isGuestCredit(credit)) {
			add(credit, credit.Job)
		}
	}
	return out
}

func isGuestCredit(credit personCredit) bool {
	return credit.MediaType == "tv" && credit.EpisodeCount != nil && *credit.EpisodeCount < minSeriesEpisodes
}

func isAppearance(credit personCredit) bool {
	if slices.ContainsFunc(credit.GenreIDs, func(id int) bool { return slices.Contains(appearanceGenres, id) }) {
		return true
	}
	character := strings.ToLower(credit.Character)
	if strings.Contains(character, "archive footage") {
		return true
	}
	// "Self", "Self - Host" and "Himself (uncredited)", but not "Selfridge".
	first := strings.FieldsFunc(character, func(r rune) bool { return r == ' ' || r == '(' })
	return len(first) > 0 && slices.Contains(selfRoles, first[0])
}
