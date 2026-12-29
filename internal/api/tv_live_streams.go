package api

import (
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/livetv"
)

// The admin stream list: what is being ingested and who is watching. It
// makes nothing in the background, so it has no Start and no Close; the hub,
// the sessions and the scratch directory are read from the core on each
// call, when every part that will exist has been built.
func init() {
	registerLiveTVPart(liveTVPart{
		Name: "streams",
		Build: func(deps Dependencies, core *liveTV) error {
			core.StreamAdmin = &handlers.LiveStreams{
				Hub:      func() livetv.Hub { return core.Hub },
				Sessions: func() livetv.Sessions { return core.Sessions },
				Scratch:  func() livetv.Scratch { return core.Scratch },
				DB:       deps.DB,
				// A viewer's channel logo, signed as the viewer reads sign it.
				Artwork: deps.ArtworkResolver,
				LiveLogos: func() handlers.TVLiveLogos {
					if service := core.logos; service != nil {
						return service
					}
					return nil
				},
			}
			return nil
		},
	})
}
