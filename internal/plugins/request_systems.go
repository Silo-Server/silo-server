package plugins

import (
	"context"
	"errors"
	"fmt"

	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/capability"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

// RequestSystem is a request_system.v1 capability an enabled installation
// declares, read from its stored capability record without starting it.
type RequestSystem struct {
	InstallationID int
	PluginID       string
	CapabilityID   string
	DisplayName    string
	Description    string
	// UsesRequesterEmail says the plugin matches people by email address.
	UsesRequesterEmail bool
	// SupportsRules says administrators can make rules for the plugin.
	SupportsRules    bool
	WholeSeriesOnly  bool
	ImportFromRouter string
	runtime          installationRuntime // package and generation that offered the import
}

// ErrRequestSystemUnavailable means no enabled installation provides the
// request system.
var ErrRequestSystemUnavailable = errors.New("plugins: request system is not installed or is turned off")

// RequestSystems lists the request systems of enabled, non-builtin
// installations. Two installations of one plugin are listed once, from the
// oldest, as issue trackers are.
func (s *Service) RequestSystems(ctx context.Context) ([]RequestSystem, error) {
	if s == nil || s.installations == nil {
		return nil, errors.New("plugin installations are not configured")
	}
	installations, err := s.installations.ListEnabledWithCapabilityTypes(ctx, []string{capability.RequestSystem})
	if err != nil {
		return nil, fmt.Errorf("list request system plugins: %w", err)
	}
	var out []RequestSystem
	listed := make(map[string]struct{})
	for _, installation := range installations {
		if installation == nil || installation.IsBuiltin() || isReservedPluginID(installation.PluginID) {
			continue
		}
		if _, dup := listed[installation.PluginID]; dup {
			continue
		}
		records, err := s.installations.ListCapabilities(ctx, installation.ID)
		if err != nil {
			return nil, fmt.Errorf("list plugin capabilities: %w", err)
		}
		for _, record := range records {
			if record == nil || record.Type != capability.RequestSystem {
				continue
			}
			descriptor, err := DecodeCapability(record)
			if err != nil {
				// A record this build can't read is left out rather than
				// failing the list.
				continue
			}
			listed[installation.PluginID] = struct{}{}
			out = append(out, RequestSystem{
				InstallationID: installation.ID, PluginID: installation.PluginID, CapabilityID: record.ID,
				DisplayName: descriptor.GetDisplayName(), Description: descriptor.GetDescription(),
				UsesRequesterEmail: descriptor.GetRequestSystem().GetUsesRequesterEmail(),
				SupportsRules:      descriptor.GetRequestSystem().GetSupportsRules(),
				WholeSeriesOnly:    descriptor.GetRequestSystem().GetWholeSeriesOnly(),
				ImportFromRouter:   descriptor.GetRequestSystem().GetImportFromRouter(),
				runtime:            runtimeOf(installation),
			})
			break // a manifest declares one
		}
	}
	return out, nil
}

// RequestSystemClient returns the client of an enabled request system,
// starting the plugin when needed.
func (s *Service) RequestSystemClient(ctx context.Context, pluginID, capabilityID string) (*pluginhost.RequestSystemClient, error) {
	systems, err := s.RequestSystems(ctx)
	if err != nil {
		return nil, err
	}
	for _, system := range systems {
		if system.PluginID != pluginID || system.CapabilityID != capabilityID {
			continue
		}
		client, err := s.ensureClient(ctx, system.InstallationID)
		if err != nil {
			return nil, err
		}
		return client.RequestSystem(capabilityID)
	}
	return nil, ErrRequestSystemUnavailable
}

// SendSettings gives the plugin process on this server the saved settings
// again. A plugin that saves its own settings changes them in the process that
// saved them, and an administrator's page reaches one server. It reports false
// when the plugin is not running here: it reads them when it starts.
func (s *Service) SendSettings(ctx context.Context, installationID int) (bool, error) {
	// A start reads the settings under this lock too. Without it, a plugin
	// being started could keep the older ones, or get those read here.
	lock := s.runtimeLock(installationID)
	if err := lock.lockContext(ctx); err != nil {
		return false, err
	}
	defer lock.Unlock()
	if !s.host.Running(installationID) {
		return false, nil
	}
	config, err := s.globalConfigEntries(ctx, installationID)
	if err != nil {
		return false, err
	}
	client, err := s.host.Client(installationID)
	if errors.Is(err, pluginhost.ErrClientNotFound) {
		return false, nil // it stopped meanwhile
	}
	if err != nil {
		return false, err
	}
	if err := client.Configure(ctx, config); err != nil {
		return false, fmt.Errorf("give plugin installation %d its settings: %w", installationID, err)
	}
	return true, nil
}
