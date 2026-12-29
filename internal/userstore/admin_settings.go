package userstore

import (
	"context"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
)

// AdminSettingValueFilter narrows an administrator's pages of an account's
// stored values. A zero member matches every row, so the zero filter pages
// the whole account. The filter narrows the rows the keyset walks without
// changing their order, so a cursor stays valid for the same filter.
type AdminSettingValueFilter struct {
	// Scope keeps rows stored at this scope.
	Scope settingscontract.Scope
	// ProfileID keeps rows belonging to this profile.
	ProfileID string
	// Keys keeps rows whose key is one of these.
	Keys []string
}

// AdminSettingValuePager is the bounded administrator inspection projection.
// It is optional so transaction-only stores do not advertise unsupported reads.
type AdminSettingValuePager interface {
	ListAdminSettingValuesPage(ctx context.Context, filter AdminSettingValueFilter, after SettingIdentity, limit int) ([]SettingValue, bool, error)
}
