export type SubtitleDynamicRange = "sdr" | "hdr" | "dolbyVision";

export interface SubtitleBrightness {
  sdr: number;
  hdr: number;
  dolbyVision: number;
}

export const DEFAULT_SUBTITLE_BRIGHTNESS: SubtitleBrightness = {
  sdr: 100,
  hdr: 100,
  dolbyVision: 100,
};

function parseRange(value: unknown, fallback: number): number {
  return typeof value === "number" && Number.isInteger(value) && value >= 10 && value <= 100
    ? value
    : fallback;
}

export function parseSubtitleBrightness(value: unknown): SubtitleBrightness {
  if (typeof value === "string") {
    try {
      value = JSON.parse(value);
    } catch {
      return DEFAULT_SUBTITLE_BRIGHTNESS;
    }
  }
  if (!value || typeof value !== "object") return DEFAULT_SUBTITLE_BRIGHTNESS;
  const { sdr, hdr, dolbyVision } = value as Partial<Record<SubtitleDynamicRange, unknown>>;
  return {
    sdr: parseRange(sdr, DEFAULT_SUBTITLE_BRIGHTNESS.sdr),
    hdr: parseRange(hdr, DEFAULT_SUBTITLE_BRIGHTNESS.hdr),
    dolbyVision: parseRange(dolbyVision, DEFAULT_SUBTITLE_BRIGHTNESS.dolbyVision),
  };
}

export function brightnessForRange(
  settings: SubtitleBrightness,
  range: SubtitleDynamicRange,
): number {
  return settings[range];
}

export function subtitleBrightnessFilter(brightness: number): string | undefined {
  if (brightness >= 100) return undefined;
  return `brightness(${Math.max(10, Math.min(100, brightness)) / 100})`;
}
