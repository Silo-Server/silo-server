package catalog

import (
	"context"
	"slices"

	"github.com/Silo-Server/silo-server/internal/artworkkey"
	"github.com/Silo-Server/silo-server/internal/models"
)

// ImageSlotOwner names the row an image slot belongs to, relative to the row
// an image route serves.
type ImageSlotOwner int

const (
	// SlotSelf is the route's own row: the movie, series, season or episode.
	SlotSelf ImageSlotOwner = iota
	// SlotParent is the route's parent: a season's, episode's or extra's series.
	SlotParent
	// SlotSelfThenParent is the route's own image when it has one, else its
	// parent's: a season shows its own backdrop, or its series'.
	SlotSelfThenParent
)

// ImageSlotField names the image field of a slot.
type ImageSlotField int

const (
	SlotPoster ImageSlotField = iota
	SlotStill
	SlotBackdrop
	SlotLogo
	SlotThumb
	SlotBanner
	SlotClearArt
	SlotDisc
)

// LadderType is the artwork ladder an image of this field is resolved on: the
// artworkkey.Image* name.
func (f ImageSlotField) LadderType() string {
	switch f {
	case SlotStill:
		return artworkkey.ImageStill
	case SlotBackdrop:
		return artworkkey.ImageBackdrop
	case SlotLogo:
		return artworkkey.ImageLogo
	case SlotThumb:
		return artworkkey.ImageThumb
	case SlotBanner:
		return artworkkey.ImageBanner
	case SlotClearArt:
		return artworkkey.ImageClearArt
	case SlotDisc:
		return artworkkey.ImageDisc
	default:
		return artworkkey.ImagePoster
	}
}

// ImageSlot is one step of a slot's fallback chain: which row and which image
// field.
type ImageSlot struct {
	Owner ImageSlotOwner
	Field ImageSlotField
}

// SlotPath is one candidate image: a stored path and the step it came from, so
// a route resolves it on that step's ladder.
type SlotPath struct {
	Path string
	Slot ImageSlot
}

// LocalizedSlotBase holds the rows an image route already loaded. Set Item for
// a movie or series, Season, Episode or Extra for those routes; Parent is the
// series of a season, episode or extra.
type LocalizedSlotBase struct {
	Item    *models.MediaItem
	Season  *models.Season
	Episode *models.Episode
	Extra   *models.MediaExtra
	Parent  *models.MediaItem
}

// BasePath is the stored path slot names on the rows as loaded, before any
// localization: "" when the row has no such image.
func (b LocalizedSlotBase) BasePath(slot ImageSlot) string {
	return slotImagePath(slot, slotSource{item: b.Item, season: b.Season, episode: b.Episode, extra: b.Extra}, slotSource{item: b.Parent})
}

type itemLocalizationLister interface {
	ListByContentID(ctx context.Context, contentID string) ([]*models.MediaItemLocalization, error)
}

type seasonLocalizationLister interface {
	ListBySeasonID(ctx context.Context, seasonID string) ([]*models.SeasonLocalization, error)
}

// LocalizedSlotPaths lists every image path the catalog would show for one
// image slot in any stored language, other than the one the base rows show.
// chain is the slot's fallback chain, in order. Each stored language's rows are
// merged onto the base rows by the catalog's own rules, so a locked slot, a
// local sidecar image and a locked parent image exclude a row here exactly as
// they do in lists and detail. An episode's own art is never localized; a
// parent's is read only when the chain names it.
func (s *DetailService) LocalizedSlotPaths(ctx context.Context, base LocalizedSlotBase, chain []ImageSlot) ([]SlotPath, error) {
	var items itemLocalizationLister
	if s.itemLocRepo != nil {
		items = s.itemLocRepo
	}
	var seasons seasonLocalizationLister
	if s.seasonLocRepo != nil {
		seasons = s.seasonLocRepo
	}
	return localizedSlotPaths(ctx, items, seasons, base, chain)
}

func localizedSlotPaths(ctx context.Context, itemLocs itemLocalizationLister, seasonLocs seasonLocalizationLister, base LocalizedSlotBase, chain []ImageSlot) ([]SlotPath, error) {
	usesParent := slices.ContainsFunc(chain, func(slot ImageSlot) bool { return slot.Owner != SlotSelf })
	usesParent = usesParent && base.Parent != nil

	selfItemLocs := map[string]*models.MediaItemLocalization{}
	selfSeasonLocs := map[string]*models.SeasonLocalization{}
	parentLocs := map[string]*models.MediaItemLocalization{}
	var languages []string
	addLanguage := func(language string) {
		if !slices.Contains(languages, language) {
			languages = append(languages, language)
		}
	}
	if base.Item != nil && itemLocs != nil {
		rows, err := itemLocs.ListByContentID(ctx, base.Item.ContentID)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if !sameMetadataLanguage(base.Item.DefaultMetadataLanguage, row.Language) {
				selfItemLocs[row.Language] = row
				addLanguage(row.Language)
			}
		}
	}
	if base.Season != nil && seasonLocs != nil {
		rows, err := seasonLocs.ListBySeasonID(ctx, base.Season.ContentID)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if !sameMetadataLanguage(base.Season.DefaultMetadataLanguage, row.Language) {
				selfSeasonLocs[row.Language] = row
				addLanguage(row.Language)
			}
		}
	}
	if usesParent && itemLocs != nil {
		rows, err := itemLocs.ListByContentID(ctx, base.Parent.ContentID)
		if err != nil {
			return nil, err
		}
		for _, row := range rows {
			if !sameMetadataLanguage(base.Parent.DefaultMetadataLanguage, row.Language) {
				parentLocs[row.Language] = row
				addLanguage(row.Language)
			}
		}
	}
	slices.Sort(languages)

	imagesLocked := base.Parent != nil && slices.Contains(base.Parent.LockedFields, fieldImagesLocked)
	baseSelf := slotSource{item: base.Item, season: base.Season, episode: base.Episode, extra: base.Extra}
	baseParent := slotSource{item: base.Parent}

	var found []SlotPath
	for _, language := range languages {
		self := baseSelf
		if row := selfItemLocs[language]; row != nil {
			self.item = applyItemLocalization(base.Item, row)
		}
		if row := selfSeasonLocs[language]; row != nil {
			self.season = applySeasonLocalization(base.Season, row, imagesLocked)
		}
		parent := baseParent
		if row := parentLocs[language]; row != nil {
			parent.item = applyItemLocalization(base.Parent, row)
		}
		for _, slot := range chain {
			path := slotImagePath(slot, self, parent)
			if path == "" || path == slotImagePath(slot, baseSelf, baseParent) {
				continue
			}
			candidate := SlotPath{Path: path, Slot: slot}
			if !slices.Contains(found, candidate) {
				found = append(found, candidate)
			}
		}
	}
	return found, nil
}

// slotSource is the row an owner names: a movie or series, a season, or an
// episode.
type slotSource struct {
	item    *models.MediaItem
	season  *models.Season
	episode *models.Episode
	extra   *models.MediaExtra
}

// slotImagePath is the stored path slot names on the given rows: "" when the
// row has no such image.
func slotImagePath(slot ImageSlot, self, parent slotSource) string {
	switch slot.Owner {
	case SlotParent:
		return sourceImagePath(parent, slot.Field)
	case SlotSelfThenParent:
		if path := sourceImagePath(self, slot.Field); path != "" {
			return path
		}
		return sourceImagePath(parent, slot.Field)
	default:
		return sourceImagePath(self, slot.Field)
	}
}

func sourceImagePath(source slotSource, field ImageSlotField) string {
	switch {
	case source.item != nil:
		item := source.item
		switch field {
		case SlotPoster:
			return item.PosterPath
		case SlotBackdrop:
			return item.BackdropPath
		case SlotLogo:
			return item.LogoPath
		case SlotThumb:
			return item.ThumbPath
		case SlotBanner:
			return item.BannerPath
		case SlotClearArt:
			return item.ClearArtPath
		case SlotDisc:
			return item.DiscPath
		}
	case source.season != nil:
		switch field {
		case SlotPoster:
			return source.season.PosterPath
		case SlotBackdrop:
			return source.season.BackdropPath
		}
	case source.episode != nil:
		if field == SlotStill {
			return source.episode.StillPath
		}
	case source.extra != nil:
		if field == SlotStill {
			return source.extra.StillPath
		}
	}
	return ""
}
