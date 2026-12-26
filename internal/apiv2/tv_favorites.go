package apiv2

import (
	"context"
	"net/http"
)

// tvWriteOperation declares one of the writes a profile makes to its own TV
// state. Success is a bodyless 204. Repeating a write has the same effect
// even when a precondition keeps it from being applied twice.
func (reg *Registry) tvWriteOperation(origins OriginDecisions, method, path, id, summary string) Operation {
	op := humaOp(method, Prefix+path, id, "tv", summary)
	op.DefaultStatus = http.StatusNoContent
	op.Errors = []int{http.StatusNotFound}
	write := withOrigins(reg.tvOperation(op), origins)
	write.RetrySafety = RetrySafetyNaturalIdempotent
	return write
}

func registerTVFavorites(reg *Registry) {
	set := func(favorite bool) func(context.Context, *TVChannelInput) (*struct{}, error) {
		return func(ctx context.Context, in *TVChannelInput) (*struct{}, error) {
			service, scope, p := reg.tvViewer(ctx)
			if p != nil {
				return nil, p
			}
			if err := service.TVSetFavorite(ctx, scope, in.ChannelID, favorite); err != nil {
				return nil, tvViewerProblem(err, "TV channel")
			}
			return nil, nil
		}
	}
	Register(reg, reg.tvWriteOperation(grantedProfileState, http.MethodPut, "/tv/favorites/{channel_id}", "addTVFavorite",
		"Mark a channel as a favorite of the acting profile. Favorites stay listed when the profile hides their collections. Hiding a server channel or turning off all server channels removes it from lists and keeps its favorite mark. Marking a favorite again changes nothing. Only a channel the profile may see can be marked: a channel outside its projection answers 404, the same as one that does not exist. A favorite grants nothing: it never brings a channel into the projection."),
		set(true))
	Register(reg, reg.tvWriteOperation(grantedProfileState, http.MethodDelete, "/tv/favorites/{channel_id}", "removeTVFavorite",
		"Take a channel out of the acting profile's favorites. It answers 204 whatever the id names: a channel that was not a favorite, one the profile no longer sees and an id no channel has are all left as they are, so the answer says nothing about the channel and a favorite can be removed after the profile lost the channel. A profile that may not use TV channels at all answers 404."),
		set(false))
}
