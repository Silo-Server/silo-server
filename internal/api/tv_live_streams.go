package api

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/api/handlers"
	"github.com/Silo-Server/silo-server/internal/artworkurl"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/livetv/channellogo"
)

// The admin stream list: what is being ingested and who is watching. It
// makes nothing in the background, so it has no Start and no Close; the hub,
// the sessions and the scratch directory are read from the core on each
// call, when every part that will exist has been built.
func init() {
	registerLiveTVPart(liveTVPart{
		Name: "streams",
		Build: func(deps Dependencies, core *liveTV) error {
			streams := &handlers.LiveStreams{
				Hub:      func() livetv.Hub { return core.Hub },
				Sessions: func() livetv.Sessions { return core.Sessions },
				Scratch:  func() livetv.Scratch { return core.Scratch },
				DB:       deps.DB,
				LiveLogos: func() handlers.TVLiveLogos {
					if service := core.logos; service != nil {
						return serverLogos{service}
					}
					return nil
				},
			}
			// A monitoring tool reads this list, so a logo is always a path
			// on this server, as a session's poster is (artworkurl.ItemPosters).
			if deps.ArtworkSigner != nil {
				streams.Artwork = artworkurl.NewServerResolver(deps.ArtworkSigner)
			}
			core.StreamAdmin = streams
			return nil
		},
	})
}

// serverLogos answers a live source's logos as paths on this server alone.
type serverLogos struct{ service *channellogo.Service }

func (l serverLogos) Logos(ctx context.Context, channelIDs []string) (urls, tones map[string]string) {
	return l.service.ServerLogos(ctx, channelIDs)
}
