package apiv2

import (
	"io"
)

type diagnosticTestBody struct {
	io.Reader
	closed bool
}

func (b *diagnosticTestBody) Close() error { b.closed = true; return nil }
