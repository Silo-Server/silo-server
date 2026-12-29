package jellycompat

import (
	"context"
)

type parentAtomicContent struct {
	*stubContentService
	episodes []upstreamEpisode
}

func (s parentAtomicContent) ListEpisodesBySeasonID(context.Context, *Session, string, *int) ([]upstreamEpisode, error) {
	return s.episodes, nil
}
