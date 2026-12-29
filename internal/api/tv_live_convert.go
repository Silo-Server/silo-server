package api

import (
	"context"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/config"
	"github.com/Silo-Server/silo-server/internal/livetv"
	"github.com/Silo-Server/silo-server/internal/serversettings"
)

// liveMayConvert is hub.Config.MayConvert: the administrator's settings for the
// conversions that cost most, 4K and tone mapping, hold for live channels as
// they do for the library. They are read for each conversion, so one turned off
// holds from the next start on.
func liveMayConvert(settings *serversettings.ServerSettingsRepo) func(context.Context, livetv.StreamInfo, livetv.RenditionPlan) error {
	return func(ctx context.Context, info livetv.StreamInfo, plan livetv.RenditionPlan) error {
		var needs []string
		if info.Is4K() {
			needs = append(needs, config.Allow4KTranscodeSettingKey)
		}
		if plan.ToneMap != "" {
			needs = append(needs, config.PlaybackTranscodeSoftwareToneMapSettingKey)
		}
		if len(needs) == 0 {
			return nil
		}
		stored, err := settings.GetMany(ctx, needs...)
		if err != nil {
			return fmt.Errorf("%w: reading the conversion settings: %w", livetv.ErrCoordination, err)
		}
		for _, key := range needs {
			if !config.AdminSettingEnabled(key, stored[key]) {
				return &livetv.LimitError{Scope: livetv.LimitConversionOff}
			}
		}
		return nil
	}
}
