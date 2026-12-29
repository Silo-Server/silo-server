package userstore

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"

	"github.com/google/uuid"

	"github.com/Silo-Server/silo-server/internal/settingscontract"
	"github.com/Silo-Server/silo-server/internal/settingskeys"
)

// CreateProfileWithSubtitles snapshots the server choice inside the same
// transaction as the profile. The caller writes any explicit preferences
// itself, including empty values and profile set resets.
func CreateProfileWithSubtitles(ctx context.Context, tx PreferenceSettingsWriter, p Profile, explicit func(string) bool) ([]string, error) {
	raw, err := tx.NewProfileSubtitles(ctx)
	if err != nil {
		return nil, fmt.Errorf("reading new profile subtitles: %w", err)
	}
	return CreateProfileWithSubtitleSnapshot(ctx, tx, p, raw, explicit)
}

// CreateProfileWithSubtitleSnapshot lets a caller that already holds an
// account transaction supply the defaults it read on that connection.
func CreateProfileWithSubtitleSnapshot(ctx context.Context, tx PreferenceSettingsWriter, p Profile, raw string, explicit func(string) bool) ([]string, error) {
	values, err := settingscontract.NewProfileSubtitles(raw)
	if err != nil {
		// An older node can save an unknown setting without validating it.
		// Keep account and profile creation available until an admin resets it.
		slog.WarnContext(ctx, "ignoring invalid subtitle defaults for new profiles")
		values = nil
	}
	if p.ID == "" {
		p.ID = uuid.NewString()
	}
	if explicit == nil {
		// Account provisioning supplies no preferences. The store API
		// historically treats a zero forced flag as omitted.
		p.ShowForcedSubtitles = true
		if p.SubtitleLanguage != "" {
			delete(values, settingskeys.PlaybackSubtitleLanguage)
		}
		if p.SubtitleMode != "" {
			delete(values, settingskeys.PlaybackSubtitleMode)
		}
	}
	for key, value := range values {
		if explicit != nil && explicit(key) {
			delete(values, key)
			continue
		}
		switch key {
		case settingskeys.PlaybackSubtitleLanguage:
			err = json.Unmarshal(value, &p.SubtitleLanguage)
		case settingskeys.PlaybackSubtitleMode:
			err = json.Unmarshal(value, &p.SubtitleMode)
		case settingskeys.PlaybackShowForcedSubtitles:
			err = json.Unmarshal(value, &p.ShowForcedSubtitles)
		}
		if err != nil {
			return nil, err
		}
	}
	if err := tx.CreateProfile(ctx, p); err != nil {
		return nil, err
	}
	// Both insert paths default a false flag to true. Apply an explicit
	// off before the profile can be observed by readers.
	if !p.ShowForcedSubtitles {
		if err := tx.UpdateProfile(ctx, p.ID, UpdateProfileInput{ShowForcedSubtitles: &p.ShowForcedSubtitles}); err != nil {
			return nil, err
		}
	}
	var keys []string
	for key, value := range values {
		id := SettingIdentity{Key: key, Scope: settingscontract.ScopeProfile, ProfileID: p.ID}
		if _, err := tx.UpsertSettingValue(ctx, id, value); err != nil {
			return nil, err
		}
		keys = append(keys, key)
	}
	return keys, nil
}
