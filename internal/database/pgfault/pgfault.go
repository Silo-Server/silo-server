// Package pgfault tells a PostgreSQL failure that passes on its own from one
// that does not.
package pgfault

import (
	"context"
	"errors"
	"io"
	"net"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Transient reports whether err is a database outage or contention that a
// later attempt can get past: the server could not be reached, the connection
// was lost, the wait ran out, or PostgreSQL ended the statement for a reason
// outside it. A statement whose connection was lost may still have committed,
// so only an idempotent operation may be repeated on the strength of this.
//
// A canceled caller is not an outage, and neither is any other error PostgreSQL
// itself reports: a constraint violation or a missing column happens again, and
// a full disk or an I/O error needs an operator. The log drain has its own rule,
// which retries those too because a repeated log row costs little.
func Transient(err error) bool {
	if err == nil || errors.Is(err, context.Canceled) {
		return false
	}
	if pgErr, ok := errors.AsType[*pgconn.PgError](err); ok {
		return transientState(pgErr.Code)
	}
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "remote error" {
		return false // a TLS alert: the server refuses this client's TLS settings
	}
	// A pgconn.ConnectError alone proves nothing: it also wraps a server
	// certificate or configuration this client refuses, which waiting does not
	// fix. The network errors inside it match here, as does
	// context.DeadlineExceeded.
	if _, ok := errors.AsType[net.Error](err); ok {
		return true
	}
	return errors.Is(err, io.EOF) || // closed while TLS was being set up
		errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, pgconn.ErrConnClosed) ||
		// Only standbys reachable, for a URL that asks for read-write or primary.
		errors.Is(err, pgconn.ErrReadOnlyConnection) ||
		errors.Is(err, pgconn.ErrStandbyConnection)
}

func transientState(code string) bool {
	switch code {
	case "08P01": // protocol_violation: a driver or proxy bug
		return false
	case "25006", // read_only_sql_transaction: a pooled connection to a demoted primary
		"40001", // serialization_failure
		"40P01", // deadlock_detected
		"53200", // out_of_memory
		"53300", // too_many_connections
		"55P03", // lock_not_available (lock_timeout)
		"57014", // query_canceled (statement_timeout)
		"57P01", // admin_shutdown
		"57P02", // crash_shutdown
		"57P03", // cannot_connect_now
		"57P05": // idle_session_timeout
		return true
	}
	return strings.HasPrefix(code, "08") // connection_exception
}
