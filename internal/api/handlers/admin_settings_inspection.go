package handlers

import (
	"context"
	"errors"
	"maps"
	"slices"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/publicurl"
)

var ErrAdminSettingsUnavailable = errors.New("administrator settings unavailable")

// InspectAdminSettings shares runtime defaults and secret redaction with the
// bridge handlers. Clone before redacting: stores may return a cached map.
func (h *AdminHandler) InspectAdminSettings(ctx context.Context, effective bool) (map[string]string, error) {
	if h.SettingsRepo == nil {
		return nil, ErrAdminSettingsUnavailable
	}
	values, err := h.SettingsRepo.GetAll(ctx)
	if err != nil {
		return nil, err
	}
	values = maps.Clone(values)
	if effective {
		values = h.effectiveAdminSettings(values)
	}
	if values == nil {
		values = map[string]string{}
	}
	redactAdminSettings(values)
	return values, nil
}

type AdminSensitiveSettingsStatus struct {
	Configured   []string
	ManagedByEnv []string
	// ManagedByEnvVars names the environment variable that sets each key in
	// ManagedByEnv.
	ManagedByEnvVars map[string]string
}

func (h *AdminHandler) InspectAdminSensitiveSettings(ctx context.Context) (AdminSensitiveSettingsStatus, error) {
	if h.SettingsRepo == nil {
		return AdminSensitiveSettingsStatus{}, ErrAdminSettingsUnavailable
	}
	all, err := h.SettingsRepo.GetAll(ctx)
	if err != nil {
		return AdminSensitiveSettingsStatus{}, err
	}
	return h.adminSensitiveSettingsStatus(all), nil
}

func (h *AdminHandler) adminSensitiveSettingsStatus(all map[string]string) AdminSensitiveSettingsStatus {
	configured := map[string]struct{}{}
	for key := range sensitiveSettingKeys {
		if machineManagedSettingKeys[key] {
			continue
		}
		if all[key] != "" || h.BootstrapSensitiveConfigured[key] || h.BootstrapSensitiveValues[key] != "" {
			configured[key] = struct{}{}
		}
	}
	out := AdminSensitiveSettingsStatus{Configured: slices.Sorted(maps.Keys(configured)), ManagedByEnv: []string{}, ManagedByEnvVars: map[string]string{}}
	if out.Configured == nil {
		out.Configured = []string{}
	}
	for key, present := range h.BootstrapSensitiveConfigured {
		if present {
			out.ManagedByEnv = append(out.ManagedByEnv, key)
			if name := h.BootstrapEnvVars[key]; name != "" {
				out.ManagedByEnvVars[key] = name
			}
		}
	}
	slices.Sort(out.ManagedByEnv)
	return out
}

// AdminSettingsSnapshot stays inside the server. Raw values are used only to
// construct a keyed validator; transports must return the redacted projections.
type AdminSettingsSnapshot struct {
	Stored           map[string]string
	Effective        map[string]string
	VisibleStored    map[string]string
	VisibleEffective map[string]string
}

// ValidatorValues keeps secret settings in the guarded settings revision while
// excluding internal task state that administrators cannot read or edit.
func (s AdminSettingsSnapshot) ValidatorValues() (stored, effective map[string]string) {
	stored = maps.Clone(s.Stored)
	effective = maps.Clone(s.Effective)
	isMachineManaged := func(key, _ string) bool { return machineManagedSettingKeys[key] }
	maps.DeleteFunc(stored, isMachineManaged)
	maps.DeleteFunc(effective, isMachineManaged)
	return stored, effective
}

func (h *AdminHandler) adminSettingsSnapshot(stored map[string]string) AdminSettingsSnapshot {
	raw := maps.Clone(stored)
	effective := h.effectiveAdminSettings(raw)
	visibleStored := maps.Clone(raw)
	visibleEffective := maps.Clone(effective)
	redactAdminSettings(visibleStored)
	redactAdminSettings(visibleEffective)
	return AdminSettingsSnapshot{Stored: raw, Effective: effective, VisibleStored: visibleStored, VisibleEffective: visibleEffective}
}
func (h *AdminHandler) InspectAdminSettingsSnapshot(ctx context.Context) (AdminSettingsSnapshot, error) {
	if h.SettingsRepo == nil {
		return AdminSettingsSnapshot{}, ErrAdminSettingsUnavailable
	}
	stored, err := h.SettingsRepo.GetAll(ctx)
	if err != nil {
		return AdminSettingsSnapshot{}, err
	}
	return h.adminSettingsSnapshot(stored), nil
}

// SnapshotAdminSettings projects a transaction-owned snapshot using the same
// bootstrap values and redaction rules as settings inspection and writes.
func (h *AdminHandler) SnapshotAdminSettings(stored map[string]string) AdminSettingsSnapshot {
	return h.adminSettingsSnapshot(stored)
}

// AdminPublicURLStatus is who can open a public URL, and whether links and
// emails are built on it.
type AdminPublicURLStatus struct {
	Address        string
	Reach          publicurl.Reach
	Confirmed      bool
	LinksAvailable bool
}

// InspectAdminPublicURL reports on address, or on the server's public URL when
// address is blank.
func (h *AdminHandler) InspectAdminPublicURL(ctx context.Context, address string) (AdminPublicURLStatus, error) {
	if h.SettingsRepo == nil {
		return AdminPublicURLStatus{}, ErrAdminSettingsUnavailable
	}
	stored, err := h.SettingsRepo.GetAll(ctx)
	if err != nil {
		return AdminPublicURLStatus{}, err
	}
	settings := h.effectiveAdminSettings(stored)
	if address = publicurl.Canonical(address); address == "" {
		address = publicurl.Canonical(settings[config.ServerPublicURLSettingKey])
	}
	approval := publicurl.Approval{
		Confirmed: settings[config.PublicURLPrivateConfirmedSettingKey],
		Kept:      stored[config.PublicURLPrivateKeptSettingKey],
	}
	return AdminPublicURLStatus{
		Address: address, Reach: publicurl.Classify(address),
		Confirmed: approval.IsConfirmed(address), LinksAvailable: approval.LinksAllowed(address),
	}, nil
}
