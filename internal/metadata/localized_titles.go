package metadata

import (
	"context"
	"fmt"
	"slices"
	"strings"

	"golang.org/x/text/language"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/models"
	"github.com/Silo-Server/silo-server/internal/titleutil"
)

// regionalTitleLanguages are the regional metadata languages a profile can
// pick (catalog_metadata_languages in the settings contract), each with the
// provider tags its title comes from, best first. Localization rows are read
// by exact language, so a region without a title of its own gets its
// language's. Traditional Chinese doesn't: "zh" is Simplified.
var regionalTitleLanguages = map[string][]string{
	"en-GB":   {"en-GB", "en"},
	"en-US":   {"en-US", "en"},
	"es-419":  {"es-419", "es-MX", "es"},
	"es-ES":   {"es-ES", "es"},
	"fr-CA":   {"fr-CA", "fr"},
	"pt-BR":   {"pt-BR", "pt"},
	"pt-PT":   {"pt-PT", "pt"},
	"zh-Hans": {"zh-Hans", "zh-CN", "zh"},
	"zh-Hant": {"zh-Hant", "zh-TW", "zh-HK"},
}

// savedLanguages are the languages a refresh saves the providers' titles and
// descriptions in. The zero value saves none.
type savedLanguages struct {
	all  bool
	tags map[string]struct{}
}

// SetSavedLanguages takes the metadata.saved_languages setting. Text already
// stored in a language that is no longer chosen stays.
func (s *MetadataService) SetSavedLanguages(setting string) {
	saved := &savedLanguages{all: setting == config.MetadataSavedLanguagesAll}
	if !saved.all {
		saved.tags = make(map[string]struct{})
		for tag := range strings.SplitSeq(setting, ",") {
			if tag = lang.TranslationTag(tag); tag != "" {
				saved.tags[tag] = struct{}{}
			}
		}
	}
	s.savedLanguages.Store(saved)
}

// regions are the chosen regional languages that regionalTitleLanguages doesn't
// list, which a profile can still use.
func (l *savedLanguages) regions() []string {
	if l == nil {
		return nil
	}
	var regions []string
	for tag := range l.tags {
		if _, listed := regionalTitleLanguages[tag]; !listed && strings.Contains(tag, "-") {
			regions = append(regions, tag)
		}
	}
	return regions
}

func (l *savedLanguages) none() bool {
	return l == nil || (!l.all && len(l.tags) == 0)
}

func (l *savedLanguages) has(tag string) bool {
	if l == nil {
		return false
	}
	_, chosen := l.tags[tag]
	return l.all || chosen
}

// localizedTitles picks an item's title in every language the providers sent
// one for (localizedText).
func localizedTitles(sent []TitleAlias, canonical string, regions []string) []catalog.LocalizedTitle {
	var out []catalog.LocalizedTitle
	for language, title := range localizedText(sent, canonical, regions) {
		out = append(out, catalog.LocalizedTitle{Language: language, Title: title, SortTitle: titleutil.DeriveDefaultSortTitle(title)})
	}
	return out
}

// localizedText picks an item's text in every language the providers sent it
// in: its title, or the overview or tagline passed as one. sent is in provider
// order, and the first text for a language wins.
//
// canonical is the language of the item's own title, which may come from an
// NFO. A plain language covers its main region too, and the other way round.
// Those languages get an empty title, so only another region's own title goes
// beside it, and one stored before the item changed language is cleared.
//
// regions adds regional languages to those of regionalTitleLanguages, each with
// its own text or its language's.
func localizedText(sent []TitleAlias, canonical string, regions []string) map[string]string {
	titles := make(map[string]string)
	add := func(tag, title string) {
		if _, taken := titles[tag]; !taken {
			titles[tag] = title
		}
	}
	// A language's plain tag takes its main region's title over another
	// region's, so those wait until every main one is in. The languages with
	// regions of their own never take another region's: TMDB leaves the French
	// title of Breaking Bad empty, as it is the original one, beside a Canadian
	// "Breaking Bad : Le chimiste".
	var otherRegions []TitleAlias
	for _, localized := range sent {
		// TranslationTag drops empty and undetermined languages.
		tag := lang.TranslationTag(localized.Language)
		title := strings.TrimSpace(localized.Title)
		if tag == "" || title == "" {
			continue
		}
		base, mainRegion := titleLanguage(tag)
		if mainRegion {
			add(base, title)
		} else if !hasRegionalTitles(base) {
			otherRegions = append(otherRegions, TitleAlias{Title: title, Language: base})
		}
		add(tag, title)
	}
	for _, localized := range otherRegions {
		add(localized.Language, localized.Title)
	}

	canonical = lang.TranslationTag(canonical)
	canonicalBase, canonicalIsMain := titleLanguage(canonical)
	out := make(map[string]string)
	pick := func(language, source string) {
		title := titles[source]
		base, mainRegion := titleLanguage(source)
		if canonical != "" && (language == canonical || (canonicalIsMain && mainRegion && base == canonicalBase)) {
			title = ""
		}
		out[language] = title
	}
	for tag := range titles {
		if !strings.Contains(tag, "-") {
			pick(tag, tag)
		}
	}
	pickRegion := func(regional string, sources ...string) {
		if i := slices.IndexFunc(sources, func(tag string) bool { return titles[tag] != "" }); i >= 0 {
			pick(regional, sources[i])
		}
	}
	for regional, sources := range regionalTitleLanguages {
		pickRegion(regional, sources...)
	}
	for _, regional := range regions {
		base, _ := titleLanguage(regional)
		if base == "zh" {
			// Its region says which script it reads.
			pickRegion(regional, regional)
			continue
		}
		pickRegion(regional, regional, base)
	}
	return out
}

// persistLocalizedTitles stores the titles the providers sent in the saved
// languages, so a profile that reads one of them sees it. replace overwrites
// stored titles, except in a language one of the item's libraries uses: that
// library's own refresh sets the title there, from an NFO if it has one.
func (s *MetadataService) persistLocalizedTitles(ctx context.Context, item *models.MediaItem, sent []TitleAlias, language string, replace bool) error {
	saved := s.savedLanguages.Load()
	titles := slices.DeleteFunc(localizedTitles(sent, item.DefaultMetadataLanguage, saved.regions()), func(title catalog.LocalizedTitle) bool {
		return !saved.has(title.Language)
	})
	if replace && len(titles) > 0 {
		own, err := s.ownLanguages(ctx, item.ContentID, language)
		if err != nil {
			return err
		}
		for i := range titles {
			// An empty title is one the item's own covers now.
			titles[i].Replace = titles[i].Title == "" || !slices.Contains(own, titles[i].Language)
		}
	}
	return s.itemLocalizationRepo.UpsertTitlesForIdentity(ctx, item.ContentID, titles,
		catalog.ItemIdentity{Tmdb: item.TmdbID, Tvdb: item.TvdbID, Imdb: item.ImdbID})
}

// ownLanguages are the languages whose text an item's libraries set themselves,
// language, the one being refreshed, among them.
func (s *MetadataService) ownLanguages(ctx context.Context, contentID, language string) ([]string, error) {
	own := []string{language}
	if s.libraryRepo == nil {
		return own, nil
	}
	languages, err := s.libraryRepo.GetDistinctMetadataLanguagesForItem(ctx, contentID)
	if err != nil {
		return nil, fmt.Errorf("loading item library languages: %w", err)
	}
	return append(own, languages...), nil
}

func hasRegionalTitles(base string) bool {
	for regional := range regionalTitleLanguages {
		if strings.HasPrefix(regional, base+"-") {
			return true
		}
	}
	return false
}

// titleLanguage splits a provider's tag into its language and whether it is
// the form the plain language means: no region, or the language's main one.
func titleLanguage(tag string) (base string, mainRegion bool) {
	parsed := language.Make(tag)
	parsedBase, _ := parsed.Base()
	base = parsedBase.String()
	if base == "nb" {
		// Profiles and libraries pick Bokmål as plain Norwegian.
		base = "no"
	}
	if !strings.Contains(tag, "-") {
		return base, true
	}
	region, _ := parsed.Region()
	main, _ := language.Make(base).Region()
	if base == "pt" {
		// Unicode's main region is Brazil. Providers and libraries use plain
		// "pt" for Portugal.
		main = language.MustParseRegion("PT")
	}
	return base, region == main
}
