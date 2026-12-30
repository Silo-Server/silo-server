package apiv2

import (
	"context"
	"net/http"
	"time"

	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/tv"
)

type AdminTVGuideSuggestionsInput struct {
	ChannelID string `path:"channel_id" maxLength:"64"`
	Limit     int    `query:"limit" minimum:"1" maximum:"25" default:"8" doc:"How many to offer at most; default 8, maximum 25"`
}

// AdminTVGuideSuggestion is a guide channel offered to a live channel: an
// offer, which maps nothing until it is picked (putAdminTVChannelGuide with
// match override).
type AdminTVGuideSuggestion struct {
	GuideSourceID string   `json:"guide_source_id"`
	ChannelKey    string   `json:"channel_key"`
	DisplayNames  []string `json:"display_names" doc:"Empty, never null"`
	Reason        string   `json:"reason" enum:"guide_id,same_name,similar,shared_guide_id" doc:"guide_id: the channel's guide id names it, exactly or but for case. same_name: one of its names is the channel's name, compared without case, spaces or punctuation. similar: one of its names resembles the channel's by the rules automatic matching uses. shared_guide_id: the channel's guide id names it, but automatic matching would not keep the channel on it (the id is used for unrelated channels too, in the source or in the guide); it comes last and is shown, not offered"`
}

// AdminTVGuideSuggestionList is a channel's suggestions, best first.
type AdminTVGuideSuggestionList struct {
	Items []AdminTVGuideSuggestion `json:"items" doc:"Empty, never null"`
	// Partial: a guide source's names were not compared.
	Partial bool `json:"partial" doc:"True when a guide source was too large to compare its names now: from it only the guide channel the channel's guide id names is offered"`
}
type AdminTVGuideSuggestionListOutput struct {
	Body AdminTVGuideSuggestionList
}

func registerAdminTVGuideSources(reg *Registry) {
	Register(reg, reg.adminTVLiveOperation(reg.hasGuide, http.MethodGet, "/guide-sources", "listAdminTVGuideSources",
		"List the guide sources: guide documents an operator supplies for live channels. A server holds at most 10."),
		func(ctx context.Context, _ *struct{}) (*AdminTVGuideSourceListOutput, error) {
			svc := reg.deps.AdminTVGuide
			sources, err := svc.ListGuideSources(ctx)
			if err != nil {
				return nil, liveProblem(err, adminTVGuideSourceNoun)
			}
			items := make([]AdminTVGuideSource, 0, len(sources))
			for _, source := range sources {
				items = append(items, adminTVGuideSourceOf(ctx, source))
			}
			return &AdminTVGuideSourceListOutput{Body: NewCollection(items)}, nil
		})

	create := reg.adminTVLiveOperation(reg.hasGuide, http.MethodPost, "/guide-sources", "createAdminTVGuideSource",
		"Add a guide source: an XMLTV document the server fetches from an address or reads from its TV import directory. It is created turned off; refresh it to read it. scope and source_ids limit it to the channels of the live sources they name; without them it is matched to every live source's. The address is stored encrypted and never returned. An eleventh answers 409.", http.StatusConflict)
	create.DefaultStatus = http.StatusCreated
	Register(reg, create, func(ctx context.Context, in *AdminTVGuideSourceCreateInput) (*AdminTVGuideSourceCreatedOutput, error) {
		svc := reg.deps.AdminTVGuide
		if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
			return nil, p
		}
		if in.Body.Name == nil {
			return nil, validationProblem(locationBody+".name", codeRequired, "a new guide source needs a name")
		}
		edit, p := in.Body.edit()
		if p != nil {
			return nil, p
		}
		source, err := svc.CreateGuideSource(ctx, edit)
		if err != nil {
			return nil, liveProblem(err, adminTVGuideSourceNoun)
		}
		body := adminTVGuideSourceOf(ctx, source)
		return &AdminTVGuideSourceCreatedOutput{Location: Prefix + "/admin/tv/guide-sources/" + source.ID, ETag: body.ETag, Body: body}, nil
	})

	Register(reg, reg.adminTVLiveOperation(reg.hasGuide, http.MethodGet, "/guide-sources/{guide_source_id}", "getAdminTVGuideSource",
		"Read one guide source and the validator its writes take.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVGuideSourceGetInput) (*AdminTVGuideSourceOutput, error) {
			svc := reg.deps.AdminTVGuide
			source, err := svc.GetGuideSource(ctx, in.GuideSourceID)
			if err != nil {
				return nil, liveProblem(err, adminTVGuideSourceNoun)
			}
			body := adminTVGuideSourceOf(ctx, source)
			return &AdminTVGuideSourceOutput{ETag: body.ETag, Body: body}, nil
		})

	registerAdminTVGuideSourceWrites(reg)
}

// registerAdminTVGuideSourceWrites registers the edit and the delete of a
// guide source, both under its validator.
func registerAdminTVGuideSourceWrites(reg *Registry) {
	load := func(ctx context.Context, svc livetv.GuideAdmin, id string) func() (livetv.GuideSource, EntityTag, error) {
		return func() (livetv.GuideSource, EntityTag, error) {
			source, err := svc.GetGuideSource(ctx, id)
			return source, adminTVGuideSourceTag(ctx, source), err
		}
	}
	Register(reg, reg.adminTVLiveGuarded(reg.hasGuide, http.MethodPatch, "/guide-sources/{guide_source_id}", "updateAdminTVGuideSource",
		"Change a guide source; omitted members keep their values. url or file replaces the whole address, headers and allow_private with it, and takes effect at the next refresh; headers or allow_private without url or file answers 422, since the stored address cannot be read back to keep it. scope and source_ids are sent together and replace the scope whole. Channels matched to the guide automatically that the new scope leaves out lose it at once, with its programs from now on, and may be matched by another guide; a mapping chosen by hand stays. Turning a guide limited to some sources off lets the other guides that serve them match its channels. After either, the server asks for a refresh of the guide, when it is turned on, and of the guides that serve the channels left to them; that is best effort, and a guide with no refresh interval may need a refresh by hand.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVGuideSourcePatchInput) (*AdminTVGuideSourceOutput, error) {
			svc := reg.deps.AdminTVGuide
			if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
				return nil, p
			}
			edit, p := in.Body.edit()
			if p != nil {
				return nil, p
			}
			updated, p := adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVGuideSourceNoun, load(ctx, svc, in.GuideSourceID),
				func(current livetv.GuideSource) (livetv.GuideSource, error) {
					return svc.UpdateGuideSource(ctx, current.ID, current.Revision, edit)
				})
			if p != nil {
				return nil, p
			}
			body := adminTVGuideSourceOf(ctx, updated)
			return &AdminTVGuideSourceOutput{ETag: body.ETag, Body: body}, nil
		})

	Register(reg, reg.adminTVLiveGuarded(reg.hasGuide, http.MethodDelete, "/guide-sources/{guide_source_id}", "deleteAdminTVGuideSource",
		"Delete a guide source and the programs it published. The channels mapped to it stay, and their time shows as having no listing.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVGuideSourceIDInput) (*struct{}, error) {
			svc := reg.deps.AdminTVGuide
			_, p := adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVGuideSourceNoun, load(ctx, svc, in.GuideSourceID),
				func(current livetv.GuideSource) (struct{}, error) {
					return struct{}{}, svc.DeleteGuideSource(ctx, current.ID, current.Revision)
				})
			return nil, problemOrNil(p)
		})
}

func registerAdminTVGuideActions(reg *Registry) {
	at := reg.adminTVLiveOperation(reg.hasGuide, http.MethodPost, "/guide-sources/lookup", "lookupAdminTVGuideSourceAddress",
		"Say which guide source is read from an address already, as lookupAdminTVSourceAddress does for a source.")
	at.DefaultStatus = http.StatusOK
	Register(reg, at, func(ctx context.Context, in *AdminTVAddressLookupInput) (*AdminTVAddressLookupOutput, error) {
		svc := reg.deps.AdminTVGuide
		return adminTVAddressMatch(svc.GuideSourceAt(ctx, livetv.NewSecret(in.Body.URL)))
	})

	refresh := reg.adminTVLiveOperation(reg.hasGuide, http.MethodPost, "/guide-sources/{guide_source_id}/refresh", "refreshAdminTVGuideSource",
		"Read a guide document again, in the background: match its channels to the lineup's and publish their programs into the guide. It answers the job at once; getAdminTVJob reads its progress. A document with fewer than half the channels or programs of the published one (when that had 20 channels or 1,000 programs) is held: nothing is published, the job succeeds with held, and the source's status is held until a refresh is back within bounds, the source's address is changed, or one is sent with force. A held refresh is never published on its own. Force is refused (403) to a scoped API key.", http.StatusNotFound, http.StatusForbidden)
	refresh.DefaultStatus, refresh.RetrySafety = http.StatusAccepted, RetrySafetyCoalescing
	Register(reg, refresh, func(ctx context.Context, in *AdminTVGuideSourceRefreshInput) (*AdminTVJobOutput, error) {
		svc := reg.deps.AdminTVGuide
		refresh := svc.RefreshGuideSource
		if in.Force {
			if p := adminTVForceAllowed(ctx); p != nil {
				return nil, p
			}
			refresh = svc.ForceRefreshGuideSource
		}
		job, err := refresh(ctx, in.GuideSourceID)
		if err != nil {
			return nil, liveProblem(err, adminTVGuideSourceNoun)
		}
		return adminTVJobAccepted(ctx, job), nil
	})

	cursors := NewCursors(reg.deps.CursorSecret)
	channels := reg.adminTVLiveOperation(reg.hasGuide, http.MethodGet, "/guide-sources/{guide_source_id}/channels", "listAdminTVGuideChannels",
		"List the channels a guide document listed at its last refresh, by key, to map a lineup channel by hand. Paged, at most 200 a page; q keeps the channels whose key or a display name holds it, compared without case, spaces or punctuation.", http.StatusNotFound, http.StatusBadRequest)
	Register(reg, channels, func(ctx context.Context, in *AdminTVGuideChannelsInput) (*AdminTVGuideChannelListOutput, error) {
		svc := reg.deps.AdminTVGuide
		scope := CursorScope{OperationID: "listAdminTVGuideChannels", Security: adminTVScope(ctx, "guide-channels"),
			Filter: in.GuideSourceID + "\x00" + in.Search, Sort: fieldKey, Tiebreaker: fieldKey}
		query := livetv.GuideChannelQuery{Search: in.Search, Limit: in.Limit}
		if in.Cursor != "" {
			var after adminTVGuideChannelKey
			if p := cursors.Decode(scope, in.Cursor, &after); p != nil {
				return nil, p
			}
			query.After = after.Key
		}
		page, err := svc.ListGuideChannels(ctx, in.GuideSourceID, query)
		if err != nil {
			return nil, liveProblem(err, adminTVGuideSourceNoun)
		}
		items := make([]AdminTVGuideChannel, 0, len(page.Channels))
		for _, channel := range page.Channels {
			items = append(items, AdminTVGuideChannel{Key: channel.Key, DisplayNames: NonNil(channel.DisplayNames)})
		}
		next := ""
		if page.More && len(page.Channels) > 0 {
			if next, err = cursors.Encode(scope, adminTVGuideChannelKey{Key: page.Channels[len(page.Channels)-1].Key}); err != nil {
				return nil, serviceProblem(err)
			}
		}
		return &AdminTVGuideChannelListOutput{Body: Paginated(items, next)}, nil
	})

	suggestions := reg.adminTVLiveOperation(reg.hasGuide, http.MethodGet, "/channels/{channel_id}/guide-suggestions", "listAdminTVGuideSuggestions",
		"Offer a live channel the guide channels that could be its own, best first: the one its guide id names, then those with its very name, then those whose names resemble its name by the rules automatic matching uses, the closest first. Guide channels whose names only share a generic word with the channel's, carry another number, or are written in another script are not offered, nor any name of a guide channel the guide declared for unrelated channels. The guide channel the channel's guide id names comes last, as shared_guide_id, when automatic matching would not keep the channel on it. Only enabled guide sources that have been read and whose scope holds the channel's source are asked. The server keeps each guide's names in memory within one bound for all of them; a guide that does not fit is answered by its guide channel the guide id names alone, and partial says so. Nothing is mapped until one is picked with putAdminTVChannelGuide. A scheduled channel has no guide and answers 404.", http.StatusNotFound)
	Register(reg, suggestions, func(ctx context.Context, in *AdminTVGuideSuggestionsInput) (*AdminTVGuideSuggestionListOutput, error) {
		svc := reg.deps.AdminTVGuide
		suggested, err := svc.SuggestGuideChannels(ctx, in.ChannelID, min(max(in.Limit, 1), livetv.MaxGuideSuggestions))
		if err != nil {
			return nil, liveProblem(err, adminTVChannelNoun)
		}
		items := make([]AdminTVGuideSuggestion, 0, len(suggested.Items))
		for _, s := range suggested.Items {
			items = append(items, AdminTVGuideSuggestion{GuideSourceID: s.GuideSourceID, ChannelKey: s.ChannelKey,
				DisplayNames: NonNil(s.DisplayNames), Reason: string(s.Reason)})
		}
		return &AdminTVGuideSuggestionListOutput{Body: AdminTVGuideSuggestionList{Items: items, Partial: suggested.Partial}}, nil
	})

	Register(reg, reg.adminTVLiveGuarded(reg.hasGuide, http.MethodPut, "/channels/{channel_id}/guide", "putAdminTVChannelGuide",
		"Set a live channel's guide mapping: a guide channel chosen by hand, no guide at all, or back to automatic matching. If-Match takes the channel's validator. The change shows in the guide once the guide source has been read again: the server queues that refresh itself, at most once every five minutes a guide source, so it is usually a matter of minutes and never longer than the guide source's own schedule. A scheduled channel has no guide mapping and answers 422, as does an override to a guide source whose scope leaves the channel's source out, unless the channel is an override to that guide source already.", http.StatusNotFound),
		func(ctx context.Context, in *AdminTVChannelGuideInput) (*AdminTVSourceChannelOutput, error) {
			svc := reg.deps.AdminTVGuide
			lineup, p := reg.adminTV()
			if p != nil {
				return nil, p
			}
			if p := rejectNonNullableNulls(in.RawBody, nil); p != nil {
				return nil, p
			}
			mapping := livetv.GuideMapping{GuideSourceID: string(in.Body.GuideSourceID), ChannelKey: in.Body.ChannelKey, Placeholder: -1}
			switch in.Body.Match {
			case "override":
				mapping.Match = livetv.GuideMatchOverride
				if mapping.GuideSourceID == "" || mapping.ChannelKey == "" {
					return nil, validationProblem(locationBody+".guide_source_id", codeRequired, "an override names a guide source and a channel key")
				}
			case "off":
				mapping.Match, mapping.GuideSourceID, mapping.ChannelKey = livetv.GuideMatchOff, "", ""
			default:
				mapping.Match, mapping.GuideSourceID, mapping.ChannelKey = livetv.GuideMatchNone, "", ""
			}
			if in.Body.PlaceholderSeconds != nil {
				mapping.Placeholder = time.Duration(*in.Body.PlaceholderSeconds) * time.Second
			}
			updated, p := adminTVGuarded(in.IfMatch, in.IfNoneMatch, adminTVChannelNoun, reg.loadAdminTVChannel(ctx, lineup, in.ChannelID),
				func(current tv.AdminChannel) (livetv.SourceChannel, error) {
					return svc.SetChannelGuide(ctx, current.ID, current.Revision, mapping)
				})
			if p != nil {
				return nil, p
			}
			body := adminTVSourceChannelOf(ctx, updated)
			return &AdminTVSourceChannelOutput{ETag: body.ETag, Body: body}, nil
		})
}
