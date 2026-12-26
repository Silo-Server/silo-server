package apiv2

import (
	"encoding/json"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// PersonalChannelRule is both the editor representation and the write
// shape. Keep the legacy selector and timeline anchor off this surface.
type PersonalChannelRule struct {
	Sources  *PersonalChannelSources  `json:"sources,omitempty"`
	Filter   *AdminTVScheduleFilter   `json:"filter,omitempty"`
	Episodes *AdminTVScheduleEpisodes `json:"episodes,omitempty"`
	Rotation *AdminTVScheduleRotation `json:"rotation,omitempty" doc:"For shuffle, send an empty object. Only shuffle_shows takes rotation settings. Omit for other orderings."`
	Ordering string                   `json:"ordering" enum:"shuffle,shuffle_shows,oldest_first,newest_first,added,collection_order" doc:"Collection order needs a single manual or synced collection."`
	Seed     *int64                   `json:"seed,omitempty" minimum:"0" maximum:"9007199254740991" doc:"Omit to keep the current seed or derive a new channel's seed from request_id."`
}

type PersonalChannelSources struct {
	AdminTVScheduleSources
	PersonalCollectionIDs []ID `json:"personal_collection_ids,omitempty" minItems:"1" maxItems:"20" doc:"The profile's own collections. A rule may use up to 20 library and personal collections in total."`
}

type PersonalChannel struct {
	ID           ID                  `json:"id"`
	Name         string              `json:"name"`
	BuildState   string              `json:"build_state" enum:"pending,ready,needs_attention,failed"`
	ScheduleRule PersonalChannelRule `json:"schedule_rule"`
}

type PersonalChannelUpdate struct {
	Name         string              `json:"name" minLength:"1" maxLength:"200"`
	ScheduleRule PersonalChannelRule `json:"schedule_rule"`
}

type PersonalChannelCreate struct {
	RequestID string `json:"request_id" format:"uuid" minLength:"36" maxLength:"36" doc:"Keep this UUID for previews and retries of one channel."`
	PersonalChannelUpdate
}

func (b PersonalChannelUpdate) draft(raw json.RawMessage, at, requestID string) (tv.PersonalDraft, *Problem) {
	if p := rejectNullsAt(raw, at, nil); p != nil {
		return tv.PersonalDraft{}, p
	}
	var fields struct {
		Rule json.RawMessage `json:"schedule_rule"`
	}
	_ = json.Unmarshal(raw, &fields) // Huma already checked the shape.
	at += ".schedule_rule"
	if p := rejectNullsAt(fields.Rule, at, nil); p != nil {
		return tv.PersonalDraft{}, p
	}
	if p := adminTVRuleNulls(fields.Rule, at); p != nil {
		return tv.PersonalDraft{}, p
	}
	rule := b.ScheduleRule
	if rule.Ordering == string(tv.RuleOrderingShuffle) && rule.Rotation != nil && *rule.Rotation != (AdminTVScheduleRotation{}) {
		return tv.PersonalDraft{}, validationProblem(at+".rotation", codeInvalid, "Only shuffle_shows takes rotation settings.")
	}
	body := AdminTVScheduleRuleBody{Ordering: rule.Ordering, Seed: rule.Seed, Filter: rule.Filter, Episodes: rule.Episodes, Rotation: rule.Rotation}
	if rule.Sources != nil {
		body.Sources = &rule.Sources.AdminTVScheduleSources
	}
	edit, p := body.edit(at)
	if p != nil {
		return tv.PersonalDraft{}, p
	}
	if rule.Sources != nil {
		edit.Content.Sources.PersonalCollectionIDs = stringsOfIDs(rule.Sources.PersonalCollectionIDs)
	}
	return tv.PersonalDraft{RequestID: requestID, Name: b.Name, Edit: edit}, nil
}

func personalChannelOf(ch tv.PersonalChannel) (PersonalChannel, error) {
	stored, err := tv.ParseRuleContent(ch.Rule.Selector)
	if err != nil {
		return PersonalChannel{}, err
	}
	content := stored.Content
	rule := PersonalChannelRule{Ordering: string(ch.Rule.Ordering), Seed: &ch.Rule.Seed, Episodes: adminTVEpisodesOf(content.Episodes)}
	if src := content.Sources; len(src.SeriesIDs)+len(src.LibraryCollectionIDs)+len(src.PersonalCollectionIDs) > 0 {
		rule.Sources = &PersonalChannelSources{
			AdminTVScheduleSources: AdminTVScheduleSources{Match: src.Match, LibraryCollectionIDs: adminTVIDList(src.LibraryCollectionIDs), SeriesIDs: adminTVIDList(src.SeriesIDs)},
			PersonalCollectionIDs:  adminTVIDList(src.PersonalCollectionIDs),
		}
	}
	if filter := content.Filter; filter != nil {
		rule.Filter = &AdminTVScheduleFilter{MediaScope: content.Scope(), Match: filter.Match, LibraryIDs: adminTVLibraryIDs(filter.LibraryIDs)}
		for _, group := range filter.Groups {
			g := CatalogQueryGroup{Match: group.Match, Rules: make([]CatalogQueryRule, 0, len(group.Rules))}
			for _, r := range group.Rules {
				g.Rules = append(g.Rules, CatalogQueryRule{Field: r.Field, Op: r.Op, Value: r.Value})
			}
			rule.Filter.Groups = append(rule.Filter.Groups, g)
		}
	}
	if r := content.Rotation; r != nil {
		// Normalization fills in defaults even when the wire format for
		// shuffle is just {}. Keep the returned rule valid for PUT.
		rule.Rotation = &AdminTVScheduleRotation{}
		if ch.Rule.Ordering == tv.RuleOrderingShuffleShows {
			*rule.Rotation = AdminTVScheduleRotation{Balance: r.Balance, EpisodesPerTurn: r.EpisodesPerTurn, Start: r.Start}
		}
	}
	return PersonalChannel{ID: ID(ch.ID), Name: ch.Name, BuildState: ch.BuildState, ScheduleRule: rule}, nil
}
