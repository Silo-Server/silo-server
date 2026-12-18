import type { CSSProperties } from "react";

// Position on the poster card where a badge group is anchored: three corners
// and a rail centred on each side edge. The top-right corner belongs to the
// watch-status indicator (CardWatchStatus), so no badge is placed there.
export const OVERLAY_POSITIONS = [
  "top-left",
  "bottom-left",
  "bottom-right",
  "left-edge",
  "right-edge",
] as const;
export type OverlayPosition = (typeof OVERLAY_POSITIONS)[number];

// Logical groupings used by the settings UI to organize controls.
export const OVERLAY_CATEGORIES = ["tech", "ratings", "metadata", "ribbons"] as const;
export type OverlayCategory = (typeof OVERLAY_CATEGORIES)[number];

// Stable identifiers for every overlay the system knows about.
export type OverlayId =
  // tech
  | "resolution"
  | "hdr"
  | "resolution_hdr"
  | "resolution_hdr_audio"
  | "audio"
  | "audio_channels"
  | "video_codec"
  | "container"
  | "aspect_ratio"
  | "release_type"
  | "edition"
  | "multi_audio"
  | "multi_sub"
  // ratings
  | "rating_imdb"
  | "rating_tmdb"
  | "rating_rt"
  | "rating_rt_audience"
  | "content_rating"
  | "advisory_age"
  // metadata
  | "year"
  | "runtime"
  | "original_language"
  | "studio"
  | "network"
  // ribbons (status / awards)
  | "show_status"
  | "request_status"
  | "availability"
  | "imdb_top_250"
  | "rt_certified_fresh";

export type CustomOverlayId = `custom:${string}`;
export type CustomOverlaySource = "items" | "collection" | "rule" | "all";
export type CustomOverlayLabelMode = "static" | "rank" | "field";

export interface CustomOverlayCardEntry {
  id: string;
  value?: string;
  rank?: number;
}

export interface CustomOverlayDefinition {
  id: string;
  slug: string;
  name: string;
  description?: string;
  label?: string;
  source: CustomOverlaySource;
  media_scope?: "movie" | "series";
  label_mode: CustomOverlayLabelMode;
  value_field?: string;
  default_enabled: boolean;
  default_position: OverlayPosition;
  default_accent?: string;
  image?: string;
  value_images?: Record<string, string>;
  sort_order: number;
}

// Sparse per-profile override stored under ui.custom_card_overlays.
// Omitted fields inherit live from the server's CustomOverlayDefinition;
// null clears an inherited accentColor or hides an inherited image, and {}
// clears inherited valueImages.
export interface CustomOverlayItemOverride {
  enabled?: boolean;
  position?: OverlayPosition;
  accentColor?: string | null;
  image?: string | null;
  valueImages?: Record<string, string>;
}

export interface CustomCardOverlayPrefs {
  version: 1;
  order?: CustomOverlayId[];
  items: Record<string, CustomOverlayItemOverride>;
}

// Runtime-only attachment carried onto renderPrefs so every CardOverlays host
// renders server custom overlays without mutating ui.card_overlays storage.
export interface CustomOverlayRuntimeState {
  definitions: readonly CustomOverlayDefinition[];
  overrides: CustomCardOverlayPrefs;
}

// Flat data bag passed to overlay renderers. Each field is optional —
// extractors fill what's available and getValue() returns null when missing.
export interface OverlayData {
  // tech (from OverlaySummary)
  resolution?: string;
  hdr?: string;
  audio?: string;
  audio_channels?: string;
  video_codec?: string;
  container?: string;
  aspect_ratio?: string;
  release_type?: string;
  edition?: string;
  multi_audio?: boolean;
  multi_sub?: boolean;
  // ratings / metadata (from MediaItem)
  rating_imdb?: number | null;
  rating_tmdb?: number | null;
  rating_rt_critic?: number | null;
  rating_rt_audience?: number | null;
  content_rating?: string;
  advisory_age?: number | null;
  year?: number | null;
  runtime?: number | null;
  original_language?: string;
  studio?: string;
  network?: string;
  genre?: string;
  release_date?: string;
  media_type?: string;
  // ribbons
  show_status?: string;
  // Series: complete released seasons / released seasons.
  // Season: episodes in the library / known episodes.
  availability_have?: number | null;
  availability_total?: number | null;
  imdb_top_250?: number | null;
  rt_certified_fresh?: boolean | null;
  // server-defined custom overlays attached to this card
  custom_overlays?: readonly CustomOverlayCardEntry[];
  // request status: only titles outside the library carry these, so library
  // cards never show the badge.
  request_status?: string; // badge label: "Downloading 43%", "Out Dec 18"
  request_status_icon?: OverlayIconId | null;
  request_status_attention?: boolean; // TMDB lost the title; paints amber
  request_download_percent?: number | null; // drives the card's download bar
}

// Per-overlay user configuration. accentColor and showIcon are optional
// overrides; undefined falls back to the def's defaultAccent / preset.
export interface OverlayItemConfig {
  enabled: boolean;
  position: OverlayPosition;
  accentColor?: string; // hex string e.g. "#f5c518"
  showIcon?: boolean; // undefined = use preset default
  // Uploaded image refs (see OverlayImage). image takes the icon's place
  // beside the label; a valueImages entry replaces the whole badge while the
  // badge's value key (OverlayDef.getValueKey) matches.
  image?: string;
  valueImages?: Record<string, string>;
}

export type PresetId = "minimal" | "classic" | "vibrant" | "pill" | "square" | "plate" | "band";

export type OverlayShape = "pill" | "rounded" | "square";
export type OverlayFontWeight = "regular" | "semibold" | "extrabold";

// Overrides layered on the preset. Each absent field keeps the preset's value.
export interface OverlayStyle {
  size?: number; // 0.75–2, scales text, padding and icons
  shape?: OverlayShape;
  background?: string; // #RRGGBBAA
  textColor?: string; // #RRGGBB
  borderColor?: string; // #RRGGBBAA
  borderWidth?: number; // 0–3 at the reference card width
  fontWeight?: OverlayFontWeight;
  uppercase?: boolean;
  shadow?: boolean;
}

// Versioned root document stored under user_settings.card_overlays.
export interface CardOverlayPrefs {
  version: 2;
  preset: PresetId;
  style?: OverlayStyle;
  order: OverlayId[]; // empty = use registry order
  items: Record<OverlayId, OverlayItemConfig>;
  /** Runtime-only custom overlay state; never serialized into ui.card_overlays. */
  custom?: CustomOverlayRuntimeState;
}

// An image an administrator uploaded for badges, as getOverlayConfig lists it.
export interface OverlayImage {
  ref: string;
  name: string;
  url: string;
  width: number;
  height: number;
}

// How a preset paints the accent color when one is set.
export type AccentStrategy = "bg" | "border" | "text" | "dot";

export interface OverlayShadow {
  x: number;
  y: number;
  blur: number;
  spread?: number;
  color: string;
}

export interface OverlayPreset {
  id: PresetId;
  label: string;
  description: string;
  // "stack" stacks each corner's badges; "band" draws each edge's badges as
  // one strip of marks over a scrim.
  layout: "stack" | "band";
  // A rating badge with a source mark draws the mark as an accent-coloured
  // chip ahead of the score instead of one "IMDb 7.8" label.
  sourceChips: boolean;
  fontWeight: number;
  uppercase: boolean;
  badgeClass: string; // Tailwind classes also provide a fixed-size legacy-browser fallback
  badgeStyle: (accentColor: string | undefined) => CSSProperties;
  fontSize: number;
  paddingInline: number;
  paddingBlock: number;
  borderRadius: number | "full";
  borderRadiusVariable?: string;
  borderWidth?: number;
  borderLeftWidth?: number;
  textShadow?: OverlayShadow;
  boxShadow?: OverlayShadow;
  iconSize: number;
  iconGap: number;
  preferIcon: boolean; // true when icon-prefixed renderings are preferred
  gapClass: string; // fixed-size fallback for the gap between stacked badges
  stackGap: number;
  accentStrategy: AccentStrategy;
}

// Registry entry describing one overlay type.
export interface OverlayDef {
  id: OverlayId;
  category: OverlayCategory;
  label: string;
  // The label without a "(combined)" qualifier, for use inside a sentence.
  shortLabel?: string;
  description: string;
  defaultPosition: OverlayPosition;
  defaultEnabled: boolean;
  iconId?: OverlayIconId; // static icon, when applicable
  defaultAccent?: string; // suggested accent color in palette pickers
  iconCapable: boolean; // whether the icon toggle should appear in settings
  availabilityNote?: string; // shown when data source isn't wired up yet
  // Settings manifest revision whose card-overlays schema first accepts this
  // id. Absent means every revision does.
  introducedInManifest?: number;
  // The rating source a rating badge shows, for a rating an administrator can
  // hide. Settings offer the badge only while getRatingsCapability lists it.
  ratingSource?: string;
  getValue: (data: OverlayData) => string | null;
  // A rating's source mark ("IMDb") and its bare score, for presets that draw
  // the mark as a chip. Both are set together.
  sourceMark?: string;
  getScore?: (data: OverlayData) => string | null;
  // The key a valueImages entry matches: the value as the API returns it, so
  // every client matches the same keys. Absent means the badge takes no
  // per-value images (continuous values such as scores and runtimes).
  getValueKey?: (data: OverlayData) => string | null;
  // Value keys the settings UI suggests when assigning per-value images.
  valueKeySuggestions?: readonly string[];
  getIcon?: (data: OverlayData) => OverlayIconId | null; // dynamic icon by data
  // Accent by data, used when the viewer has not picked an accent for the
  // badge; null falls back to defaultAccent.
  getAccent?: (data: OverlayData) => string | null;
}

// Typed icon identifiers — every icon used anywhere must be in this union.
// Lucide-backed icons are mapped in icons.ts; brand marks ("hdr10", "atmos"
// etc.) are inline SVG components defined in icons.tsx.
export type OverlayIconId =
  // generic (Lucide)
  | "star"
  | "clock"
  | "tv"
  | "film"
  | "award"
  | "ribbon"
  | "subtitles"
  | "languages"
  | "building"
  | "shield"
  | "layout"
  | "monitor"
  | "volume"
  | "calendar"
  | "globe"
  | "users"
  | "download"
  | "hourglass"
  | "alert"
  | "check"
  // brand marks (inline SVG)
  | "hdr10"
  | "hdr"
  | "dolby-vision"
  | "atmos"
  | "av1";

// Wordmark icons render their text as the mark itself (defined in icons.tsx).
// When a badge's label says the same thing, the renderer suppresses the label
// so the badge doesn't read "HDR10 HDR10".
export const WORDMARK_TEXT: Partial<Record<OverlayIconId, string>> = {
  hdr: "HDR",
  hdr10: "HDR10",
  atmos: "ATMOS",
  av1: "AV1",
};
