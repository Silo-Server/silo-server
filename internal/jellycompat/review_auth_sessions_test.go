package jellycompat

import (
	"context"
	"errors"
)

type unavailableSessionContent struct{ ContentService }

func (unavailableSessionContent) GetItemDetail(context.Context, *Session, string, *int) (*upstreamItemDetail, error) {
	return nil, errors.New("catalog unavailable")
}
