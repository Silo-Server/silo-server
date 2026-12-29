package api

import (
	"github.com/Silo-Server/silo-server/internal/api/handlers"
	apimw "github.com/Silo-Server/silo-server/internal/api/middleware"
)

// AdminHandlers are the router's admin services that another listener, the
// Audiobookshelf-compatible one, serves its admin routes through, so both
// surfaces apply the same validation and side effects. A member is nil when
// this router did not build it.
type AdminHandlers struct {
	Libraries *handlers.LibraryHandler
	Admin     *handlers.AdminHandler
	Email     *handlers.EmailHandler
	// ActingAdmin is the acting-admin decision the admin route groups
	// enforce, operator policy included.
	ActingAdmin apimw.ActingAdminDecider
}
