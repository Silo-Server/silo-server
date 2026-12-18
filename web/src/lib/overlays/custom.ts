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
    const entry = data.custom_overlays?.find((e) => e.id === def.id);
    if (!entry) return null;
    const entryValue = entry.value;
    const rank =
      def.label_mode === "rank" && entry.rank != null && entry.rank > 0 ? entry.rank : null;

    const key = entryValue || (rank !== null ? String(rank) : def.label || "match");
    const hasValueImage = Boolean(config.valueImages?.[key]);
    const hasVisual = Boolean(config.image) || hasValueImage;

    let label: string | null;
    if (entryValue) {
      label = entryValue;
    } else if (rank !== null) {
      label = def.label ? `${def.label} #${rank}` : `#${rank}`;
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
