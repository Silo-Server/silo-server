package handlers

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"slices"
	"sync"

	"github.com/jackc/pgx/v5/pgconn"

	"github.com/Silo-Server/silo-server/internal/catalog"
	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
	"github.com/Silo-Server/silo-server/internal/settingsresolve"
)

// dialogueRetryAfter is the Retry-After, in seconds, of a read that found the
// node's build queue full.
const dialogueRetryAfter = 30

// storeRetryAfter is the Retry-After, in seconds, of a read the database
// could not answer just now.
const storeRetryAfter = 5

// dialogueTitle lists the files of title id that the viewer may play: the one
// source of file IDs for the Watch Companion. A missing or hidden item answers
// 404 and an item type dialogue does not cover 422.
func (h *CatalogResourceHandler) dialogueTitle(ctx context.Context, v ItemViewer, id string) (catalog.DialogueTitle, error) {
	title, err := h.items.detailSvc.DialogueFiles(ctx, id, v.Access)
	switch {
	case err == nil:
		return title, nil
	case errors.Is(err, catalog.ErrDialogueTargetUnsupported):
		return catalog.DialogueTitle{}, apiError(http.StatusUnprocessableEntity, "unsupported_item", "Dialogue covers movies, series and episodes.")
	case isNotFound(err):
		return catalog.DialogueTitle{}, apiError(http.StatusNotFound, "not_found", "Item not found")
	default:
		return catalog.DialogueTitle{}, h.dialogueFailure(ctx, "list dialogue files", err)
	}
}

// profileSubtitleLanguage is the viewer's resolved playback.subtitle_language,
// "" when none is stored or the store cannot be read.
func (h *CatalogResourceHandler) profileSubtitleLanguage(ctx context.Context, v ItemViewer) string {
	return h.profileLanguage(ctx, v, settingskeys.PlaybackSubtitleLanguage)
}

// profileLanguage is the viewer's resolved language setting key, "" when none
// is stored or the store cannot be read.
func (h *CatalogResourceHandler) profileLanguage(ctx context.Context, v ItemViewer, key string) string {
	store, profileID, ok := h.items.viewerUserStore(ctx, v)
	if !ok {
		return ""
	}
	resolver, err := dialogueSettingsResolver()
	if err != nil {
		return ""
	}
	resolved, err := resolver.Resolve(ctx, store, settingsresolve.Context{ProfileID: profileID, DeviceID: v.Access.DeviceID},
		[]string{key}, nil)
	if err != nil {
		return ""
	}
	for _, eff := range resolved {
		var language string
		if eff.Key == key && json.Unmarshal(eff.Value, &language) == nil {
			return language
		}
	}
	return ""
}

var dialogueSettingsResolver = sync.OnceValues(func() (*settingsresolve.Resolver, error) {
	contract, err := settingscontract.Load()
	if err != nil {
		return nil, err
	}
	return settingsresolve.New(contract), nil
})

// dialogueFailure logs err and answers dialogueReadError; a request that was
// canceled answers its own error so the router can leave it unlogged.
func (h *CatalogResourceHandler) dialogueFailure(ctx context.Context, what string, err error) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	slog.ErrorContext(ctx, "dialogue read failed", "component", "dialogue", "step", what, "error", err)
	return dialogueReadError(err, "Failed to read dialogue")
}

// dialogueReadError answers a failed Watch Companion read: 503 with
// Retry-After when the database failure can pass by itself, else 500 with
// message.
func dialogueReadError(err error, message string) *APIError {
	if passingStoreFailure(err) {
		e := apiError(http.StatusServiceUnavailable, "dependency_unavailable", "The Watch Companion is temporarily unavailable; try again shortly.")
		e.RetryAfter = storeRetryAfter
		return e
	}
	return apiError(http.StatusInternalServerError, "internal_error", message)
}

// passingStoreFailure reports a database failure that can pass by itself:
// Postgres unreachable, timed out, or refusing work for a passing reason. It
// matches *net.OpError, not net.Error, which a file system errno also
// satisfies.
func passingStoreFailure(err error) bool {
	var pgErr *pgconn.PgError
	if errors.As(err, &pgErr) {
		// The connection, rollback, resource and operator classes, and a write
		// refused by a primary being demoted.
		return pgErr.Code == "25006" ||
			(len(pgErr.Code) == 5 && slices.Contains([]string{"08", "40", "53", "57"}, pgErr.Code[:2]))
	}
	var connectErr *pgconn.ConnectError
	var netErr *net.OpError
	return errors.Is(err, context.DeadlineExceeded) || pgconn.Timeout(err) ||
		errors.As(err, &connectErr) || errors.As(err, &netErr) || errors.Is(err, io.ErrUnexpectedEOF)
}
