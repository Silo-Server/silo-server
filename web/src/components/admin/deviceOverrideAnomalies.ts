import type { AdminDeviceSetting } from "@/hooks/queries/admin/users";
import type { Translate } from "@/i18n";
import { controlKindFor, getSettingDefinition } from "@/lib/settingsDisplay";

// ─────────────────────────────────────────────────────────────────────
// Per-override anomaly detection
//
// We want to point the admin at *specific* overrides that look suspect,
// not just say "this device is anomalous, good luck." These checks run
// off the override values themselves (no extra network calls), so the
// signal is bounded but immediate:
//
//   • extreme  — for sliders, value is ≥40% of the way across the full
//     [min,max] range away from the default. Catches things like a -3500ms
//     audio sync or a 50%-from-center subtitle offset that suggest someone
//     was working around a problem and forgot to revert.
//   • conflict — pairwise inconsistencies between settings on the same
//     device, e.g. HDR disabled while DV Profile-7 fallback is enabled.
//     Needs the whole settings list to evaluate, hence the Map output.
//   • stale    — when the device itself is dormant, every override on it
//     is suspect. Caller passes the device-level signal in.
//
// We deliberately do NOT flag "override value matches the manifest
// default" as an anomaly. The fallback chain is device → profile →
// manifest, and we only have the manifest layer in scope here — so a row
// that matches the manifest default may still be doing real work against
// the profile default. The iOS/tvOS clients also write current state on
// registration and treat the explicit value as authoritative regardless
// of the manifest's idea of a default; flagging those rows as redundant
// produced confusing false positives.
// ─────────────────────────────────────────────────────────────────────

export type SettingAnomalyKind = "extreme" | "conflict" | "stale";

export interface SettingAnomaly {
  kind: SettingAnomalyKind;
  /** Short, human-readable explanation rendered inline under the row. */
  reason: string;
}

/**
 * Compute pairwise conflict anomalies across all overrides on the active
 * profile. Returns a `key → anomaly` map; rows whose key is absent have
 * no conflict (they may still be flagged as redundant/extreme/stale by
 * {@link getSettingAnomaly}).
 */
export function detectSettingConflicts(
  settings: readonly AdminDeviceSetting[],
  t: Translate,
): Map<string, SettingAnomaly> {
  const out = new Map<string, SettingAnomaly>();
  const byKey = new Map(settings.map((s) => [s.key, s.value]));

  // HDR disabled but Profile-7 → HDR10 fallback is on. The fallback only
  // matters when HDR is in play, so this is almost certainly a misconfig.
  if (
    byKey.get("player.hdr_enabled") === "false" &&
    byKey.get("player.dv_profile7_hdr10_fallback") === "true"
  ) {
    out.set("player.dv_profile7_hdr10_fallback", {
      kind: "conflict",
      reason: t("web.admin.common.deviceOverrides.conflict.dvFallbackWithoutHdr"),
    });
    out.set("player.hdr_enabled", {
      kind: "conflict",
      reason: t("web.admin.common.deviceOverrides.conflict.hdrWithDvFallback"),
    });
  }

  // Auto-skip credits without auto-play next is a degenerate setup —
  // skipping credits goes to a black screen instead of the next episode.
  if (
    byKey.get("playback.auto_skip_credits") === "true" &&
    byKey.get("playback.auto_play_next") === "false"
  ) {
    out.set("playback.auto_skip_credits", {
      kind: "conflict",
      reason: t("web.admin.common.deviceOverrides.conflict.skipCreditsWithoutAutoPlay"),
    });
  }

  return out;
}

/**
 * Compute the anomaly (if any) for a single override row, using only the
 * setting itself plus a couple of out-of-band signals (device dormancy,
 * pre-computed conflict map). Returns null when nothing is suspect.
 */
export function getSettingAnomaly(
  setting: AdminDeviceSetting,
  isOverride: boolean,
  t: Translate,
  options: {
    /** Days the device has been dormant; flagged when > 30. */
    deviceStaleDays?: number | null;
    /** Pairwise conflict map from {@link detectSettingConflicts}. */
    conflicts?: Map<string, SettingAnomaly>;
  } = {},
): SettingAnomaly | null {
  // Don't flag synthesized default rows — they aren't an override yet, so
  // there's nothing for the admin to act on.
  if (!isOverride) return null;

  // Conflicts trump everything else — pairwise mistakes are the most
  // actionable signal we have.
  const conflict = options.conflicts?.get(setting.key);
  if (conflict) return conflict;

  const definition = getSettingDefinition(setting.key);

  // Extreme: slider value is far from the default. We use a fraction of
  // the [min,max] range so each slider's threshold scales with its own
  // sensitivity rather than picking arbitrary unit thresholds per key.
  if (
    definition &&
    controlKindFor(definition) === "slider" &&
    definition.minimum !== undefined &&
    definition.maximum !== undefined
  ) {
    const v = Number(setting.value);
    const def = Number(definition.defaultValue ?? 0);
    if (Number.isFinite(v) && Number.isFinite(def)) {
      const range = Math.abs(definition.maximum - definition.minimum);
      const distance = Math.abs(v - def);
      if (range > 0 && distance / range >= 0.4) {
        const unit = definition.unit ? ` ${definition.unit}` : "";
        return {
          kind: "extreme",
          reason: t("web.admin.common.deviceOverrides.anomaly.extreme", {
            value: `${v}${unit}`,
            default_value: `${def}${unit}`,
          }),
        };
      }
    }
  }

  // Stale: device itself is dormant. Every override on it is suspect.
  if (options.deviceStaleDays != null && options.deviceStaleDays > 30) {
    return {
      kind: "stale",
      reason: t("web.admin.common.deviceOverrides.anomaly.stale", {
        count: options.deviceStaleDays,
        count_text: options.deviceStaleDays,
      }),
    };
  }

  return null;
}
