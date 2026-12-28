package livetvscale

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/access"
	"github.com/Silo-Server/silo-server/internal/tv"
)

// readChannelPage reads one page of the channel list as the list route
// does.
func readChannelPage(ctx context.Context, p *tv.Projector, scope access.Scope, query tv.ChannelQuery, offset, limit int) error {
	_, _, _, _, err := p.VisibleChannelPage(ctx, scope, query, tv.ListPosition{Offset: offset}, limit)
	return err
}
