import type { AdminDeviceSummary } from "@/api/types";
import {
  classifyPlatform,
  platformKindLabel,
  type PlatformKind,
} from "@/components/admin/deviceOverrides";
import type { MessageKey, Translate } from "@/i18n";
import { formatDecimal } from "@/lib/numberFormat";

export type OverrideRange = "all" | "none" | "1-2" | "3-5" | "6+";
export type RecencyBucket = "all" | "<24h" | "<7d" | "<30d" | ">30d";
export type GroupBy = "user" | "platform" | "activity";
export type SavedView = "anomalies" | "recent" | "hdr" | "subtitle" | "dormant";

const DAY_MS = 86_400_000;
export const PLATFORM_ORDER: PlatformKind[] = ["tv", "mobile", "tablet", "desktop", "unknown"];
export const OVERRIDE_RANGES: Exclude<OverrideRange, "all">[] = ["none", "1-2", "3-5", "6+"];
export const RECENCY_BUCKETS: Exclude<RecencyBucket, "all">[] = ["<24h", "<7d", "<30d", ">30d"];
export const RECENCY_FILTER_LABELS: Record<Exclude<RecencyBucket, "all">, MessageKey> = {
  "<24h": "web.admin.devices.filters.recency24h",
  "<7d": "web.admin.devices.filters.recency7d",
  "<30d": "web.admin.devices.filters.recency30d",
  ">30d": "web.admin.devices.filters.recencyOlder",
};
const ACTIVITY_GROUP_LABELS: Record<Exclude<RecencyBucket, "all">, MessageKey> = {
  "<24h": "web.admin.devices.group.last24h",
  "<7d": "web.admin.devices.group.thisWeek",
  "<30d": "web.admin.devices.group.thisMonth",
  ">30d": "web.admin.devices.group.older",
};

// ─────────────────────────────────────────────────────────────────────
// helpers
// ─────────────────────────────────────────────────────────────────────

export function ageInDays(iso: string | undefined): number | null {
  if (!iso) return null;
  const t = new Date(iso).getTime();
  if (Number.isNaN(t)) return null;
  return (Date.now() - t) / DAY_MS;
}

export function bucketRecency(iso: string | undefined): Exclude<RecencyBucket, "all"> {
  const d = ageInDays(iso);
  if (d == null) return ">30d";
  if (d < 1) return "<24h";
  if (d < 7) return "<7d";
  if (d < 30) return "<30d";
  return ">30d";
}

export function bucketOverrideCount(n: number): Exclude<OverrideRange, "all"> {
  if (n === 0) return "none";
  if (n <= 2) return "1-2";
  if (n <= 5) return "3-5";
  return "6+";
}

/**
 * Flag devices whose override pattern looks unusual relative to their
 * platform peers. We're conservative here — only data we have at the
 * list level (counts, last-update timestamps) — but two real signals:
 *   1. override_count is significantly higher than the platform median
 *   2. device hasn't been touched in 30+ days but still has overrides
 * Deeper per-key divergence detection requires the detail endpoint and
 * is left for a follow-up.
 */
/**
 * Reason a device was flagged anomalous. Carries the actual numbers so the
 * detail pane can show *why* — "6 overrides · 2× iOS median (3)" beats a
 * vague "diverges from platform peers" every time.
 */
export interface DeviceAnomalyReason {
  /** Which signals triggered the flag — both can be true. */
  outlier: boolean;
  stale: boolean;
  /** Override count on this device. */
  overrideCount: number;
  /** Median override count across same-platform peers. */
  platformMedian: number;
  /** Platform classification used for the comparison. */
  platform: PlatformKind;
  /** Days since `last_updated`, rounded down. Null if unknown. */
  staleDays: number | null;
  /** One-line summary suitable for a 2-line readout cell. */
  summary: string;
  /** Longer human explanation, used for tooltips and inline reason text. */
  detail: string;
}

export function detectAnomalies(
  devices: AdminDeviceSummary[],
  t: Translate,
): Map<string, DeviceAnomalyReason> {
  const flagged = new Map<string, DeviceAnomalyReason>();
  if (devices.length === 0) return flagged;

  const byPlatform = new Map<PlatformKind, number[]>();
  devices.forEach((d) => {
    const k = classifyPlatform(d.device_platform);
    const arr = byPlatform.get(k) ?? [];
    arr.push(d.override_count ?? 0);
    byPlatform.set(k, arr);
  });
  const medianByPlatform = new Map<PlatformKind, number>();
  byPlatform.forEach((arr, k) => {
    const sorted = [...arr].sort((a, b) => a - b);
    const mid = Math.floor(sorted.length / 2);
    medianByPlatform.set(k, sorted[mid] ?? 0);
  });

  devices.forEach((d) => {
    const platform = classifyPlatform(d.device_platform);
    const count = d.override_count ?? 0;
    const median = medianByPlatform.get(platform) ?? 0;
    const outlier = count >= 6 || (median > 0 && count >= median * 2 && count >= 4);
    const days = ageInDays(d.last_updated);
    const stale = (days ?? 0) > 30 && count > 0;

    if (!outlier && !stale) return;

    const platformText = platformKindLabel(platform).toLowerCase();
    const summaryParts: string[] = [];
    const detailParts: string[] = [];

    if (outlier) {
      const ratio = median > 0 ? Math.round((count / median) * 10) / 10 : null;
      summaryParts.push(
        ratio != null && ratio >= 1.2
          ? t("web.admin.devices.anomaly.summaryRatio", {
              count,
              count_text: count,
              ratio: formatDecimal(ratio, 1, 0),
              platform: platformText,
            })
          : t("web.admin.devices.anomaly.summaryCount", { count, count_text: count }),
      );
      detailParts.push(
        median > 0
          ? t("web.admin.devices.anomaly.detailMedian", {
              count,
              count_text: count,
              ratio: formatDecimal(ratio ?? 0, 1, 0),
              platform: platformText,
              median: formatDecimal(median, 2, 0),
            })
          : t("web.admin.devices.anomaly.detailTypical", {
              count,
              count_text: count,
              platform: platformText,
            }),
      );
    }

    if (stale) {
      const staleDaysFloor = Math.floor(days ?? 0);
      summaryParts.push(t("web.admin.devices.anomaly.summaryStale", { days: staleDaysFloor }));
      detailParts.push(
        t("web.admin.devices.anomaly.detailStale", {
          days: staleDaysFloor,
          days_text: staleDaysFloor,
        }),
      );
    }

    const [summaryFirst = "", summarySecond] = summaryParts;
    const [detailFirst = "", detailSecond] = detailParts;
    flagged.set(d.device_id, {
      outlier,
      stale,
      overrideCount: count,
      platformMedian: median,
      platform,
      staleDays: stale && days != null ? Math.floor(days) : null,
      summary: summarySecond
        ? t("web.admin.devices.anomaly.summarySeparator", {
            first: summaryFirst,
            second: summarySecond,
          })
        : summaryFirst,
      detail: detailSecond
        ? t("web.admin.devices.anomaly.detailJoin", { first: detailFirst, second: detailSecond })
        : detailFirst,
    });
  });
  return flagged;
}

export function deviceKeyHints(device: AdminDeviceSummary): string {
  // We don't have key info on the summary, so we approximate "HDR-related"
  // and "Subtitle custom" using the override count + platform — good enough
  // as a soft hint for saved-view filtering until we add a key facet to the
  // summary endpoint.
  return [device.device_platform, device.device_name].filter(Boolean).join(" ").toLowerCase();
}

export interface DeviceGroupData {
  key: string;
  label: string;
  href?: string;
  devices: AdminDeviceSummary[];
  meta: { devices: number; profiles: number; overrides: number; lastUpdated?: string };
  anomalyCount: number;
}

export function buildGroups(
  devices: AdminDeviceSummary[],
  groupBy: GroupBy,
  t: Translate,
): DeviceGroupData[] {
  type Entry = { key: string; label: string; href?: string; list: AdminDeviceSummary[] };
  const byKey = new Map<string, Entry>();

  const keyFor = (d: AdminDeviceSummary): { key: string; label: string; href?: string } => {
    if (groupBy === "user") {
      return {
        key: `u:${d.user_id}`,
        label:
          d.username || d.email || t("web.admin.devices.group.userFallback", { id: d.user_id }),
        href: `/admin/users/${d.user_id}`,
      };
    }
    if (groupBy === "platform") {
      const k = classifyPlatform(d.device_platform);
      return { key: `p:${k}`, label: platformKindLabel(k) };
    }
    // activity
    const b = bucketRecency(d.last_updated);
    return { key: `a:${b}`, label: t(ACTIVITY_GROUP_LABELS[b]) };
  };

  devices.forEach((d) => {
    const { key, label, href } = keyFor(d);
    const existing = byKey.get(key);
    if (existing) {
      existing.list.push(d);
    } else {
      byKey.set(key, { key, label, href, list: [d] });
    }
  });

  const all = Array.from(byKey.values()).map<DeviceGroupData>((entry) => {
    const list = entry.list;
    const overrides = list.reduce((s, d) => s + (d.override_count ?? 0), 0);
    const profiles = list.reduce((s, d) => s + (d.profiles?.length ?? 0), 0);
    const lastUpdated = list
      .map((d) => d.last_updated)
      .filter(Boolean)
      .sort()
      .pop();
    return {
      key: entry.key,
      label: entry.label,
      href: entry.href,
      devices: list,
      meta: { devices: list.length, profiles, overrides, lastUpdated },
      anomalyCount: 0, // filled in by caller (it has the anomaly set)
    };
  });

  // Stable, useful ordering per pivot; platform and activity groups sort by
  // their key, so the order doesn't depend on the (translated) labels.
  if (groupBy === "user") {
    all.sort((a, b) => a.label.localeCompare(b.label));
  } else {
    const order = new Map<string, number>(
      groupBy === "platform"
        ? PLATFORM_ORDER.map((k, i) => [`p:${k}`, i])
        : RECENCY_BUCKETS.map((b, i) => [`a:${b}`, i]),
    );
    all.sort((a, b) => (order.get(a.key) ?? 99) - (order.get(b.key) ?? 99));
  }
  return all;
}
