package watchsync

import (
	"context"
	"log/slog"
)

// ImportPolicy decides whether people may import history from a provider.
// An admin can block a provider for import (historyimport.PersonalPolicy);
// exports and scrobbles to it are not affected.
type ImportPolicy interface {
	ProviderImportAllowed(ctx context.Context, provider string) (bool, error)
}

// SetImportPolicy installs the import policy. Without it every provider may
// import. Call it before the service starts syncing.
func (s *Service) SetImportPolicy(policy ImportPolicy) {
	if s != nil {
		s.importPolicy = policy
	}
}

// importAllowed reports whether a sync may import from provider. It reads the
// policy on every run, so blocking a provider applies to the next run of every
// connection. A failed read does not import.
func (s *Service) importAllowed(ctx context.Context, provider string) bool {
	if s.importPolicy == nil {
		return true
	}
	allowed, err := s.importPolicy.ProviderImportAllowed(ctx, provider)
	if err != nil {
		slog.WarnContext(ctx, "watch provider sync: reading the import policy failed; skipping imports", "provider", provider, "error", err)
		return false
	}
	return allowed
}

// withoutImports turns off every flow that brings data into Silo for one
// run. The connection's stored preferences are unchanged: the sync never
// writes these flags back.
func withoutImports(conn Connection) Connection {
	conn.ImportWatchedEnabled = false
	conn.ImportProgressEnabled = false
	conn.ImportFavoritesEnabled = false
	conn.ImportWatchlistEnabled = false
	conn.ImportRatingsEnabled = false
	return conn
}
