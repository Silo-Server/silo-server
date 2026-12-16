// Package directconn reports the API host's direct-connection readiness.
package directconn

import (
	"context"
	"strings"

	"github.com/Silo-Server/silo-server/internal/config"
)

// SettingsStore reads persisted administrator settings.
type SettingsStore interface {
	GetAll(context.Context) (map[string]string, error)
}

type settings struct {
	enabled, portMapping bool
	stunServers          string
	// announced is the administrator's announced endpoint list. The engine
	// applies it live, so it is not an input of the engine or of the probe.
	announced string
}

func readSettings(ctx context.Context, store SettingsStore) (settings, error) {
	stored, err := store.GetAll(ctx)
	if err != nil {
		return settings{}, err
	}
	effective := config.EffectiveAdminSettings(stored)
	return settings{enabled: effective[config.DirectConnectionsEnabledSettingKey] == "true", portMapping: effective[config.DirectConnectionsPortMappingSettingKey] == "true", stunServers: effective[config.DirectConnectionsSTUNServersSettingKey], announced: effective[config.DirectConnectionsAnnouncedEndpointsSettingKey]}, nil
}

// withoutAnnounced returns the settings with the announced list cleared. The
// engine restart check and the readiness probe compare these: both read only
// enabled, portMapping and stunServers, so a list-only change restarts neither.
// A field that only one of them stops reading needs its own method.
func (s settings) withoutAnnounced() settings {
	s.announced = ""
	return s
}

func (s settings) servers() []string { return strings.Split(s.stunServers, ",") }
