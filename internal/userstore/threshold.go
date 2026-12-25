package userstore

import (
	"context"
	"strconv"
)

// The admin settings the watch thresholds come from.
const (
	WatchedThresholdSettingKey   = "playback.watched_threshold"
	MinResumeThresholdSettingKey = "playback.min_resume_threshold"
	// MinResumeUnitSettingKey picks the min-resume rule: a share of the
	// runtime (MinResumeUnitPercent) or a fixed time into playback
	// (MinResumeUnitMinutes).
	MinResumeUnitSettingKey    = "playback.min_resume_unit"
	MinResumeMinutesSettingKey = "playback.min_resume_minutes"

	MinResumeUnitPercent = "percent"
	MinResumeUnitMinutes = "minutes"

	// DefaultMinResumeMinutes is the admin default of
	// MinResumeMinutesSettingKey, which stays unstored until changed.
	DefaultMinResumeMinutes = 1
)

// ProgressThresholds bundles the watched and min-resume thresholds.
// Zero values mean "use defaults" (90% watched, 5% min-resume).
type ProgressThresholds struct {
	WatchedPct   int // mark completed above this % (default 90)
	MinResumePct int // discard progress below this % (default 5)
	// MinResumeSeconds, when positive, replaces MinResumePct: progress
	// before this many seconds into playback is discarded.
	MinResumeSeconds float64
	// CreditsStartSeconds is where the played file's end credits start, on
	// the timeline the duration measures; zero when unknown. Reaching it
	// marks the item watched even below WatchedPct.
	CreditsStartSeconds float64
	// WatchedFromSeconds is the earliest position on the duration's timeline
	// that can finish the item; zero means any position can. A part of a
	// multipart presentation recorded on its item's whole timeline sets it to
	// where the last part starts, so finishing an earlier part never finishes
	// the item.
	WatchedFromSeconds float64
}

// Watched reports whether position finishes an item of duration seconds:
// past the watched threshold, or into its end credits.
func (t ProgressThresholds) Watched(position, duration float64) bool {
	if duration <= 0 || position < t.WatchedFromSeconds {
		return false
	}
	if position/duration > WatchedFraction(t.WatchedPct) {
		return true
	}
	return t.CreditsStartSeconds > 0 && t.CreditsStartSeconds < duration && position >= t.CreditsStartSeconds
}

// WatchedFraction converts a watched-threshold percentage (e.g. 90) to a
// fraction (0.9). If pct <= 0, returns the default of 0.9 (90%).
func WatchedFraction(pct int) float64 {
	if pct <= 0 {
		pct = 90
	}
	return float64(pct) / 100.0
}

// MinResumeFraction converts a min-resume percentage (e.g. 5) to a fraction
// (0.05). If pct <= 0, returns the default of 0.05 (5%).
func MinResumeFraction(pct int) float64 {
	if pct <= 0 {
		pct = 5
	}
	return float64(pct) / 100.0
}

// ResolveProgressState classifies one progress event against the thresholds:
// completed (Watched — the returned position resets to 0 so completed rows
// hold no resume point, matching MarkWatched), skip (below the min-resume
// floor — discard entirely), or a plain in-progress update. Completion is
// decided first, so credits that start below the min-resume floor still
// finish the item.
// The single home of the rule shared by both store backends and the
// offline-sync ingest; `completed` remains a one-way latch at the write site.
func ResolveProgressState(position, duration float64, t ProgressThresholds) (pos float64, completed, skip bool) {
	// Clamp malformed client input so negative values can never classify — or
	// persist — as real progress on any backend.
	if position < 0 {
		position = 0
	}
	if duration < 0 {
		duration = 0
	}
	if t.Watched(position, duration) {
		return 0, true, false
	}
	if position > 0 && t.BelowMinResume(position, duration) {
		return position, false, true
	}
	return position, false, false
}

// BelowMinResume reports whether position is too early in the item to resume
// from. It does not consider whether the item is watched.
func (t ProgressThresholds) BelowMinResume(position, duration float64) bool {
	// A fixed time into playback needs no runtime; a share of it does.
	if t.MinResumeSeconds > 0 {
		return position < t.MinResumeSeconds
	}
	return duration > 0 && position/duration < MinResumeFraction(t.MinResumePct)
}

// SettingsReader reads one stored admin setting, returning "" when it is
// unset. Stores that also implement GetMany read every threshold key in one
// query, which matters because the thresholds are read on each progress report.
type SettingsReader interface {
	Get(ctx context.Context, key string) (string, error)
}

type settingsBatchReader interface {
	GetMany(ctx context.Context, keys ...string) (map[string]string, error)
}

var thresholdSettingKeys = []string{
	WatchedThresholdSettingKey,
	MinResumeThresholdSettingKey,
	MinResumeUnitSettingKey,
	MinResumeMinutesSettingKey,
}

// ThresholdsFromSettings reads the watch thresholds from the stored admin
// settings. A nil reader, a failed read, and unset or invalid values all keep
// the defaults.
func ThresholdsFromSettings(ctx context.Context, r SettingsReader) ProgressThresholds {
	if r == nil {
		return ProgressThresholds{}
	}
	if batch, ok := r.(settingsBatchReader); ok {
		if values, err := batch.GetMany(ctx, thresholdSettingKeys...); err == nil {
			return thresholdsFromValues(values)
		}
	}
	values := make(map[string]string, len(thresholdSettingKeys))
	for _, key := range thresholdSettingKeys {
		values[key], _ = r.Get(ctx, key)
	}
	return thresholdsFromValues(values)
}

func thresholdsFromValues(values map[string]string) ProgressThresholds {
	var t ProgressThresholds
	if pct, err := strconv.Atoi(values[WatchedThresholdSettingKey]); err == nil && pct > 0 {
		t.WatchedPct = pct
	}
	if values[MinResumeUnitSettingKey] == MinResumeUnitMinutes {
		minutes, err := strconv.Atoi(values[MinResumeMinutesSettingKey])
		if err != nil || minutes <= 0 {
			minutes = DefaultMinResumeMinutes
		}
		t.MinResumeSeconds = float64(minutes) * 60
		return t
	}
	if pct, err := strconv.Atoi(values[MinResumeThresholdSettingKey]); err == nil && pct > 0 {
		t.MinResumePct = pct
	}
	return t
}
