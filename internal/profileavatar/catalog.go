package profileavatar

import (
	_ "embed"
	"encoding/json"
	"maps"
	"slices"
	"sync"

	"golang.org/x/text/language"
)

// The picker and the write allowlist share the same ordered inventory.
// Keep the retired-preset mapping in presets.go independent of this order.
var groups = []struct {
	category string
	icons    []string
}{
	{"animals", []string{
		"cow", "hen", "pig", "sheep",
		"horse", "sheepdog", "cat", "duck",
		"goat", "donkey", "rabbit", "alpaca",
		"laughing-cow", "startled-hen", "winking-pig", "sleeping-sheep",
		"honking-goose", "highland-calf", "excited-puppy", "skeptical-owl",
		"laughing-horse", "startled-rabbit", "smirking-fox", "grumpy-llama",
		"happy-frog", "sleepy-duckling", "proud-turkey", "nervous-raccoon",
	}},
	{"farmers", []string{
		"bea", "otis", "june", "kit",
		"dev", "rosa", "max", "malik",
		"hana", "samir", "lou", "amina",
		"tala", "luis", "mei", "arun",
		"laughing-farmer", "surprised-farmer", "winking-farmer", "skeptical-farmer",
		"whistling-farmer", "grinning-farmer", "doubtful-farmer", "smiling-farmer",
	}},
	{"harvest", []string{
		"corn", "pumpkin", "apple", "carrot",
	}},
	{"buildings", []string{
		"barn", "silo", "windmill", "farmhouse",
		"greenhouse", "water-tower", "produce-stand", "watermill",
	}},
	{"machines", []string{
		"tractor", "harvester", "pickup", "loader",
		"red-tractor", "milk-tanker", "crop-duster", "farm-quad",
	}},
}

var presetIDs = func() map[string]struct{} {
	ids := make(map[string]struct{})
	for _, group := range groups {
		for _, icon := range group.icons {
			ids["farm-"+icon] = struct{}{}
		}
	}
	return ids
}()

//go:embed labels.json
var labelData []byte

type labelCatalog struct {
	labels  map[string]map[string]string
	locales []string
	matcher language.Matcher
}

// Only the plain avatar labels are needed, even on builds without a web UI.
// Unmarshaled lazily on first lookup so idle servers do not fault or retain
// the localized map until a catalog is requested.
var loadLabels = sync.OnceValue(func() *labelCatalog {
	var values map[string]map[string]string
	if err := json.Unmarshal(labelData, &values); err != nil {
		panic(err)
	}
	// Go's matcher prefers en-XA over en for tags such as en-GB, so pseudo-locales
	// must never be candidates. localizedLabels still serves them by exact name.
	locales := slices.DeleteFunc(slices.Sorted(maps.Keys(values)), func(locale string) bool {
		return locale == "en-XA" || locale == "ar-XB"
	})
	tags := make([]language.Tag, len(locales))
	for i, locale := range locales {
		tags[i] = language.MustParse(locale)
	}
	return &labelCatalog{
		labels:  values,
		locales: locales,
		matcher: language.NewMatcher(tags),
	}
})

func localizedLabels(locale string) map[string]string {
	c := loadLabels()
	if names, ok := c.labels[locale]; ok {
		return names
	}
	tag, err := language.Parse(locale)
	if err == nil {
		if _, i, confidence := c.matcher.Match(tag); confidence != language.No {
			return c.labels[c.locales[i]]
		}
	}
	return c.labels["en"]
}

type AvatarPreset struct {
	ID    string `json:"id" doc:"Stable preset ID. Prefix with preset: when saving a profile." example:"farm-cow"`
	Label string `json:"label" doc:"Localized accessible name." example:"Cow"`
	URL   string `json:"url" format:"uri-reference" deprecated:"true" doc:"Deprecated: use image_url. Public static path, kept for released apps." example:"/profile-avatars/farm-cow.png"`
	// ImageURL is empty only when the build has no frontend.
	ImageURL string `json:"image_url,omitempty" format:"uri-reference" doc:"Server-relative signed link to the PNG. It expires; read the catalog again for a new one." example:"/api/v2/profile-avatars/farm-cow.5d41402abc4b2a76b9719d911017c592.png?exp=1767225600&sig=abc"`
}

type AvatarCategory struct {
	ID      string         `json:"id" example:"animals"`
	Label   string         `json:"label" example:"Animals"`
	Presets []AvatarPreset `json:"presets" doc:"Presets in display order."`
}

type AvatarCatalog struct {
	Categories []AvatarCategory `json:"categories" doc:"Profile avatar categories in display order."`
}

// Catalog returns the same IDs and pictures in every language. images may be nil.
func Catalog(locale string, images *PresetImages) AvatarCatalog {
	names := localizedLabels(locale)
	catalog := AvatarCatalog{Categories: make([]AvatarCategory, 0, len(groups))}
	for _, group := range groups {
		category := AvatarCategory{ID: group.category, Label: names[group.category], Presets: make([]AvatarPreset, 0, len(group.icons))}
		for _, icon := range group.icons {
			id := "farm-" + icon
			category.Presets = append(category.Presets, AvatarPreset{ID: id, Label: names[icon], URL: PresetURL(id), ImageURL: images.URL(id)})
		}
		catalog.Categories = append(catalog.Categories, category)
	}
	return catalog
}
