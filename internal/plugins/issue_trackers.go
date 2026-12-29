package plugins

import (
	"context"
	"errors"
	"fmt"

	pluginv1 "github.com/Silo-Server/silo-plugin-sdk/pkg/pluginproto/silo/plugin/v1"
	"github.com/Silo-Server/silo-plugin-sdk/pkg/pluginsdk/capability"

	"github.com/Silo-Server/silo-server/internal/pluginhost"
)

// IssueTracker is an issue_tracker.v1 capability an enabled installation
// declares, read from its stored capability record without starting it.
type IssueTracker struct {
	InstallationID int
	PluginID       string
	CapabilityID   string
	DisplayName    string
	Description    string
	Descriptor     *pluginv1.IssueTrackerDescriptor
	// ConnectionSchema is the capability's first config schema: the
	// connection form an administrator fills in beside the URL and key.
	ConnectionSchema *pluginv1.ConfigSchema
}

// ErrIssueTrackerUnavailable means no enabled installation provides the
// tracker capability.
var ErrIssueTrackerUnavailable = errors.New("plugins: issue tracker is not installed or is turned off")

// IssueTrackers lists the issue_tracker.v1 capabilities of enabled,
// non-builtin installations. A tracker is named by plugin and capability ID,
// and direct archive installs can leave two enabled installations of one
// plugin; each tracker is listed once, from the oldest installation, as
// notification channels are, so IssueTrackerClient calls the one listed.
func (s *Service) IssueTrackers(ctx context.Context) ([]IssueTracker, error) {
	if s == nil || s.installations == nil {
		return nil, errors.New("plugin installations are not configured")
	}
	installations, err := s.installations.ListEnabledWithCapabilityTypes(ctx, []string{capability.IssueTracker})
	if err != nil {
		return nil, fmt.Errorf("list issue tracker plugins: %w", err)
	}
	var out []IssueTracker
	listed := make(map[[2]string]struct{})
	for _, installation := range installations {
		if installation == nil || installation.IsBuiltin() {
			continue
		}
		records, err := s.installations.ListCapabilities(ctx, installation.ID)
		if err != nil {
			return nil, fmt.Errorf("list plugin capabilities: %w", err)
		}
		for _, record := range records {
			if record == nil || record.Type != capability.IssueTracker {
				continue
			}
			key := [2]string{installation.PluginID, record.ID}
			if _, dup := listed[key]; dup {
				continue
			}
			descriptor, err := DecodeCapability(record)
			if err != nil {
				// A record this build can't read is left out rather than
				// failing the list.
				continue
			}
			tracker := IssueTracker{
				InstallationID: installation.ID, PluginID: installation.PluginID, CapabilityID: record.ID,
				DisplayName: descriptor.GetDisplayName(), Description: descriptor.GetDescription(),
				Descriptor: descriptor.GetIssueTracker(),
			}
			if tracker.Descriptor == nil {
				tracker.Descriptor = &pluginv1.IssueTrackerDescriptor{}
			}
			if schemas := descriptor.GetConfigSchema(); len(schemas) > 0 {
				tracker.ConnectionSchema = schemas[0]
			}
			listed[key] = struct{}{}
			out = append(out, tracker)
		}
	}
	return out, nil
}

// IssueTrackerByPluginID returns the tracker capability of an enabled
// installation of pluginID, or ErrIssueTrackerUnavailable.
func (s *Service) IssueTrackerByPluginID(ctx context.Context, pluginID, capabilityID string) (IssueTracker, error) {
	trackers, err := s.IssueTrackers(ctx)
	if err != nil {
		return IssueTracker{}, err
	}
	for _, t := range trackers {
		if t.PluginID == pluginID && t.CapabilityID == capabilityID {
			return t, nil
		}
	}
	return IssueTracker{}, ErrIssueTrackerUnavailable
}

// IssueTrackerClient returns the tracker client of an enabled installation
// of pluginID, starting the plugin when needed.
func (s *Service) IssueTrackerClient(ctx context.Context, pluginID, capabilityID string) (*pluginhost.IssueTrackerClient, error) {
	tracker, err := s.IssueTrackerByPluginID(ctx, pluginID, capabilityID)
	if err != nil {
		return nil, err
	}
	client, err := s.ensureClient(ctx, tracker.InstallationID)
	if err != nil {
		return nil, err
	}
	return client.IssueTracker(capabilityID)
}
