// Package conditions says which requests a rule applies to. The built-in
// request router and the rules of a request plugin share it.
package conditions

import (
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/metadata/showstatus"
)

const (
	mediaMovie  = "movie"
	mediaSeries = "series"
)

var (
	languageCode = regexp.MustCompile(`^[a-z]{2,3}$`)
	countryCode  = regexp.MustCompile(`^[A-Z]{2}$`)
)

// Facts is what rules can match a title on. The built-in router stores them
// with a request when it is created, so rules evaluate the same way at
// approval, on another server, or after TMDB changes.
type Facts struct {
	GenreIDs         []int    `json:"genre_ids,omitempty"`
	KeywordIDs       []int    `json:"keyword_ids,omitempty"`
	OriginalLanguage string   `json:"original_language,omitempty"`
	OriginCountries  []string `json:"origin_countries,omitempty"`
	Year             int      `json:"year,omitempty"`
	// NetworkIDs are a series' networks; CompanyIDs a movie's studios.
	NetworkIDs []int `json:"network_ids,omitempty"`
	CompanyIDs []int `json:"company_ids,omitempty"`
	Anime      bool  `json:"anime,omitempty"`
	// ContentRating is the title's US rating ("PG", "TV-14"), or, when it
	// has none, its own country's prefixed with the country ("JP:PG12"); ""
	// when TMDB has neither, nil when it was never looked up (requests from
	// before it was captured).
	ContentRating *string `json:"content_rating,omitempty"`
	// SeriesStatus is a series' lifecycle status in the catalog's terms
	// (showstatus: "returning", "ended", ...); "" when TMDB has none, nil for
	// a movie or a series captured before status was. It is read once, when
	// the request is made: a show that ends later keeps its route.
	SeriesStatus *string `json:"series_status,omitempty"`
	// CapturedAt is unset on requests from before capture, which is how
	// routing tells "no facts yet" from a title TMDB knows little about.
	CapturedAt *time.Time `json:"captured_at,omitempty"`
}

// Captured reports whether the facts were ever read from TMDB.
func (f Facts) Captured() bool { return f.CapturedAt != nil }

// Conditions narrow a rule to some requests. Every set field must match
// (AND); a list matches when the request has any of its values (OR), and an
// exclude list when it has none of them. An empty condition set matches
// everything.
type Conditions struct {
	Anime             *bool    `json:"anime,omitempty"`
	GenreIDs          []int    `json:"genre_ids,omitempty"`
	KeywordIDs        []int    `json:"keyword_ids,omitempty"`
	OriginalLanguages []string `json:"original_languages,omitempty"`
	OriginCountries   []string `json:"origin_countries,omitempty"`
	// YearFrom and YearTo bound the release (or first-air) year, inclusive;
	// a decade is 1980-1989.
	YearFrom         int   `json:"year_from,omitempty"`
	YearTo           int   `json:"year_to,omitempty"`
	NetworkIDs       []int `json:"network_ids,omitempty"`
	CompanyIDs       []int `json:"company_ids,omitempty"`
	RequesterUserIDs []int `json:"requester_user_ids,omitempty"`
	// SeriesStatuses match a series' status as the catalog spells it
	// (showstatus.Known). A series with no TMDB status has none of them, so
	// it fails a status list and passes an exclude one.
	SeriesStatuses []string `json:"series_statuses,omitempty"`

	ExcludeGenreIDs          []int    `json:"exclude_genre_ids,omitempty"`
	ExcludeKeywordIDs        []int    `json:"exclude_keyword_ids,omitempty"`
	ExcludeOriginalLanguages []string `json:"exclude_original_languages,omitempty"`
	ExcludeOriginCountries   []string `json:"exclude_origin_countries,omitempty"`
	ExcludeNetworkIDs        []int    `json:"exclude_network_ids,omitempty"`
	ExcludeCompanyIDs        []int    `json:"exclude_company_ids,omitempty"`
	ExcludeRequesterUserIDs  []int    `json:"exclude_requester_user_ids,omitempty"`
	ExcludeSeriesStatuses    []string `json:"exclude_series_statuses,omitempty"`
	// MaxContentRating matches titles whose rating is at most this one ("PG"
	// takes G and PG), by minimum age: the US rating, or the title's own
	// country's when it has no US one. A title with neither does not match,
	// as a parental ceiling treats it.
	MaxContentRating string `json:"max_content_rating,omitempty"`
}

// Condition keys, as the JSON fields name them; Unmet reports them.
const (
	condAnime                    = "anime"
	condGenreIDs                 = "genre_ids"
	condKeywordIDs               = "keyword_ids"
	condOriginalLanguages        = "original_languages"
	condOriginCountries          = "origin_countries"
	condYearFrom                 = "year_from"
	condYearTo                   = "year_to"
	condNetworkIDs               = "network_ids"
	condCompanyIDs               = "company_ids"
	condRequesterUserIDs         = "requester_user_ids"
	condSeriesStatuses           = "series_statuses"
	condExcludeGenreIDs          = "exclude_genre_ids"
	condExcludeKeywordIDs        = "exclude_keyword_ids"
	condExcludeOriginalLanguages = "exclude_original_languages"
	condExcludeOriginCountries   = "exclude_origin_countries"
	condExcludeNetworkIDs        = "exclude_network_ids"
	condExcludeCompanyIDs        = "exclude_company_ids"
	condExcludeRequesterUserIDs  = "exclude_requester_user_ids"
	condExcludeSeriesStatuses    = "exclude_series_statuses"
	condMaxContentRating         = "max_content_rating"
)

// Matches reports whether a request for a title with these facts satisfies
// every set condition. requester is the account that asks.
func (c Conditions) Matches(facts Facts, requester int) bool {
	return len(c.Unmet(facts, requester)) == 0
}

// MatchesRequester reports whether the conditions about who asks are met. The
// title is not needed for these.
func (c Conditions) MatchesRequester(requester int) bool {
	return Conditions{RequesterUserIDs: c.RequesterUserIDs, ExcludeRequesterUserIDs: c.ExcludeRequesterUserIDs}.Matches(Facts{}, requester)
}

// Unmet lists the set conditions a request fails, by key, in a fixed order.
// Routing and the admin preview's explanation share it.
func (c Conditions) Unmet(f Facts, requester int) []string {
	language := []string{f.OriginalLanguage}
	var status []string
	if f.SeriesStatus != nil {
		status = []string{*f.SeriesStatus}
	}
	var out []string
	fail := func(failed bool, key string) {
		if failed {
			out = append(out, key)
		}
	}
	fail(c.Anime != nil && *c.Anime != f.Anime, condAnime)
	fail(len(c.GenreIDs) > 0 && !anyInt(c.GenreIDs, f.GenreIDs), condGenreIDs)
	fail(len(c.KeywordIDs) > 0 && !anyInt(c.KeywordIDs, f.KeywordIDs), condKeywordIDs)
	fail(len(c.OriginalLanguages) > 0 && !anyFold(c.OriginalLanguages, language), condOriginalLanguages)
	fail(len(c.OriginCountries) > 0 && !anyFold(c.OriginCountries, f.OriginCountries), condOriginCountries)
	fail(c.YearFrom > 0 && (f.Year == 0 || f.Year < c.YearFrom), condYearFrom)
	fail(c.YearTo > 0 && (f.Year == 0 || f.Year > c.YearTo), condYearTo)
	fail(len(c.NetworkIDs) > 0 && !anyInt(c.NetworkIDs, f.NetworkIDs), condNetworkIDs)
	fail(len(c.CompanyIDs) > 0 && !anyInt(c.CompanyIDs, f.CompanyIDs), condCompanyIDs)
	fail(len(c.RequesterUserIDs) > 0 && !slices.Contains(c.RequesterUserIDs, requester), condRequesterUserIDs)
	fail(len(c.SeriesStatuses) > 0 && !anyFold(c.SeriesStatuses, status), condSeriesStatuses)
	fail(anyInt(c.ExcludeGenreIDs, f.GenreIDs), condExcludeGenreIDs)
	fail(anyInt(c.ExcludeKeywordIDs, f.KeywordIDs), condExcludeKeywordIDs)
	fail(anyFold(c.ExcludeOriginalLanguages, language), condExcludeOriginalLanguages)
	fail(anyFold(c.ExcludeOriginCountries, f.OriginCountries), condExcludeOriginCountries)
	fail(anyInt(c.ExcludeNetworkIDs, f.NetworkIDs), condExcludeNetworkIDs)
	fail(anyInt(c.ExcludeCompanyIDs, f.CompanyIDs), condExcludeCompanyIDs)
	fail(slices.Contains(c.ExcludeRequesterUserIDs, requester) && requester != 0, condExcludeRequesterUserIDs)
	fail(anyFold(c.ExcludeSeriesStatuses, status), condExcludeSeriesStatuses)
	fail(c.MaxContentRating != "" && !ratingWithin(f.ContentRating, c.MaxContentRating), condMaxContentRating)
	return out
}

// ratingWithin reports whether a title's rating is at most the ceiling, by each
// rating's own minimum age (not the parental-control tiers, which would let
// "TV-Y7 or lower" take TV-PG). An unknown or unrated title is not.
func ratingWithin(rating *string, ceiling string) bool {
	if rating == nil || strings.TrimSpace(*rating) == "" {
		return false
	}
	maxAge, ok := RatingAge(ceiling)
	if !ok {
		return false
	}
	age, ok := RatingAge(*rating)
	return ok && age <= maxAge
}

// RatingAge is the minimum age of a rating, on its own country's scale.
func RatingAge(rating string) (int, bool) {
	_, age, ok := access.Normalize(rating)
	if !ok || age == nil {
		return 0, false
	}
	return *age, true
}

func anyInt(want, have []int) bool {
	for _, v := range have {
		if slices.Contains(want, v) {
			return true
		}
	}
	return false
}

func anyFold(want, have []string) bool {
	for _, v := range have {
		for _, w := range want {
			if v != "" && strings.EqualFold(v, w) {
				return true
			}
		}
	}
	return false
}

// Normalized returns the conditions as they are stored: codes in their usual
// case, lists without duplicates.
func (c Conditions) Normalized() Conditions {
	lower := func(values []string) []string {
		var out []string
		for _, v := range values {
			if v = strings.ToLower(strings.TrimSpace(v)); v != "" && !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
		return out
	}
	upper := func(values []string) []string {
		var out []string
		for _, v := range values {
			if v = strings.ToUpper(strings.TrimSpace(v)); v != "" && !slices.Contains(out, v) {
				out = append(out, v)
			}
		}
		return out
	}
	ids := func(values []int) []int {
		out := slices.Clone(values)
		slices.Sort(out)
		return slices.Compact(out)
	}
	c.GenreIDs, c.KeywordIDs = ids(c.GenreIDs), ids(c.KeywordIDs)
	c.NetworkIDs, c.CompanyIDs = ids(c.NetworkIDs), ids(c.CompanyIDs)
	c.RequesterUserIDs = ids(c.RequesterUserIDs)
	c.OriginalLanguages, c.OriginCountries = lower(c.OriginalLanguages), upper(c.OriginCountries)
	c.ExcludeGenreIDs, c.ExcludeKeywordIDs = ids(c.ExcludeGenreIDs), ids(c.ExcludeKeywordIDs)
	c.ExcludeNetworkIDs, c.ExcludeCompanyIDs = ids(c.ExcludeNetworkIDs), ids(c.ExcludeCompanyIDs)
	c.ExcludeRequesterUserIDs = ids(c.ExcludeRequesterUserIDs)
	c.ExcludeOriginalLanguages, c.ExcludeOriginCountries = lower(c.ExcludeOriginalLanguages), upper(c.ExcludeOriginCountries)
	c.SeriesStatuses, c.ExcludeSeriesStatuses = lower(c.SeriesStatuses), lower(c.ExcludeSeriesStatuses)
	c.MaxContentRating = strings.TrimSpace(c.MaxContentRating)
	return c
}

// msgIncludedAndExcluded refuses a value both wanted and excluded, which
// makes a rule match nothing.
const msgIncludedAndExcluded = "Remove the values that are in both \u201cis any of\u201d and \u201cis none of\u201d."

// Validate reports what is wrong with the conditions of a rule for this media
// type, by field ("conditions.<key>"). An empty media type, which the caller
// refuses itself, is not held against them.
func (c Conditions) Validate(mediaType string, fields map[string]string) {
	for field, values := range map[string][]int{
		condGenreIDs: c.GenreIDs, condKeywordIDs: c.KeywordIDs, condNetworkIDs: c.NetworkIDs,
		condCompanyIDs: c.CompanyIDs, condRequesterUserIDs: c.RequesterUserIDs,
		condExcludeGenreIDs: c.ExcludeGenreIDs, condExcludeKeywordIDs: c.ExcludeKeywordIDs,
		condExcludeNetworkIDs: c.ExcludeNetworkIDs, condExcludeCompanyIDs: c.ExcludeCompanyIDs,
		condExcludeRequesterUserIDs: c.ExcludeRequesterUserIDs,
	} {
		for _, v := range values {
			if v <= 0 {
				fields["conditions."+field] = "IDs must be positive."
				break
			}
		}
	}
	for field, values := range map[string][]string{condOriginalLanguages: c.OriginalLanguages, condExcludeOriginalLanguages: c.ExcludeOriginalLanguages} {
		for _, v := range values {
			if !languageCode.MatchString(v) {
				fields["conditions."+field] = "Use ISO 639-1 language codes such as ja or en."
				break
			}
		}
	}
	for field, values := range map[string][]string{condOriginCountries: c.OriginCountries, condExcludeOriginCountries: c.ExcludeOriginCountries} {
		for _, v := range values {
			if !countryCode.MatchString(v) {
				fields["conditions."+field] = "Use ISO 3166-1 country codes such as JP or US."
				break
			}
		}
	}
	validateSeriesStatuses(c, mediaType, fields)
	validateMediaType(c, mediaType, fields)
	// A value both wanted and excluded makes the rule match nothing.
	overlaps := slices.ContainsFunc(c.GenreIDs, func(v int) bool { return slices.Contains(c.ExcludeGenreIDs, v) }) ||
		slices.ContainsFunc(c.KeywordIDs, func(v int) bool { return slices.Contains(c.ExcludeKeywordIDs, v) }) ||
		slices.ContainsFunc(c.NetworkIDs, func(v int) bool { return slices.Contains(c.ExcludeNetworkIDs, v) }) ||
		slices.ContainsFunc(c.CompanyIDs, func(v int) bool { return slices.Contains(c.ExcludeCompanyIDs, v) }) ||
		slices.ContainsFunc(c.RequesterUserIDs, func(v int) bool { return slices.Contains(c.ExcludeRequesterUserIDs, v) }) ||
		slices.ContainsFunc(c.OriginalLanguages, func(v string) bool { return slices.Contains(c.ExcludeOriginalLanguages, v) }) ||
		slices.ContainsFunc(c.OriginCountries, func(v string) bool { return slices.Contains(c.ExcludeOriginCountries, v) })
	if overlaps {
		fields["conditions"] = msgIncludedAndExcluded
	}
	if c.MaxContentRating != "" {
		if _, ok := RatingAge(c.MaxContentRating); !ok {
			fields["conditions."+condMaxContentRating] = "Choose a rating such as G, PG, PG-13 or TV-Y7."
		}
	}
	for field, year := range map[string]int{"year_from": c.YearFrom, "year_to": c.YearTo} {
		if year != 0 && (year < 1870 || year > 2200) {
			fields["conditions."+field] = "Use a year between 1870 and 2200."
		}
	}
	if c.YearFrom != 0 && c.YearTo != 0 && c.YearFrom > c.YearTo {
		fields["conditions.year_to"] = "The end year comes before the start year."
	}
}

// validateSeriesStatuses checks the status conditions: series rules only,
// statuses as the catalog spells them, none both wanted and excluded.
func validateSeriesStatuses(c Conditions, mediaType string, fields map[string]string) {
	for field, values := range map[string][]string{condSeriesStatuses: c.SeriesStatuses, condExcludeSeriesStatuses: c.ExcludeSeriesStatuses} {
		switch {
		case len(values) > 0 && mediaType != mediaSeries && mediaType != "":
			fields["conditions."+field] = "Only series rules can match on status."
		case slices.ContainsFunc(values, func(v string) bool { return !slices.Contains(showstatus.Known, v) }):
			fields["conditions."+field] = "Use the statuses " + strings.Join(showstatus.Known, ", ") + "."
		}
	}
	if slices.ContainsFunc(c.SeriesStatuses, func(v string) bool { return slices.Contains(c.ExcludeSeriesStatuses, v) }) {
		fields["conditions"] = msgIncludedAndExcluded
	}
}

// Empty reports conditions that narrow nothing.
func (c Conditions) Empty() bool {
	lists := len(c.GenreIDs) + len(c.KeywordIDs) + len(c.OriginalLanguages) + len(c.OriginCountries) +
		len(c.NetworkIDs) + len(c.CompanyIDs) + len(c.RequesterUserIDs) +
		len(c.ExcludeGenreIDs) + len(c.ExcludeKeywordIDs) + len(c.ExcludeOriginalLanguages) +
		len(c.ExcludeOriginCountries) + len(c.ExcludeNetworkIDs) + len(c.ExcludeCompanyIDs) +
		len(c.ExcludeRequesterUserIDs) + len(c.SeriesStatuses) + len(c.ExcludeSeriesStatuses)
	return c.Anime == nil && lists == 0 && c.YearFrom == 0 && c.YearTo == 0 && c.MaxContentRating == ""
}

// Kinds of condition, as the rule editor names them.
const (
	KindAnime     = "anime"
	KindGenre     = "genre"
	KindLanguage  = "language"
	KindCountry   = "country"
	KindYear      = "year"
	KindStatus    = "status"
	KindRating    = "rating"
	KindNetwork   = "network"
	KindStudio    = "studio"
	KindRequester = "requester"
	KindKeyword   = "keyword"
)

// Kinds lists the kinds of condition a rule for this media type can have. Silo
// looks movies and series up; of any other title it knows what the plugin said.
func Kinds(mediaType string) []string {
	switch mediaType {
	case mediaMovie:
		return []string{KindAnime, KindGenre, KindLanguage, KindCountry, KindYear, KindRating, KindStudio, KindRequester, KindKeyword}
	case mediaSeries:
		return []string{KindAnime, KindGenre, KindLanguage, KindCountry, KindYear, KindStatus, KindRating, KindNetwork, KindRequester, KindKeyword}
	}
	return []string{KindYear, KindRating, KindRequester}
}

// NeedsLookup reports whether a movie or series has to be looked up to judge
// the conditions. Its year and who asks for it are known without.
func (c Conditions) NeedsLookup() bool {
	c.YearFrom, c.YearTo, c.RequesterUserIDs, c.ExcludeRequesterUserIDs = 0, 0, nil, nil
	return !c.Empty()
}

// validateMediaType refuses what Silo cannot know of a title it does not look
// up: the rule would never match, or always.
func validateMediaType(c Conditions, mediaType string, fields map[string]string) {
	if mediaType == "" || mediaType == mediaMovie || mediaType == mediaSeries {
		return
	}
	c.MaxContentRating = ""
	if c.NeedsLookup() {
		fields["conditions"] = "Rules for this kind of title can only match on year, rating, and who is asking."
	}
}
