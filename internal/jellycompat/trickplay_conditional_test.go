package jellycompat

import (
	"bytes"
	"context"
	"io"

	"github.com/Silo-Server/silo-server/internal/trickplay"
)

type countingConditionalTrickplay struct {
	data      []byte
	etag      string
	bodyOpens int
	statOpens int
}

func (c *countingConditionalTrickplay) OpenSheet(_ context.Context, _, _, _ int, opts trickplay.SheetOpenOptions) (trickplay.OpenedSheet, bool, error) {
	sheet := openedFakeSheet("", c.etag, opts)
	switch {
	case sheet.NotModified:
	case opts.MetadataOnly:
		c.statOpens++
		sheet = trickplay.OpenedSheet{ETag: c.etag, Size: int64(len(c.data)), HasSize: true}
	default:
		c.bodyOpens++
		sheet = trickplay.OpenedSheet{Body: io.NopCloser(bytes.NewReader(c.data)), ETag: c.etag, Size: int64(len(c.data)), HasSize: true}
	}
	return sheet, true, nil
}
