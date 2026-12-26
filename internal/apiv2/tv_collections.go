package apiv2

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/tv"
)

// TVCollection is a named group of channels as the acting profile sees it.
type TVCollection struct {
	ID           ID     `json:"id"`
	Name         string `json:"name" doc:"Display name; data, not translated" example:"Movies"`
	ChannelIDs   []ID   `json:"channel_ids" doc:"The collection's channels the profile sees, in the collection's order. Empty for a collection that keeps source groups in sync, which can hold tens of thousands: read its channels with collection_id on the channel list, the guide or On Now, and its size in channel_count"`
	ChannelCount int    `json:"channel_count" minimum:"1" doc:"How many of the collection's channels the profile sees; never 0" example:"24"`
	Hidden       bool   `json:"hidden" doc:"The acting profile hid this collection from its own lists. Only a list asked for with include_hidden holds such a collection; showTVCollection takes the mark back"`
}

// TVCollectionListInput is the listTVCollections query.
type TVCollectionListInput struct {
	IncludeHidden   bool `query:"include_hidden" doc:"Also list the collections the acting profile hid itself, each with hidden true, so a client can offer to show them again. A hidden collection the profile would no longer be shown anyway is never listed"`
	IncludePersonal bool `query:"include_personal" doc:"Count the acting profile's listed personal channels in uncollected_count. Personal channels never belong to a server collection."`
}

// TVCollectionList is the acting profile's collections.
type TVCollectionList struct {
	Collection[TVCollection]
	LineupRevision string `json:"lineup_revision" doc:"Opaque revision of the acting profile's lineup, as on the channel list and the guide"`
	// UncollectedCount sizes On Now's shelf of the channels in no collection.
	UncollectedCount int `json:"uncollected_count" minimum:"0" doc:"How many of the channels the profile lists no collection it is shown holds (hidden ones do not count as shown): what getTVOnNow lists with uncollected" example:"120"`
}

// TVCollectionListOutput is the listTVCollections response.
type TVCollectionListOutput struct {
	Body TVCollectionList
}

func tvCollectionOf(c tv.VisibleCollection) TVCollection {
	// A linked collection is counted, not listed: it can be a whole group,
	// and its answer keeps no room for the ids it leaves out.
	ids := []ID{}
	if !c.Follows() {
		ids = make([]ID, 0, len(c.ChannelIDs))
		for _, id := range c.ChannelIDs {
			ids = append(ids, ID(id))
		}
	}
	return TVCollection{ID: ID(c.ID), Name: c.Name, ChannelIDs: ids, ChannelCount: len(c.ChannelIDs), Hidden: c.Hidden}
}

func registerTVCollections(reg *Registry) {
	Register(reg, reg.tvReadOperation("/tv/collections", "listTVCollections",
		"List the acting profile's visible collections in the administrator's order. Each contains at least one listed channel. With include_hidden, include hidden collections and count every accessible member, even when the profile has hidden all its channels.", false),
		func(ctx context.Context, in *TVCollectionListInput) (*TVCollectionListOutput, error) {
			service, scope, p := reg.tvViewer(ctx)
			if p != nil {
				return nil, p
			}
			collections, revision, uncollected, err := service.TVCollections(ctx, scope, tv.CollectionQuery{
				IncludeHidden: in.IncludeHidden, IncludePersonal: in.IncludePersonal,
			})
			if err != nil {
				return nil, serviceProblem(err)
			}
			items := make([]TVCollection, 0, len(collections))
			for _, collection := range collections {
				items = append(items, tvCollectionOf(collection))
			}
			return &TVCollectionListOutput{Body: TVCollectionList{Collection: NewCollection(items), LineupRevision: revision, UncollectedCount: uncollected}}, nil
		})
}
