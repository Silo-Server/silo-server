package metadata

import (
	"context"
	"maps"
	"slices"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/models"
)

// LocalizedDescription is an overview and tagline in one language. Either can
// be empty.
type LocalizedDescription struct {
	Overview, Tagline string
	Language          string
}

// localizedOverviews and localizedTaglines pass the providers' descriptions to
// localizedText.
func localizedOverviews(sent []LocalizedDescription, canonical string, regions []string) map[string]string {
	return localizedDescriptionText(sent, canonical, regions, func(d LocalizedDescription) string { return d.Overview })
}

func localizedTaglines(sent []LocalizedDescription, canonical string, regions []string) map[string]string {
	return localizedDescriptionText(sent, canonical, regions, func(d LocalizedDescription) string { return d.Tagline })
}

func localizedDescriptionText(sent []LocalizedDescription, canonical string, regions []string, text func(LocalizedDescription) string) map[string]string {
	aliases := make([]TitleAlias, len(sent))
	for i, description := range sent {
		aliases[i] = TitleAlias{Title: text(description), Language: description.Language}
	}
	return localizedText(aliases, canonical, regions)
}

// persistLocalizedDescriptions stores the descriptions the providers sent in
// the saved languages. replace works as for persistLocalizedTitles.
func (s *MetadataService) persistLocalizedDescriptions(ctx context.Context, item *models.MediaItem, sent []LocalizedDescription, language string, replace bool) error {
	saved := s.savedLanguages.Load()
	if len(sent) == 0 || saved.none() {
		return nil
	}
	overviews := localizedOverviews(sent, item.DefaultMetadataLanguage, saved.regions())
	taglines := localizedTaglines(sent, item.DefaultMetadataLanguage, saved.regions())
	own, err := s.ownLanguages(ctx, item.ContentID, language)
	if err != nil {
		return err
	}
	tags := slices.AppendSeq(slices.Collect(maps.Keys(overviews)), maps.Keys(taglines))
	slices.Sort(tags)
	var descriptions []catalog.LocalizedDescription
	for _, tag := range slices.Compact(tags) {
		if !saved.has(tag) {
			continue
		}
		field := func(texts map[string]string) catalog.LocalizedField {
			text, sent := texts[tag]
			// An empty text is one the item's own covers now.
			return catalog.LocalizedField{Text: text, Sent: sent, Replace: text == "" || (replace && !slices.Contains(own, tag))}
		}
		descriptions = append(descriptions, catalog.LocalizedDescription{Language: tag, Overview: field(overviews), Tagline: field(taglines)})
	}
	return s.itemLocalizationRepo.UpsertDescriptionsForIdentity(ctx, item.ContentID, descriptions,
		catalog.ItemIdentity{Tmdb: item.TmdbID, Tvdb: item.TvdbID, Imdb: item.ImdbID})
}
