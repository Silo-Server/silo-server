// Canonical media-spec formatting helpers shared by item detail views, the
// player stats overlay, poster overlays, and admin views. Display policy
// differences between surfaces (empty-string vs "—" fallback, GB vs GiB
// labels) are expressed via parameters here instead of per-surface copies.

import { t, type MessageKey } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import { formatDecimal } from "@/lib/numberFormat";

export const CODEC_LABELS: Record<string, string> = {
  aac: "AAC",
  ac3: "AC3",
  av1: "AV1",
  dts: "DTS",
  dtshd: "DTS-HD",
  eac3: "EAC3",
  flac: "FLAC",
  h264: "H.264",
  hevc: "HEVC",
  mp3: "MP3",
  opus: "Opus",
  truehd: "TrueHD",
};

/** Exact-match codec display label; unknown codecs are uppercased. */
export function formatCodecLabel(codec?: string, fallback = "—"): string {
  const normalized = codec?.trim();
  if (!normalized) {
    return fallback;
  }
  return CODEC_LABELS[normalized.toLowerCase()] ?? normalized.toUpperCase();
}

const ATMOS_WORD = /\batmos\b/i;

// Codec families that cannot carry Atmos. A compatibility track of one of
// them is often titled after its source ("AC3 5.1 (from TrueHD Atmos)"), so
// its titles are not evidence. E-AC-3 contains "ac-3" and is checked first.
const NON_ATMOS_CODECS = [
  "aac",
  "ac3",
  "ac-3",
  "dts",
  "flac",
  "mp3",
  "opus",
  "vorbis",
  "pcm",
  "alac",
];

function codecCanCarryAtmos(lowerCodec: string): boolean {
  if (
    lowerCodec.includes("truehd") ||
    lowerCodec.includes("eac3") ||
    lowerCodec.includes("e-ac-3")
  ) {
    return true;
  }
  return !NON_ATMOS_CODECS.some((family) => lowerCodec.includes(family));
}

/** Whether text names Atmos as a word ("Atmospheric" does not). */
export function mentionsAtmos(text?: string): boolean {
  return Boolean(text && ATMOS_WORD.test(text));
}

function namesAtmos(lowerCodec: string, atmosEvidence?: string): boolean {
  if (lowerCodec.includes("atmos")) return true;
  return mentionsAtmos(atmosEvidence) && codecCanCarryAtmos(lowerCodec);
}

/**
 * Fuzzy audio-family label for quality badges. The stored codec of an Atmos
 * track is plain "eac3" or "truehd", so atmosEvidence carries any other text
 * that can name Atmos, such as the track's FFprobe profile ("Dolby Digital
 * Plus + Dolby Atmos"). It counts only for a codec that can carry Atmos or
 * an unknown one. audioTrackLabel builds it from a track.
 */
export function mapAudioLabel(codec: string, atmosEvidence?: string): string {
  const lower = codec.toLowerCase();
  if (namesAtmos(lower, atmosEvidence)) {
    if (lower.includes("truehd")) return "TrueHD Atmos";
    if (lower.includes("eac3") || lower.includes("e-ac-3")) return "DD+ Atmos";
    return "Atmos";
  }
  if (lower.includes("truehd")) return "TrueHD";
  if (lower.includes("dts-hd") || lower.includes("dts:x")) return "DTS-HD";
  if (lower.includes("dts")) return "DTS";
  if (lower.includes("eac3") || lower.includes("e-ac-3")) return "EAC3";
  if (lower.includes("aac")) return "AAC";
  if (lower.includes("flac")) return "FLAC";
  return codec.toUpperCase();
}

/** The audio track fields used for format labels. */
export interface AudioTrackFormat {
  codec?: string;
  profile?: string;
  title?: string;
  embedded_title?: string;
}

/**
 * Text beyond the codec that can name Atmos: the FFprobe profile, and the
 * track titles, which some releases tag "Atmos" when the profile is empty.
 */
function audioTrackAtmosEvidence(track: AudioTrackFormat): string {
  return [track.profile, track.title, track.embedded_title].filter(Boolean).join(" ");
}

/** Whether a track's codec, profile, or titles name Atmos, as audioTrackLabel reads them. */
export function audioTrackHasAtmos(track: AudioTrackFormat): boolean {
  const codec = track.codec?.toLowerCase();
  return codec ? namesAtmos(codec, audioTrackAtmosEvidence(track)) : false;
}

// A DTS core track can retain a DTS:X title after conversion. Match only
// FFprobe's profiles, as the server does in overlays.audioTrackLabel.
export function audioTrackHasDTSX(track: AudioTrackFormat): boolean {
  return (
    track.codec?.trim().toLowerCase() === "dts" &&
    /^DTS-HD (?:MA|HRA) \+ DTS:X(?: IMAX)?$/i.test(track.profile?.trim() ?? "")
  );
}

// DTS:X as release titles spell it: "DTS:X", "DTS-X", "DTSX" or "DTS: X".
const DTSX_NAME = /\bdts(?:[:-] ?)?x\b/i;

/** Whether a title names DTS:X. */
export function mentionsDTSX(text?: string): boolean {
  return Boolean(text && DTSX_NAME.test(text));
}

/** Audio-family label for one track ("DD+ Atmos", "TrueHD", …), or "" without a codec. */
export function audioTrackLabel(track: AudioTrackFormat): string {
  if (audioTrackHasDTSX(track)) return "DTS:X";
  return track.codec ? mapAudioLabel(track.codec, audioTrackAtmosEvidence(track)) : "";
}

// Words that only restate an audio format: codec short names, the long names
// FFprobe reports ("ATSC A/52B (AC-3, E-AC-3)", "AAC (Advanced Audio
// Coding)"), and layouts. The scanner stores FFprobe's long name as a track's
// title when the stream has no title tag (#4568).
const FORMAT_WORDS = new Set([
  ..."atsc a/52 a/52a a/52b dca dts dts-hd ma coherent acoustics truehd atmos".split(" "),
  ..."ac3 ac-3 eac3 e-ac3 eac-3 e-ac-3 aac advanced audio coding codec interactive".split(" "),
  ..."flac free lossless alac apple opus vorbis mp2 mp3 mpeg layer pcm signed unsigned".split(" "),
  ..."floating point little-endian big-endian dolby digital plus surround stereo mono".split(" "),
  ..."1.0 2.0 2.1 5.0 5.1 7.0 7.1".split(" "),
]);
// Numbers a format name can carry ("MPEG audio layer 3", "PCM signed 16-bit"),
// which name a format only next to a format word.
const FORMAT_NUMBER = /^\d{1,3}(?:-bit)?$/;
const TITLE_SEPARATORS = /[\s()·,]+/;

/**
 * Whether a track title only names its audio format, as a title FFprobe's
 * codec name filled in does. A display shows the language instead. A title of
 * numbers alone ("1", "2") is a real title. Each word is looked up on its own,
 * so the check is linear in the title's length.
 */
export function titleOnlyNamesAudioFormat(title?: string, displayedCodec?: string): boolean {
  let namesFormat = false;
  // Keep a title's DTS:X hint unless the same track already shows the badge.
  const text = displayedCodec === "DTS:X" ? title?.replace(DTSX_NAME, "DTS") : title;
  for (const word of (text ?? "").toLowerCase().split(TITLE_SEPARATORS)) {
    if (word === "") {
      continue;
    }
    if (FORMAT_WORDS.has(word)) {
      namesFormat = true;
    } else if (!FORMAT_NUMBER.test(word)) {
      return false;
    }
  }
  return namesFormat;
}

interface FormatFileSizeOptions {
  fallback?: string;
  /** Use IEC unit labels (GiB/MiB/KiB) instead of GB/MB/KB. Math is 1024-based either way. */
  iecUnits?: boolean;
  /** Drop a zero decimal, as a limit is said: "64 MB", not "64.0 MB". */
  trimZeroDecimal?: boolean;
}

const SIZE_UNIT_KEYS: Record<"si" | "iec", [MessageKey, MessageKey, MessageKey]> = {
  si: ["web.common.format.size.gb", "web.common.format.size.mb", "web.common.format.size.kb"],
  iec: ["web.common.format.size.gib", "web.common.format.size.mib", "web.common.format.size.kib"],
};

export function formatFileSize(bytes?: number, options: FormatFileSizeOptions = {}): string {
  const { fallback = "", iecUnits = false, trimZeroDecimal = false } = options;
  if (!isPositive(bytes)) return fallback;
  const [giga, mega, kilo] = SIZE_UNIT_KEYS[iecUnits ? "iec" : "si"];
  const size = (value: number) => formatDecimal(value, 1, trimZeroDecimal ? 0 : 1);
  if (bytes >= 1024 ** 3) return t(giga, { size: size(bytes / 1024 ** 3) });
  if (bytes >= 1024 ** 2) return t(mega, { size: size(bytes / 1024 ** 2) });
  if (bytes >= 1024) return t(kilo, { size: size(bytes / 1024) });
  return t("web.common.format.size.bytes", { size: bytes });
}

export function formatBitrate(kbps?: number, fallback = ""): string {
  if (!isPositive(kbps)) return fallback;
  return t("web.common.format.bitrate.kbps", {
    rate: Math.round(kbps).toLocaleString(formatLocale()),
  });
}

export function formatMbpsFromKbps(kbps?: number, fallback = "—"): string {
  if (!isPositive(kbps)) return fallback;
  return t("web.common.format.bitrate.mbps", { rate: formatDecimal(kbps / 1000, 1) });
}

export function formatSampleRate(sampleRate?: number, fallback = ""): string {
  if (!isPositive(sampleRate)) return fallback;
  return t("web.common.format.sampleRate", { rate: sampleRate.toLocaleString(formatLocale()) });
}

export function formatChannels(channels?: number): string {
  if (!channels || channels <= 0) return "";
  if (channels === 8) return "7.1";
  if (channels === 6) return "5.1";
  if (channels === 2) return t("web.common.format.channels.stereo");
  return t("web.common.format.channels.count", { count: channels, count_text: channels });
}

/** Ensures a raw Dolby Vision label ("Profile 8.1") carries the "Dolby Vision" prefix. */
export function dolbyVisionLabel(raw: string): string {
  return raw.toLowerCase().startsWith("dolby vision") ? raw : `Dolby Vision ${raw}`;
}

// Kometa-style pretty resolution label: "2160p" → "4K", others keep their
// lowercase-p form ("1080p", "720p"). Unknown values are uppercased so they
// at least look intentional.
export function prettyResolution(value: string | undefined): string | null {
  if (!value) return null;
  const v = value.toLowerCase().trim();
  if (v === "") return null;
  if (v === "2160p" || v === "4k" || v === "uhd") return "4K";
  if (v === "4320p" || v === "8k") return "8K";
  if (/^\d+p$/.test(v)) return v;
  return value.toUpperCase();
}

// Compact HDR suffix used for combined Resolution+HDR badges. Any Dolby
// Vision variant collapses to "DV", HDR10+ hybrids included, so the badge
// stays short next to one in the opposite corner. HDR10+ keeps its name;
// any other HDR variant collapses to "HDR".
export function compactHdrSuffix(value: string | undefined): string | null {
  if (!value) return null;
  if (value.includes("DV")) return "DV";
  if (value.includes("HDR10+")) return "HDR10+";
  return "HDR";
}

function isPositive(value?: number): value is number {
  return Number.isFinite(value) && value != null && value > 0;
}

/** Hero runtime badge label ("2h 43m", "43m"); "" for zero/unknown. */
export function formatRuntimeMinutes(minutes: number): string {
  if (minutes <= 0) return "";
  const h = Math.floor(minutes / 60);
  const m = minutes % 60;
  return h > 0
    ? t("web.common.format.runtime.hoursMinutes", { hours: h, minutes: m })
    : t("web.common.format.runtime.minutes", { count: m, count_text: m });
}

/**
 * A playback's subtitle as the admin views show it, such as "EN · SubRip ·
 * VTT": language, source format, and the format the client receives.
 */
export function formatSessionSubtitle(subtitle: {
  language?: string | null;
  codec?: string | null;
  format?: string | null;
}): string {
  return [
    subtitle.language?.toUpperCase(),
    subtitle.codec ? formatCodecLabel(subtitle.codec) : null,
    subtitle.format ? subtitle.format.toUpperCase() : null,
  ]
    .filter(Boolean)
    .join(" · ");
}
