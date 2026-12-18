import { formatOutOfTen, formatPercent } from "@/components/ratings/ratings";
import { t } from "@/i18n";
import { formatRuntimeMinutes } from "@/lib/mediaFormat";

import {
  isHexColor,
  isOverlayImageRef,
  isOverlayPosition,
  parseJsonObject,
  parseValueImages,
} from "./schema";
import type {
  CustomCardOverlayPrefs,
  CustomOverlayDefinition,
  CustomOverlayId,
  CustomOverlayItemOverride,
  CustomOverlayRuntimeState,
  OverlayData,
  OverlayDef,
  OverlayItemConfig,
  OverlayPosition,
} from "./types";

const CUSTOM_OVERLAY_ID_PATTERN = /^custom:[a-z0-9][a-z0-9-]{0,47}$/;
const MAX_CUSTOM_ITEMS = 64;

function isCustomOverlayId(v: unknown): v is CustomOverlayId {
  return typeof v === "string" && CUSTOM_OVERLAY_ID_PATTERN.test(v);
}

function parseItemOverride(raw: unknown): CustomOverlayItemOverride | null {
  if (!raw || typeof raw !== "object" || Array.isArray(raw)) return null;
  const obj = raw as Record<string, unknown>;
  const out: CustomOverlayItemOverride = {};
  if (typeof obj.enabled === "boolean") out.enabled = obj.enabled;
  if (isOverlayPosition(obj.position)) out.position = obj.position;
  if (obj.accentColor === null || isHexColor(obj.accentColor)) out.accentColor = obj.accentColor;
  if (obj.image === null || isOverlayImageRef(obj.image)) out.image = obj.image;
  const vi = parseValueImages(obj.valueImages, { preserveEmpty: true });
  if (vi !== undefined) out.valueImages = vi;
  return Object.keys(out).length > 0 ? out : null;
}

export function parseCustomOverlayPrefs(raw: unknown): CustomCardOverlayPrefs {
  const obj = parseJsonObject(raw);
  if (!obj) return { version: 1, items: {} };
  const items: Record<string, CustomOverlayItemOverride> = {};
  if (obj.items && typeof obj.items === "object" && !Array.isArray(obj.items)) {
    for (const [id, entry] of Object.entries(obj.items as Record<string, unknown>)) {
      if (!isCustomOverlayId(id)) continue;
      if (Object.keys(items).length >= MAX_CUSTOM_ITEMS) break;
      const clean = parseItemOverride(entry);
      if (clean) items[id] = clean;
    }
  }
  const out: CustomCardOverlayPrefs = { version: 1, items };
  if (Array.isArray(obj.order)) {
    const order = (obj.order as unknown[]).filter(isCustomOverlayId).slice(0, MAX_CUSTOM_ITEMS);
    if (order.length > 0) out.order = order;
  }
  return out;
}

/** Drop overrides for custom overlays deleted on the server so stale IDs never
 *  accumulate toward the 64-entry schema cap. */
export function pruneCustomOverlayPrefs(
  prefs: CustomCardOverlayPrefs,
  liveIds: ReadonlySet<string>,
): CustomCardOverlayPrefs {
  const items = Object.fromEntries(Object.entries(prefs.items).filter(([id]) => liveIds.has(id)));
  const order = prefs.order?.filter((id) => liveIds.has(id));
  return { version: 1, items, ...(order && order.length > 0 ? { order } : {}) };
}

/** Merge a sparse profile override on top of a server-defined custom overlay. */
export function resolveCustomOverlayConfig(
  def: CustomOverlayDefinition,
  override: CustomOverlayItemOverride | undefined,
): OverlayItemConfig {
  const accentColor =
    override && "accentColor" in override
      ? (override.accentColor ?? undefined)
      : def.default_accent;
  const config: OverlayItemConfig = {
    enabled: override?.enabled ?? def.default_enabled,
    position: override?.position ?? def.default_position,
    accentColor,
    showIcon: false,
  };
  const image = override && "image" in override ? (override.image ?? undefined) : def.image;
  if (image) config.image = image;
  const valueImages =
    override && override.valueImages !== undefined ? override.valueImages : def.value_images;
  if (valueImages && Object.keys(valueImages).length > 0) {
    config.valueImages = valueImages;
  }
  return config;
}

function filterImageMap(
  m: Record<string, string> | undefined,
  listed: ReadonlySet<string>,
  preserveEmpty: boolean,
): Record<string, string> | undefined {
  if (m === undefined) return undefined;
  const entries = Object.entries(m);
  if (preserveEmpty && entries.length === 0) return m;
  const kept = entries.filter(([, ref]) => listed.has(ref));
  if (kept.length === entries.length) return m;
  if (kept.length > 0) return Object.fromEntries(kept);
  return preserveEmpty ? {} : undefined;
}

/** Drop unlisted image refs from runtime custom overlay definitions and overrides,
 *  preserving referential identity when nothing changes. */
export function withoutUnlistedCustomImages(
  state: CustomOverlayRuntimeState,
  listed: ReadonlySet<string>,
): CustomOverlayRuntimeState {
  let defsChanged = false;
  const definitions = state.definitions.map((def) => {
    const image = def.image && listed.has(def.image) ? def.image : undefined;
    const value_images = filterImageMap(def.value_images, listed, false);
    if (image === def.image && value_images === def.value_images) return def;
    defsChanged = true;
    return { ...def, image, value_images };
  });

  let itemsChanged = false;
  const items: Record<string, CustomOverlayItemOverride> = {};
  for (const [id, ov] of Object.entries(state.overrides.items)) {
    const dropImage = typeof ov.image === "string" && !listed.has(ov.image);
    const cleanedVI = filterImageMap(ov.valueImages, listed, true);
    if (!dropImage && cleanedVI === ov.valueImages) {
      items[id] = ov;
      continue;
    }
    itemsChanged = true;
    const next: CustomOverlayItemOverride = { ...ov };
    if (dropImage) delete next.image;
    if (cleanedVI !== undefined) next.valueImages = cleanedVI;
    else delete next.valueImages;
    items[id] = next;
  }

  if (!defsChanged && !itemsChanged) return state;
  return {
    definitions: defsChanged ? definitions : state.definitions,
    overrides: itemsChanged ? { ...state.overrides, items } : state.overrides,
  };
}

const DIRECT_STRING_FIELDS: Readonly<Record<string, keyof OverlayData>> = {
  genre: "genre",
  studio: "studio",
  network: "network",
  content_rating: "content_rating",
  show_status: "show_status",
  release_date: "release_date",
  resolution: "resolution",
  hdr: "hdr",
  audio: "audio",
  audio_channels: "audio_channels",
  video_codec: "video_codec",
  container: "container",
  aspect_ratio: "aspect_ratio",
  release_type: "release_type",
  edition: "edition",
};

export function extractCustomFieldValue(
  field: string | undefined,
  data: OverlayData,
): { label: string; key: string } | null {
  if (!field) return null;
  const directKey = DIRECT_STRING_FIELDS[field];
  if (directKey) {
    const raw = data[directKey];
    return typeof raw === "string" && raw ? { label: raw, key: raw } : null;
  }
  switch (field) {
    case "original_language":
      return data.original_language
        ? { label: data.original_language.toUpperCase(), key: data.original_language.toLowerCase() }
        : null;
    case "advisory_age":
      return data.advisory_age != null && data.advisory_age > 0
        ? { label: `${data.advisory_age}+`, key: String(data.advisory_age) }
        : null;
    case "year":
      return data.year != null && data.year > 0
        ? { label: String(data.year), key: String(data.year) }
        : null;
    case "runtime": {
      if (data.runtime == null || data.runtime <= 0) return null;
      const label = formatRuntimeMinutes(data.runtime);
      return label ? { label, key: String(data.runtime) } : null;
    }
    case "type": {
      if (!data.media_type) return null;
      const label =
        data.media_type === "movie"
          ? t("web.common.activity.subtitle.movie")
          : data.media_type === "series"
            ? t("web.common.activity.subtitle.series")
            : data.media_type;
      return { label, key: data.media_type };
    }
    case "rating_imdb":
    case "rating_tmdb": {
      const score = field === "rating_imdb" ? data.rating_imdb : data.rating_tmdb;
      if (score == null || score <= 0) return null;
      return { label: formatOutOfTen(score), key: score.toFixed(1) };
    }
    case "rating_rt_critic":
    case "rating_rt_audience": {
      const score = field === "rating_rt_critic" ? data.rating_rt_critic : data.rating_rt_audience;
      if (score == null || score <= 0) return null;
      return { label: formatPercent(score), key: String(Math.round(score)) };
    }
    default:
      return null;
  }
}

export interface RenderableOverlay {
  def: Omit<OverlayDef, "id"> & { id: string };
  config: OverlayItemConfig;
  isImageOnly?: (data: OverlayData) => boolean;
}

/**
 * Resolve enabled custom overlays for `position` into renderable descriptors
 * that CardOverlays renders through the same badge pipeline as built-ins.
 */
export function orderedCustomOverlaysForPosition(
  custom: CustomOverlayRuntimeState | undefined,
  position: OverlayPosition,
): RenderableOverlay[] {
  if (!custom || custom.definitions.length === 0) return [];
  const orderIndex = new Map<string, number>(
    (custom.overrides.order ?? []).map((id, idx) => [id, idx]),
  );
  const sorted = [...custom.definitions].sort((a, b) => {
    const ia = orderIndex.get(a.id);
    const ib = orderIndex.get(b.id);
    return ia !== undefined || ib !== undefined
      ? (ia ?? 999) - (ib ?? 999)
      : a.sort_order - b.sort_order;
  });

  const out: RenderableOverlay[] = [];
  for (const def of sorted) {
    const override = custom.overrides.items[def.id];
    const config = resolveCustomOverlayConfig(def, override);
    if (!config.enabled || config.position !== position) continue;
    out.push(buildCustomRenderable(def, config, override?.accentColor === null));
  }
  return out;
}

function buildCustomRenderable(
  def: CustomOverlayDefinition,
  config: OverlayItemConfig,
  accentCleared: boolean,
): RenderableOverlay {
  const resolveMatch = (
    data: OverlayData,
  ): { label: string | null; key: string | null; imageOnly: boolean } | null => {
    let entryValue: string | undefined;
    let entryRank: number | undefined;

    if (def.source === "all") {
      // Client-side "all" overlays apply only to eligible movie/series title cards.
      if (data.media_type !== "movie" && data.media_type !== "series") return null;
      if (def.media_scope && data.media_type !== def.media_scope) return null;
    } else {
      const entry = data.custom_overlays?.find((e) => e.id === def.id);
      if (!entry) return null;
      entryValue = entry.value;
      entryRank = entry.rank;
    }

    if (def.label_mode === "field") {
      const field = extractCustomFieldValue(def.value_field, data);
      if (field) return { label: field.label, key: field.key, imageOnly: false };
      if (def.source === "all") return null;
    }

    const key =
      entryValue ||
      (def.label_mode === "rank" && entryRank != null && entryRank > 0
        ? String(entryRank)
        : def.label || "match");
    const hasValueImage = Boolean(config.valueImages?.[key]);
    const hasVisual = Boolean(config.image) || hasValueImage;

    let label: string | null;
    if (entryValue) {
      label = entryValue;
    } else if (def.label_mode === "rank" && entryRank != null && entryRank > 0) {
      label = def.label ? `${def.label} #${entryRank}` : `#${entryRank}`;
    } else {
      label = def.label || (hasVisual ? def.name : null);
    }

    const imageOnly =
      def.label_mode === "static" &&
      Boolean(config.image) &&
      !def.label &&
      !entryValue &&
      !hasValueImage;
    return { label, key, imageOnly };
  };

  return {
    config,
    isImageOnly: (data) => resolveMatch(data)?.imageOnly ?? false,
    def: {
      id: def.id,
      category: "ribbons",
      label: def.name,
      description: def.description ?? "",
      defaultPosition: def.default_position,
      defaultEnabled: def.default_enabled,
      defaultAccent: accentCleared ? undefined : def.default_accent,
      iconCapable: false,
      getValue: (data) => resolveMatch(data)?.label ?? null,
      getValueKey: (data) => resolveMatch(data)?.key ?? null,
    },
  };
}
