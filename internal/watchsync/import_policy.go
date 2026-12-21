package watchsync

import (
	"context"
	"errors"
	"fmt"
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

var (
	// ErrProviderImportNotAllowed refuses turning an import on for a
	// provider the personal import policy doesn't allow: personal imports
	// are off, or the admin blocked the provider.
	ErrProviderImportNotAllowed = errors.New("this server doesn't allow importing watch history from this provider")
	// ErrImportPolicyUnavailable: the import policy could not be read, so
	// nothing that depends on it was changed.
	ErrImportPolicyUnavailable = errors.New("the import policy could not be read")
)

// admitProviderImport refuses turning an import on for provider when the
// policy doesn't allow importing from it.
func (s *Service) admitProviderImport(ctx context.Context, provider string) error {
	if s.importPolicy == nil {
		return nil
	}
	allowed, err := s.importPolicy.ProviderImportAllowed(ctx, provider)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrImportPolicyUnavailable, err)
	}
	if !allowed {
		return ErrProviderImportNotAllowed
	}
	return nil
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

// ProfileImportPolicy refuses imports into a profile that may not import
// history on its own: a child profile (historyimport's child-profile rule).
// AdmitPersonalProfile answers nil for a profile that may import and an
// error naming the refusal otherwise; the error is passed on unchanged, so
// the API answers it as it answers the same refusal from history import.
type ProfileImportPolicy interface {
	AdmitPersonalProfile(ctx context.Context, userID int, profileID string) error
}

// SetProfileImportPolicy installs the child-profile rule. Without it every
// profile may import. Call it before the service starts syncing.
func (s *Service) SetProfileImportPolicy(policy ProfileImportPolicy) {
	if s != nil {
		s.profileImports = policy
	}
}

// admitProfileImports is nil when the profile may import, else the refusal.
func (s *Service) admitProfileImports(ctx context.Context, userID int, profileID string) error {
	if s.profileImports == nil {
		return nil
	}
	return s.profileImports.AdmitPersonalProfile(ctx, userID, profileID)
}

// profileImportsAllowed reports whether a sync may import into conn's
// profile. It reads the profile on every run, so a profile made a child
// profile stops importing on its next scheduled or queued sync. A failed
// read does not import.
func (s *Service) profileImportsAllowed(ctx context.Context, conn Connection) bool {
	err := s.admitProfileImports(ctx, conn.UserID, conn.ProfileID)
	if err != nil {
		slog.WarnContext(ctx, "watch provider sync: the profile may not import; skipping imports",
			"provider", conn.Provider, "user_id", conn.UserID, "profile_id", conn.ProfileID, "error", err)
	}
	return err == nil
}

// enablesImport reports whether update turns on any flow that brings data
// into Silo.
func enablesImport(update ConnectionUpdate) bool {
	for _, flag := range []*bool{update.ImportWatchedEnabled, update.ImportProgressEnabled, update.ImportFavoritesEnabled,
		update.ImportWatchlistEnabled, update.ImportRatingsEnabled} {
		if flag != nil && *flag {
			return true
		}
	}
	return false
}

// importsEnabled reports whether conn has any flow that brings data into
// Silo turned on.
func importsEnabled(conn Connection) bool {
	return conn.ImportWatchedEnabled || conn.ImportProgressEnabled || conn.ImportFavoritesEnabled ||
		conn.ImportWatchlistEnabled || conn.ImportRatingsEnabled
}

// refuseManualImport refuses a manual sync that would import into a profile
// that may not: its connection has an import turned on that the provider
// can serve and the admin allows. A sync that only exports and scrobbles
// goes ahead; so does one for a connection that doesn't exist, which
// admission answers.
func (s *Service) refuseManualImport(ctx context.Context, userID int, profileID, providerKey string) error {
	refusal := s.admitProfileImports(ctx, userID, profileID)
	if refusal == nil {
		return nil
	}
	conn, ok, err := s.repo.GetConnection(ctx, providerKey, userID, profileID)
	if err != nil {
		return err
	}
	if !ok || !importsEnabled(conn) || !s.importAllowed(ctx, providerKey) {
		return nil
	}
	if provider, known := s.registry.Get(providerKey); known && !CapabilitiesImport(provider.Capabilities()) {
		return nil
	}
	return refusal
}

// importStartRecorder records that a profile started bringing its watch
// history in (historyimport.ProfileRules.RecordWatchHistoryStarted).
type importStartRecorder interface {
	RecordWatchHistoryStarted(ctx context.Context, userID int, profileID string)
}

// recordImportStarted records it through the profile import policy when the
// policy can; best effort.
func (s *Service) recordImportStarted(ctx context.Context, userID int, profileID string) {
	if recorder, ok := s.profileImports.(importStartRecorder); ok {
		recorder.RecordWatchHistoryStarted(ctx, userID, profileID)
	}
}
