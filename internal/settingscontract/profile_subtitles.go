package settingscontract

import (
	"encoding/json"
	"errors"
	"fmt"

	"github.com/Silo-Server/silo-server/internal/settingskeys"
)

// NewProfileSubtitlesKey holds one snapshot for creation. A live admin_default
// would also change the preferences of existing profiles with no saved value.
const NewProfileSubtitlesKey = "playback.new_profile_subtitles"

// NewProfileSubtitles validates the administrator's sparse set of profile
// preferences against the same schemas used by the settings API.
func NewProfileSubtitles(raw string) (map[string]json.RawMessage, error) {
	if raw == "" || raw == "{}" {
		return map[string]json.RawMessage{}, nil
	}
	if err := rejectDuplicateKeys([]byte(raw)); err != nil {
		return nil, err
	}
	var values map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &values); err != nil || values == nil {
		return nil, errors.New("expected an object of subtitle settings")
	}
	contract, err := Load()
	if err != nil {
		return nil, err
	}
	for key, value := range values {
		switch key {
		case settingskeys.PlaybackSubtitleLanguage, settingskeys.PlaybackSubtitleFallbackLanguage, settingskeys.PlaybackSubtitleMode,
			settingskeys.PlaybackShowForcedSubtitles, settingskeys.PlaybackSubtitleAppearance:
		default:
			return nil, fmt.Errorf("unsupported subtitle setting %q", key)
		}
		def, ok := contract.Lookup(key)
		if !ok {
			return nil, fmt.Errorf("missing setting definition for %q", key)
		}
		values[key], err = def.ValueSchema.NormalizeValue(value, ObjectSchemas())
		if err != nil {
			return nil, fmt.Errorf("%s: %w", key, err)
		}
	}
	return values, nil
}
