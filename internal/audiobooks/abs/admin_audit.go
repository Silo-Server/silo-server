package abs

import (
	"net/http"
	"strconv"
	"strings"

	"github.com/Silo-Server/silo-server/internal/activitylog"
	"github.com/Silo-Server/silo-server/internal/auditmutation"
	"github.com/Silo-Server/silo-server/internal/logstream"
)

// AuditLog is where the admin routes record their writes: Silo's activity
// log, which holds the audit trail of /api/v2 admin requests.
type AuditLog struct {
	// Writer queues activity log rows. Nil records nothing.
	Writer activitylog.Writer
	// NodeID names this server in the rows.
	NodeID string
	// Tail carries recorded account and API key actions to the admin's live
	// audit view. Nil sends none.
	Tail *logstream.Hub
}

// auditAdminWrites records each write it wraps in the audit log as /api/v2
// records an admin request: a row naming the caller's account, with the
// method, path, status and client. A write that changes an account, a
// password or an API key runs through the service /api/v2 uses, which
// records the action itself (user.created, api_key.deleted and so on) with
// its target and changes; the request then adds no row of its own, as on
// /api/v2. Reads pass through unrecorded, except a library's matchall, which
// Audiobookshelf serves on GET.
//
// It wraps handlers when the routes mount, so Audit must be set by then.
func (h *Handler) auditAdminWrites(next http.Handler) http.Handler {
	if h.deps.Audit.Writer == nil {
		return next
	}
	var tail []*logstream.Hub
	if h.deps.Audit.Tail != nil {
		tail = append(tail, h.deps.Audit.Tail)
	}
	recorded := activitylog.NewMiddleware(h.deps.Audit.Writer, h.deps.Audit.NodeID, tail...)(auditActor(next))
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isAdminWrite(r) {
			next.ServeHTTP(w, r)
			return
		}
		recorded.ServeHTTP(w, r)
	})
}

// isAdminWrite reports whether an admin route's request changes anything.
func isAdminWrite(r *http.Request) bool {
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return strings.HasSuffix(r.URL.Path, "/matchall")
	}
	return true
}

// auditActor names the caller's account as the request's actor and lets the
// services the request calls record their actions, as /api/v2 admin
// operations do.
func auditActor(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		lc := auditmutation.GetLogContext(r.Context())
		if a, ok := absAuthFrom(r); ok && lc != nil {
			if id, err := strconv.Atoi(a.UserID); err == nil {
				lc.UserID = &id
			}
		}
		sw := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(sw, r.WithContext(auditmutation.WithAdminAudit(r.Context())))
		// An action row carries the status /api/v2 answers for it (201 for a
		// created account), and an ABS route answers its own (200). The
		// activity log drops a request's row when an action row has the
		// request's status, so a successful request takes its actions'
		// status: its actions are its record, as on /api/v2. A request that
		// fails after an action keeps its own row.
		if lc != nil && sw.status < http.StatusBadRequest {
			for i := range lc.Committed {
				lc.Committed[i].StatusCode = sw.status
			}
		}
	})
}
