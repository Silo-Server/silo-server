package sections

import (
	"encoding/json"
	"reflect"
	"slices"
	"sort"
	"strings"

	"github.com/Silo-Server/silo-server/internal/sections/recipes"
)

const jsonNullLiteral = "null"

// Resolve merges admin sections with profile overrides, producing the final ordered list.
func Resolve(admin []*PageSection, overrides []ProfileSectionOverride) []ResolvedSection {
	overrideBySection := make(map[string]*ProfileSectionOverride)
	var userAdded []ProfileSectionOverride
	for i := range overrides {
		o := &overrides[i]
		if o.SectionID != "" {
			overrideBySection[o.SectionID] = o
		} else {
			userAdded = append(userAdded, *o)
		}
	}

	var result []ResolvedSection

	for _, s := range admin {
		o, hasOverride := overrideBySection[s.ID]

		if hasOverride && o.Removed {
			continue
		}
		if hasOverride && o.Hidden {
			continue
		}
		if !hasOverride && ownReadingRowReplaces(s, userAdded) {
			continue
		}

		rs := ResolvedSection{
			ID:          s.ID,
			SectionType: s.SectionType,
			Title:       s.Title,
			Featured:    s.Featured,
			ItemLimit:   ClampItemLimit(s.ItemLimit),
			Config:      s.Config,
			Position:    s.Position,
			WebOnly:     s.WebOnly,
			TitleKey:    s.TitleKey,
			TitleArgs:   s.TitleArgs,
		}

		if rs.Featured {
			rs.heroBid = bidAdmin
		}
		if hasOverride {
			rs.Customized = true
			if o.Position != nil {
				rs.Position = *o.Position
			}
			if o.Title != "" {
				rs.Title = o.Title
				rs.TitleKey, rs.TitleArgs = overrideTitleKey(s, o.Title)
			}
			if o.Featured != nil {
				rs.Featured = *o.Featured
				rs.heroBid = bidNone
				if rs.Featured {
					rs.heroBid = bidProfile
				}
			}
			if o.ItemLimit != nil {
				rs.ItemLimit = ClampItemLimit(*o.ItemLimit)
			}
			if len(o.Config) > 0 && string(o.Config) != "" && string(o.Config) != jsonNullLiteral {
				rs.Config = o.Config
			}
		}

		rs.Title = readableTitle(rs.SectionType, rs.Title, rs.Config)
		result = append(result, rs)
	}

	for _, o := range userAdded {
		if o.Removed || o.Hidden {
			continue
		}
		result = append(result, resolveUserAdded(o))
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Position < result[j].Position
	})
	PickHero(result)

	return result
}

// ownReadingRowReplaces reports whether s is the Continue Reading row that servers with
// ebooks got on Home, not one an admin narrowed down, and the profile had made one of
// its own before, hidden or not. Its own then takes the place of s.
func ownReadingRowReplaces(s *PageSection, userAdded []ProfileSectionOverride) bool {
	isReading := func(typ SectionType, config json.RawMessage) bool {
		return typ == SectionContinueWatching && ContinueTypeFromConfig(config) == ContinueTypeReading
	}
	var members map[string]json.RawMessage
	if !isReading(s.SectionType, s.Config) || json.Unmarshal(s.Config, &members) != nil || len(members) != 1 {
		return false
	}
	return slices.ContainsFunc(userAdded, func(o ProfileSectionOverride) bool { return !o.Removed && isReading(o.UserSectionType, o.UserConfig) })
}

// ResolveForSettings is like Resolve but includes hidden sections with Hidden=true
// and keeps each admin section's own title in DefaultTitle. Used by the
// settings UI so users can toggle visibility and undo a rename.
func ResolveForSettings(admin []*PageSection, overrides []ProfileSectionOverride) []ResolvedSection {
	overrideBySection := make(map[string]*ProfileSectionOverride)
	var userAdded []ProfileSectionOverride
	for i := range overrides {
		o := &overrides[i]
		if o.SectionID != "" {
			overrideBySection[o.SectionID] = o
		} else {
			userAdded = append(userAdded, *o)
		}
	}

	var result []ResolvedSection

	for _, s := range admin {
		o, hasOverride := overrideBySection[s.ID]

		if hasOverride && o.Removed {
			continue
		}
		if !hasOverride && ownReadingRowReplaces(s, userAdded) {
			continue
		}
		rs := ResolvedSection{
			ID:          s.ID,
			SectionType: s.SectionType,
			Title:       s.Title,
			Featured:    s.Featured,
			ItemLimit:   ClampItemLimit(s.ItemLimit),
			Config:      s.Config,
			Position:    s.Position,
			WebOnly:     s.WebOnly,
			TitleKey:    s.TitleKey,
			TitleArgs:   s.TitleArgs,
		}

		if rs.Featured {
			rs.heroBid = bidAdmin
		}
		if hasOverride {
			rs.Customized = true
			rs.Hidden = o.Hidden
			if o.Position != nil {
				rs.Position = *o.Position
			}
			if o.Title != "" {
				rs.Title = o.Title
				rs.TitleKey, rs.TitleArgs = overrideTitleKey(s, o.Title)
			}
			if o.Featured != nil {
				rs.Featured = *o.Featured
				rs.heroBid = bidNone
				if rs.Featured {
					rs.heroBid = bidProfile
				}
			}
			if o.ItemLimit != nil {
				rs.ItemLimit = ClampItemLimit(*o.ItemLimit)
			}
			if len(o.Config) > 0 && string(o.Config) != "" && string(o.Config) != jsonNullLiteral {
				rs.Config = o.Config
			}
		}

		// Both titles get the same readable fallback from the same config, so
		// an admin title saved as the raw key still equals Title when the
		// profile has no title override.
		rs.DefaultTitle = readableTitle(rs.SectionType, s.Title, rs.Config)
		rs.DefaultTitleKey, rs.DefaultTitleArgs = s.TitleKey, s.TitleArgs
		rs.Title = readableTitle(rs.SectionType, rs.Title, rs.Config)
		result = append(result, rs)
	}

	for _, o := range userAdded {
		if o.Removed {
			continue
		}
		result = append(result, resolveUserAdded(o))
	}

	sort.Slice(result, func(i, j int) bool {
		return result[i].Position < result[j].Position
	})
	PickHero(result)

	return result
}

// heroBid is who asked for a resolved row to be the page's hero banner.
type heroBid int8

const (
	bidNone heroBid = iota
	// bidAdmin is a featured administrator row the profile left alone.
	bidAdmin
	// bidProfile is a row the profile made the hero itself.
	bidProfile
)

// PickHero leaves at most one featured row on a resolved page, as a page
// shows one hero banner: the first row in display order the profile made
// the hero itself, else the first featured administrator row. A hidden row
// or a row of collections is never the hero. Resolve and ResolveForSettings
// call it; a caller that drops rows afterwards, such as an access filter,
// calls it again so a row the viewer still sees can take the banner.
func PickHero(rows []ResolvedSection) {
	candidate := func(bid heroBid) func(ResolvedSection) bool {
		return func(s ResolvedSection) bool {
			return s.heroBid == bid && !s.Hidden && CanBeHero(s.SectionType)
		}
	}
	hero := slices.IndexFunc(rows, candidate(bidProfile))
	if hero < 0 {
		hero = slices.IndexFunc(rows, candidate(bidAdmin))
	}
	for i := range rows {
		rows[i].Featured = i == hero
	}
}

// ForClient returns the sections a client receives, in display order. The
// web app receives every section. Any other client loses the page's hero
// banner when the admin limited it to the web: the web shows the featured
// section as the banner and the apps show it as a regular row, so it is the
// web's alone. The input slice is never modified.
func ForClient(resolved []ResolvedSection, web bool) []ResolvedSection {
	hero := slices.IndexFunc(resolved, func(s ResolvedSection) bool { return s.Featured })
	if web || hero < 0 || !resolved[hero].WebOnly {
		return resolved
	}
	return slices.Delete(slices.Clone(resolved), hero, hero+1)
}

// resolveUserAdded converts a user-added ProfileSectionOverride into a
// ResolvedSection. When IsUserAdded is true the explicit User* fields take
// precedence; the legacy SectionType / Title / Config fields are used as a
// fallback for backward compatibility with existing data.
func resolveUserAdded(o ProfileSectionOverride) ResolvedSection {
	pos := 0
	if o.Position != nil {
		pos = *o.Position
	}
	limit := 20
	if o.ItemLimit != nil {
		limit = ClampItemLimit(*o.ItemLimit)
	}
	featured := false
	bid := bidNone
	if o.Featured != nil && *o.Featured {
		featured, bid = true, bidProfile
	}

	// Prefer the explicit user-added fields when present; fall back to the
	// legacy fields for backward compatibility with existing data.
	sectionType := o.SectionType
	if o.UserSectionType != "" {
		sectionType = o.UserSectionType
	}
	title := o.Title
	if o.UserTitle != "" {
		title = o.UserTitle
	}
	cfg := json.RawMessage(`{}`)
	if len(o.UserConfig) > 0 {
		cfg = o.UserConfig
	} else if len(o.Config) > 0 {
		cfg = o.Config
	}

	return ResolvedSection{
		ID:          o.ID,
		SectionType: sectionType,
		Title:       readableTitle(sectionType, title, cfg),
		Featured:    featured,
		ItemLimit:   limit,
		Config:      cfg,
		Position:    pos,
		IsCustom:    true,
		Hidden:      o.Hidden,
		heroBid:     bid,
	}
}

// overrideTitleKey is the title key of admin section s under a profile's
// title override. Before October 2026 the web saved the admin title with
// every override of a row, so an override equal to the stored admin title
// keeps its key; any other override is the profile's own text.
func overrideTitleKey(s *PageSection, title string) (string, map[string]string) {
	if title == s.Title {
		return s.TitleKey, s.TitleArgs
	}
	return "", nil
}

// readableTitle replaces a blank title, or one that is just the raw
// section_type key (older editors saved that when no title was typed), with
// the recipe's display name: the preset whose default params match the
// section config on the most keys (as the web editor's matchRecipePreset
// picks), else the recipe's first preset. Other titles pass through.
func readableTitle(sectionType SectionType, title string, config json.RawMessage) string {
	if t := strings.TrimSpace(title); t != "" && t != string(sectionType) {
		return title
	}
	rec, ok := recipes.Get(string(sectionType))
	if !ok {
		return title
	}
	presets := rec.Definition().Presets
	if len(presets) == 0 {
		return title
	}
	var cfg map[string]any
	_ = json.Unmarshal(config, &cfg)
	best, bestScore := presets[0].DisplayName, -1
	for _, p := range presets {
		var params map[string]any
		if json.Unmarshal(p.DefaultParams, &params) != nil {
			continue
		}
		matched := true
		for k, v := range params {
			if !reflect.DeepEqual(cfg[k], v) {
				matched = false
				break
			}
		}
		if matched && len(params) > bestScore {
			best, bestScore = p.DisplayName, len(params)
		}
	}
	return best
}
