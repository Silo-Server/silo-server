package catalog

import (
	"context"
	"sync/atomic"

	"github.com/jackc/pgx/v5"
)

// statementCountTracer counts the statements a pool sends.
type statementCountTracer struct{ statements atomic.Int64 }

func (t *statementCountTracer) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	t.statements.Add(1)
	return ctx
}

func (*statementCountTracer) TraceQueryEnd(context.Context, *pgx.Conn, pgx.TraceQueryEndData) {}
