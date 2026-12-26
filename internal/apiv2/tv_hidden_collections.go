package apiv2

import (
	"context"
	"net/http"
)

// TVCollectionInput names one collection.
type TVCollectionInput struct {
	CollectionID string `path:"collection_id" doc:"A collection id from the collection list"`
}

func registerTVHiddenCollections(reg *Registry) {
	registerTVVisibility(reg)
	set := func(hidden bool) func(context.Context, *TVCollectionInput) (*struct{}, error) {
		return func(ctx context.Context, in *TVCollectionInput) (*struct{}, error) {
			service, scope, p := reg.tvViewer(ctx)
			if p != nil {
				return nil, p
			}
			if err := service.TVSetCollectionHidden(ctx, scope, in.CollectionID, hidden); err != nil {
				return nil, tvViewerProblem(err, "TV collection")
			}
			return nil, nil
		}
	}
	Register(reg, reg.tvWriteOperation(grantedRefusedOtherDevicesShow, http.MethodPut, "/tv/hidden-collections/{collection_id}", "hideTVCollection",
		"Hide a collection from the acting profile's own lists. The collection leaves the profile's collection list; a channel leaves its channel list and guide when no collection the profile still shows holds it and it is not a favorite, reads listed false, and still opens and tunes by id. The profile's lineup_revision changes. Hiding is a choice about lists, not access, and hiding a hidden collection changes nothing. Only a collection the profile is shown, or has hidden itself, can be hidden: any other answers 404, the same as one that does not exist."),
		set(true))
	Register(reg, reg.tvWriteOperation(grantedRefusedOtherDevicesShow, http.MethodDelete, "/tv/hidden-collections/{collection_id}", "showTVCollection",
		"Show a collection the acting profile had hidden. It answers 204 whatever the id names: a collection that was not hidden, one the profile is no longer shown and an id no collection has are all left as they are, so the answer says nothing about the collection. A profile that may not use TV channels at all answers 404."),
		set(false))
}
