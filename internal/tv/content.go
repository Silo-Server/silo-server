package tv

import (
	"bytes"
	"encoding/json"
	"fmt"
	"math"
	"slices"
	"strings"

	"github.com/Silo-Server/silo-server/internal/catalog"
)

// Bounds of what a channel's content names.
const (
	MaxContentCollections = 20
	MaxContentSeries      = 50
	MaxContentGroups      = 10
	MaxContentRules       = 30
)

// Members a refusal names, and the match that keeps only what every source
// or group holds.
const (
	fieldSourceCollections   = "sources.library_collection_ids"
	fieldPersonalCollections = "sources.personal_collection_ids"
	fieldFilterLibraries     = "filter.library_ids"
	fieldOrdering            = "ordering"
	matchAll                 = "all"
)

// contentVersion marks a stored rule as a Content. A stored object without
// it is a Selector, the shape channels had before.
const contentVersion = 2

// Media scopes of a channel: what of the titles it selects it plays.
const (
	ScopeMovies   = "movie"
	ScopeEpisodes = "series"
	ScopeBoth     = catalog.MediaScopeVideo
)

// Content is what a scheduled channel plays, stored in its rule:
//
//	{"version": 2,
//	 "sources": {"library_collection_ids": ["…"], "series_ids": ["…"]},
//	 "filter": {"media_scope": "video", "library_ids": [3], "match": "all",
//	            "groups": [{"match": "all", "rules": [{"field": "genre", "op": "is", "value": "Comedy"}]}]}}
//
// A channel plays the titles of its sources, or of the whole catalog when it
// names none, that its filter keeps. Server channels apply access when
// reading the timeline. Personal channels also apply it at selection time.
//
// The object leaves room beside sources and filter: a later member (blocks
// by time of day) is a new key, not a new shape.
type Content struct {
	Sources ContentSources `json:"sources"`
	// Filter is the shared catalog rule language, without its sort and
	// limit. Nil keeps every title of the sources. Its media scope says what
	// is played of the titles kept, the sources' included: movies, the
	// episodes of series, or both.
	Filter *catalog.QueryDefinition `json:"filter,omitempty"`
	// Episodes narrows the episodes of the series that play. It says nothing
	// of movies.
	Episodes *EpisodeChoice `json:"episodes,omitempty"`
	// Versions keeps movies and episodes by whether they have a version in
	// 4K. It chooses what is scheduled, not the version a viewer gets.
	Versions VersionChoice `json:"versions,omitempty"`
	// Rotation is how a shuffle takes turns. Nil is a rule stored before
	// rotations, or one that is not shuffled.
	Rotation *Rotation `json:"rotation,omitempty"`
}

// VersionChoice is which movies and episodes play by the versions they have.
type VersionChoice string

const (
	// VersionsAny plays them all. It is stored as no choice.
	VersionsAny VersionChoice = "any"
	// VersionsSkip4KOnly leaves out those that exist only in 4K.
	VersionsSkip4KOnly VersionChoice = "skip_4k_only"
	// VersionsHas4K plays only those with a version in 4K.
	VersionsHas4K VersionChoice = "has_4k"
)

// Bounds of an EpisodeChoice.
const (
	MaxMentions        = 10
	maxMentionLen      = 100
	MaxSeasonsPerShow  = 200
	maxSeasonNumber    = 100000
	fieldEpisodeSeason = "episodes.seasons"
)

// EpisodeChoice is which episodes of a channel's series play.
type EpisodeChoice struct {
	// SkipSpecials leaves out season 0, except of a series whose Seasons
	// name it.
	SkipSpecials bool `json:"skip_specials,omitempty"`
	// Mentions keeps the episodes whose title or description has any of
	// these words or phrases, whole and in any case.
	Mentions []string `json:"mentions,omitempty"`
	// Seasons keeps only these seasons of the series they name, each one of
	// the content's own series.
	Seasons []SeasonChoice `json:"seasons,omitempty"`
}

// SeasonChoice is the seasons of one series that play.
type SeasonChoice struct {
	SeriesID string `json:"series_id"`
	Seasons  []int  `json:"seasons"`
}

func (e EpisodeChoice) isZero() bool {
	return !e.SkipSpecials && len(e.Mentions) == 0 && len(e.Seasons) == 0
}

// normalizeEpisodes validates which episodes of series play.
func normalizeEpisodes(choice EpisodeChoice, series []string) (*EpisodeChoice, error) {
	if len(choice.Mentions) > MaxMentions {
		return nil, &FieldError{Field: "episodes.mentions", Detail: fmt.Sprintf("must have at most %d entries", MaxMentions)}
	}
	for i, words := range choice.Mentions {
		if !validSelectorText(words) || len(words) > maxMentionLen || slices.Contains(choice.Mentions[:i], words) {
			return nil, &FieldError{Field: fmt.Sprintf("episodes.mentions[%d]", i), Detail: fmt.Sprintf("must be distinct, trimmed and at most %d bytes", maxMentionLen)}
		}
	}
	for i, show := range choice.Seasons {
		at := fmt.Sprintf("%s[%d]", fieldEpisodeSeason, i)
		if !slices.Contains(series, show.SeriesID) || slices.ContainsFunc(choice.Seasons[:i], func(other SeasonChoice) bool { return other.SeriesID == show.SeriesID }) {
			return nil, &FieldError{Field: at + ".series_id", Detail: "must be one of sources.series_ids, named once"}
		}
		if len(show.Seasons) == 0 || len(show.Seasons) > MaxSeasonsPerShow {
			return nil, &FieldError{Field: at + ".seasons", Detail: fmt.Sprintf("must have 1 to %d entries", MaxSeasonsPerShow)}
		}
		for j, season := range show.Seasons {
			if season < 0 || season > maxSeasonNumber || slices.Contains(show.Seasons[:j], season) {
				return nil, &FieldError{Field: at + ".seasons", Detail: "must be distinct season numbers"}
			}
		}
	}
	if choice.isZero() {
		return nil, nil
	}
	return &choice, nil
}

// ContentSources are the places a channel takes titles from.
type ContentSources struct {
	// Match is "any" (the default: a title of any source plays) or "all" (a
	// title plays only when every source holds it).
	Match string `json:"match,omitempty"`
	// LibraryCollectionIDs are library collections of any kind: manual,
	// smart, or synced from a list. They are not TV collections.
	LibraryCollectionIDs []string `json:"library_collection_ids,omitempty"`
	// PersonalCollectionIDs are resolved only for a personal channel's owner.
	PersonalCollectionIDs []string `json:"personal_collection_ids,omitempty"`
	// SeriesIDs are series whose episodes play.
	SeriesIDs []string `json:"series_ids,omitempty"`
}

func (s ContentSources) count() int {
	return len(s.LibraryCollectionIDs) + len(s.PersonalCollectionIDs) + len(s.SeriesIDs)
}

func (s ContentSources) empty() bool { return s.count() == 0 }

// Scope is the content's media scope.
func (c Content) Scope() string {
	if c.Filter == nil || c.Filter.MediaScope == "" {
		return ScopeBoth
	}
	return c.Filter.MediaScope
}

// LibraryIDs are the libraries the content is narrowed to: titles of them,
// and of each title only the files stored in them.
func (c Content) LibraryIDs() []int {
	if c.Filter == nil {
		return nil
	}
	return c.Filter.LibraryIDs
}

// IsEmpty reports content that names nothing to play: no source, no library
// and no complete rule. Such content selects nothing; it never means "the
// whole catalog".
func (c Content) IsEmpty() bool {
	return c.Sources.empty() && len(c.LibraryIDs()) == 0 && (c.Filter == nil || !c.Filter.HasCompleteRule())
}

// ListOrderCollection is the one library collection the content takes its
// titles from, when that is its only source: the collection whose own order
// RuleOrderingCollection plays.
func (c Content) ListOrderCollection() (string, bool) {
	if len(c.Sources.LibraryCollectionIDs) != 1 || len(c.Sources.PersonalCollectionIDs) != 0 || len(c.Sources.SeriesIDs) != 0 {
		return "", false
	}
	return c.Sources.LibraryCollectionIDs[0], true
}

// selection is the content as the catalog answers it.
func (c Content) selection() catalog.TitleSelection {
	return catalog.TitleSelection{
		Types:         catalog.MediaScopeItemTypes(c.Scope()),
		ContentIDs:    c.Sources.SeriesIDs,
		CollectionIDs: c.Sources.LibraryCollectionIDs,
		SourcesAll:    c.Sources.Match == matchAll,
		Filter:        c.Filter,
	}
}

// RuleContent is a rule's stored selector, read: a Content, and for a rule
// stored before Content existed also the Selector it was stored as. Such a
// rule is answered the way it always was (CatalogCandidates), so reading
// both shapes changes no channel's timeline; Content is then what the
// selector means in the new shape, for an editor.
type RuleContent struct {
	Content Content
	// Legacy is the stored selector of a rule that is not stored as Content.
	Legacy *Selector
}

// IsEmpty reports a rule that selects nothing.
func (r RuleContent) IsEmpty() bool {
	if r.Legacy != nil {
		return r.Legacy.IsEmpty()
	}
	return r.Content.IsEmpty()
}

// ParseRuleContent reads a stored rule selector of either shape.
func ParseRuleContent(raw json.RawMessage) (RuleContent, error) {
	var probe struct {
		Version int `json:"version"`
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || json.Unmarshal(trimmed, &probe) != nil || probe.Version == 0 {
		selector, err := ParseSelector(raw)
		if err != nil {
			return RuleContent{}, err
		}
		return RuleContent{Content: selector.Content(), Legacy: &selector}, nil
	}
	if probe.Version != contentVersion {
		return RuleContent{}, fmt.Errorf("%w: rule content has version %d, which this server does not read", ErrInvalidInput, probe.Version)
	}
	var content Content
	if err := json.Unmarshal(trimmed, &content); err != nil {
		return RuleContent{}, fmt.Errorf("%w: rule content is not readable: %w", ErrInvalidInput, err)
	}
	content, err := NormalizeContent(content)
	if err != nil {
		return RuleContent{}, err
	}
	return RuleContent{Content: content}, nil
}

// MarshalContent is the stored form of content: its sources and, of its
// filter, the members a channel reads.
func MarshalContent(content Content) json.RawMessage {
	type storedFilter struct {
		LibraryIDs []int                `json:"library_ids,omitempty"`
		MediaScope string               `json:"media_scope"`
		Match      string               `json:"match"`
		Groups     []catalog.QueryGroup `json:"groups"`
	}
	stored := struct {
		Version  int            `json:"version"`
		Sources  ContentSources `json:"sources"`
		Filter   *storedFilter  `json:"filter,omitempty"`
		Episodes *EpisodeChoice `json:"episodes,omitempty"`
		Versions VersionChoice  `json:"versions,omitempty"`
		Rotation *Rotation      `json:"rotation,omitempty"`
	}{Version: contentVersion, Sources: content.Sources, Episodes: content.Episodes, Versions: content.Versions, Rotation: content.Rotation}
	if f := content.Filter; f != nil {
		stored.Filter = &storedFilter{LibraryIDs: f.LibraryIDs, MediaScope: f.MediaScope, Match: f.Match, Groups: f.Groups}
		if stored.Filter.Groups == nil {
			stored.Filter.Groups = []catalog.QueryGroup{}
		}
	}
	raw, err := json.Marshal(stored)
	if err != nil {
		// A rule value that does not encode did not come from JSON, as every
		// stored one does. Stored empty, the rule selects nothing.
		return json.RawMessage(`{"version":2,"sources":{}}`)
	}
	return raw
}

// Content is what the selector means as a Content. A selector's members
// narrow each other, so one that names both a series and a collection keeps
// the titles in both.
func (s Selector) Content() Content {
	var content Content
	if s.LibraryCollectionID != "" {
		content.Sources.LibraryCollectionIDs = []string{s.LibraryCollectionID}
	}
	if s.SeriesID != "" {
		content.Sources.SeriesIDs = []string{s.SeriesID}
	}
	if s.LibraryCollectionID != "" && s.SeriesID != "" {
		content.Sources.Match = matchAll
	}
	if len(s.LibraryIDs) == 0 && len(s.Genres) == 0 {
		return content
	}
	filter := catalog.QueryDefinition{MediaScope: ScopeBoth, Match: matchAll, LibraryIDs: slices.Clone(s.LibraryIDs), Groups: []catalog.QueryGroup{}}
	if len(s.Genres) > 0 {
		group := catalog.QueryGroup{Match: "any"}
		for _, genre := range s.Genres {
			group.Rules = append(group.Rules, catalog.QueryRule{Field: "genre", Op: "is", Value: genre})
		}
		filter.Groups = append(filter.Groups, group)
	}
	content.Filter = &filter
	return content
}

// NormalizeContent validates content and returns it in its stored form. An
// error is a *FieldError naming the member, as the admin routes spell it.
func NormalizeContent(content Content) (Content, error) {
	switch content.Sources.Match {
	case "", "any":
		content.Sources.Match = ""
	case matchAll:
	default:
		return Content{}, &FieldError{Field: "sources.match", Detail: "must be any or all"}
	}
	for _, list := range []struct {
		field string
		ids   []string
		limit int
	}{
		{fieldSourceCollections, content.Sources.LibraryCollectionIDs, MaxContentCollections},
		{fieldPersonalCollections, content.Sources.PersonalCollectionIDs, MaxContentCollections},
		{"sources.series_ids", content.Sources.SeriesIDs, MaxContentSeries},
	} {
		if len(list.ids) > list.limit {
			return Content{}, &FieldError{Field: list.field, Detail: fmt.Sprintf("must have at most %d entries", list.limit)}
		}
		for i, id := range list.ids {
			if !validSelectorText(id) || slices.Contains(list.ids[:i], id) {
				return Content{}, &FieldError{Field: list.field, Detail: "must be distinct ids"}
			}
		}
	}
	if len(content.Sources.LibraryCollectionIDs)+len(content.Sources.PersonalCollectionIDs) > MaxContentCollections {
		return Content{}, &FieldError{Field: "sources", Detail: fmt.Sprintf("must name at most %d collections in all", MaxContentCollections)}
	}
	if content.Episodes != nil {
		episodes, err := normalizeEpisodes(*content.Episodes, content.Sources.SeriesIDs)
		if err != nil {
			return Content{}, err
		}
		content.Episodes = episodes
	}
	switch content.Versions {
	case "", VersionsAny:
		content.Versions = ""
	case VersionsSkip4KOnly, VersionsHas4K:
	default:
		return Content{}, &FieldError{Field: "versions", Detail: "must be any, skip_4k_only or has_4k"}
	}
	if content.Rotation != nil {
		rotation, err := content.Rotation.normalized()
		if err != nil {
			return Content{}, err
		}
		content.Rotation = &rotation
	}
	if content.Filter == nil {
		return content, nil
	}
	filter := content.Filter.Normalize()
	if filter.Sort.Field != "" && content.Filter.Sort.Field != "" || filter.Limit != nil {
		return Content{}, &FieldError{Field: "filter", Detail: "takes no sort and no limit: a channel's order is its ordering"}
	}
	filter.Sort = catalog.QuerySort{}
	switch filter.MediaScope {
	case "":
		filter.MediaScope = ScopeBoth
	case ScopeMovies, ScopeEpisodes, ScopeBoth:
	default:
		return Content{}, &FieldError{Field: "filter.media_scope", Detail: "must be movie, series or video"}
	}
	if len(filter.LibraryIDs) > maxSelectorLibraries {
		return Content{}, &FieldError{Field: fieldFilterLibraries, Detail: fmt.Sprintf("must have at most %d entries", maxSelectorLibraries)}
	}
	for _, id := range filter.LibraryIDs {
		if id <= 0 || id > math.MaxInt32 {
			return Content{}, &FieldError{Field: fieldFilterLibraries, Detail: "must be positive library ids"}
		}
	}
	if len(filter.Groups) > MaxContentGroups {
		return Content{}, &FieldError{Field: "filter.groups", Detail: fmt.Sprintf("must have at most %d entries", MaxContentGroups)}
	}
	// Older selectors accept up to 50 genres. Keep their equivalent
	// filter editable without raising the limit on arbitrary predicates.
	limit := MaxContentRules
	if len(filter.Groups) == 1 && filter.Groups[0].Match == "any" && !slices.ContainsFunc(filter.Groups[0].Rules, func(rule catalog.QueryRule) bool {
		return rule.Field != "genre" || rule.Op != "is"
	}) {
		limit = maxSelectorGenres
	}
	rules := 0
	for i, group := range filter.Groups {
		for j, rule := range group.Rules {
			if rules++; rules > limit {
				return Content{}, &FieldError{Field: "filter.groups", Detail: fmt.Sprintf("must hold at most %d rules in all", limit)}
			}
			if catalog.QueryFieldRequiresProfile(rule.Field) {
				return Content{}, &FieldError{
					Field:  fmt.Sprintf("filter.groups[%d].rules[%d].field", i, j),
					Detail: rule.Field + " is different for each viewer, and a channel plays the same for everyone",
				}
			}
		}
	}
	if err := filter.ValidateWithOptions(false, false); err != nil {
		// The catalog's message leads with the member it is about.
		field, detail := "filter", err.Error()
		if member, rest, ok := strings.Cut(detail, " "); ok && strings.HasPrefix(member, "groups[") {
			field, detail = "filter."+strings.TrimSuffix(member, ":"), rest
		}
		return Content{}, &FieldError{Field: field, Detail: detail}
	}
	content.Filter = &filter
	return content, nil
}
