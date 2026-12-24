package metadata

import (
	"context"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/lang"
	"github.com/Silo-Server/silo-server/internal/models"
)

// LocalizedDescription is an overview and tagline in one language. Either can
// be empty.
type LocalizedDescription struct {
	Overview, Tagline string
	Language          string
}

// ProfileLanguageLister lists the metadata languages the server's profiles
// chose, access.OriginalMetadataLanguage among them.
type ProfileLanguageLister func(ctx context.Context) ([]string, error)

// profileLanguagesTTL bounds how often refreshes list the profiles' languages.
// A scan refreshes many items a second and the choices rarely change.
const profileLanguagesTTL = time.Minute

type profileLanguages struct {
	list ProfileLanguageLister

	mu     sync.Mutex
	loaded time.Time
	tags   []string
}

// SetProfileLanguages wires the languages descriptions are stored in. Without
// it none are, beyond those of the item's libraries. Call it before use.
func (s *MetadataService) SetProfileLanguages(list ProfileLanguageLister) {
	s.profileLanguages.list = list
}

func (p *profileLanguages) get(ctx context.Context) ([]string, error) {
	if p.list == nil {
		return nil, nil
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if !p.loaded.IsZero() && time.Since(p.loaded) < profileLanguagesTTL {
		return p.tags, nil
	}
	tags, err := p.list(ctx)
	if err != nil {
		return nil, err
	}
	p.tags, p.loaded = tags, time.Now()
	return tags, nil
}

// localizedOverviews and localizedTaglines pass the providers' descriptions to
// localizedText.
func localizedOverviews(sent []LocalizedDescription, canonical string) map[string]string {
	return localizedDescriptionText(sent, canonical, func(d LocalizedDescription) string { return d.Overview })
}

func localizedTaglines(sent []LocalizedDescription, canonical string) map[string]string {
	return localizedDescriptionText(sent, canonical, func(d LocalizedDescription) string { return d.Tagline })
}

func localizedDescriptionText(sent []LocalizedDescription, canonical string, text func(LocalizedDescription) string) map[string]string {
	aliases := make([]TitleAlias, len(sent))
	for i, description := range sent {
		aliases[i] = TitleAlias{Title: text(description), Language: description.Language}
	}
	return localizedText(aliases, canonical)
}

// persistLocalizedDescriptions stores the descriptions the providers sent, in
// the languages the server's profiles read. Unlike a title, a description is
// long and isn't searched, so other languages would only take space. replace
// works as for persistLocalizedTitles.
func (s *MetadataService) persistLocalizedDescriptions(ctx context.Context, item *models.MediaItem, sent []LocalizedDescription, language string, replace bool) error {
	if len(sent) == 0 {
		return nil
	}
	wanted, err := s.profileLanguages.get(ctx)
	if err != nil || len(wanted) == 0 {
		return err
	}
	overviews := localizedOverviews(sent, item.DefaultMetadataLanguage)
	taglines := localizedTaglines(sent, item.DefaultMetadataLanguage)

	own, err := s.ownLanguages(ctx, item.ContentID, language)
	if err != nil {
		return err
	}
	tags := make(map[string]struct{}, len(wanted))
	for _, tag := range wanted {
		if strings.EqualFold(tag, access.OriginalMetadataLanguage) {
			tag = item.OriginalLanguage
		}
		if tag = lang.TranslationTag(tag); tag != "" {
			tags[tag] = struct{}{}
		}
	}
	var descriptions []catalog.LocalizedDescription
	for _, tag := range slices.Sorted(maps.Keys(tags)) {
		field := func(texts map[string]string) catalog.LocalizedField {
			text, sent := texts[tag]
			// An empty text is one the item's own covers now.
			return catalog.LocalizedField{Text: text, Sent: sent, Replace: text == "" || (replace && !slices.Contains(own, tag))}
		}
		description := catalog.LocalizedDescription{Language: tag, Overview: field(overviews), Tagline: field(taglines)}
		if description.Overview.Sent || description.Tagline.Sent {
			descriptions = append(descriptions, description)
		}
	}
	return s.itemLocalizationRepo.UpsertDescriptionsForIdentity(ctx, item.ContentID, descriptions,
		catalog.ItemIdentity{Tmdb: item.TmdbID, Tvdb: item.TvdbID, Imdb: item.ImdbID})
}
