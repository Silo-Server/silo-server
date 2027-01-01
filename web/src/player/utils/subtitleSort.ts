import type { PlayerSubtitleInfo, PlayerSubtitleTrackSignature, SubtitleMode } from "../types";
import {
  canonicalLanguageTag,
  isOriginalLanguagePreference,
  normalizeLanguageCode,
} from "@/lib/languageTags";
import { isBitmapCodec, isDeliverableSubtitleCodec, subtitleNeedsBurnIn } from "./subtitleCodecs";

const SOURCE_PRIORITY: Record<string, number> = {
  embedded: 0,
  external: 1,
  downloaded: 2,
};

function sourcePriority(track: PlayerSubtitleInfo): number {
  return SOURCE_PRIORITY[track.source ?? "embedded"] ?? 0;
}

/**
 * Auto-select priority within the same language rank: lower is better. Each
 * tier only breaks ties in the one before it:
 * 1. a track the player renders itself beats one that forces a burn-in;
 * 2. full dialogue beats forced, and plain beats SDH, so a file's own forced
 *    or SDH track never displaces the full track the viewer asked for;
 * 3. text beats an image track the player draws (PGS), which ignores the
 *    subtitle appearance settings;
 * 4. embedded beats external beats downloaded.
 * A burn-in track still wins when it's the only match for the language.
 */
function trackPriority(track: PlayerSubtitleInfo): number {
  // Source (0-2) stays below 4, so each flag weight outranks every lower
  // tier combined.
  return (
    (subtitleNeedsBurnIn(track) ? 32 : 0) +
    (track.forced ? 16 : 0) +
    (track.hearing_impaired ? 8 : 0) +
    (isBitmapCodec(track.codec) ? 4 : 0) +
    sourcePriority(track)
  );
}

function normalize(value: string | undefined | null): string {
  return (value ?? "").trim().toLowerCase();
}

// A track tagged und (undetermined) has no known language.
const UNDETERMINED_LANGUAGE = "und";

function normalizeConcreteLanguage(value: string | undefined | null): string | null {
  const normalized = normalize(value);
  if (
    !normalized ||
    normalized === UNDETERMINED_LANGUAGE ||
    isOriginalLanguagePreference(normalized)
  ) {
    return null;
  }
  return normalized;
}

export function sameLanguageCode(
  a: string | undefined | null,
  b: string | undefined | null,
): boolean {
  const left = normalizeLanguageCode(normalizeConcreteLanguage(a));
  const right = normalizeLanguageCode(normalizeConcreteLanguage(b));
  return left !== "" && left === right;
}

function languageMatchRank(candidate: string | undefined | null, preferred: string): number {
  const candidateTag = canonicalLanguageTag(candidate ?? "");
  const preferredTag = canonicalLanguageTag(preferred);
  if (!candidateTag || !preferredTag) return -1;
  if (candidateTag === preferredTag) return 0;
  if (normalizeLanguageCode(candidateTag) !== normalizeLanguageCode(preferredTag)) return -1;
  return candidateTag.includes("-") ? 2 : 1;
}

/**
 * The language the item page and watch route give a subtitle track that has
 * none. It is not a language tag: playback inventory and other clients leave
 * such a track's language empty, and a saved signature may use either.
 */
export const UNTAGGED_SUBTITLE_LANGUAGE = "unknown";

function signatureLanguage(value: string | undefined | null): string {
  const normalized = normalize(value);
  return normalized === UNTAGGED_SUBTITLE_LANGUAGE ? "" : normalized;
}

function subtitleTrackMatchesSignature(
  track: PlayerSubtitleInfo,
  signature: PlayerSubtitleTrackSignature | null,
): boolean {
  if (!signature) return false;
  return (
    normalize(track.source) === normalize(signature.source) &&
    signatureLanguage(track.language) === signatureLanguage(signature.language) &&
    normalize(track.codec) === normalize(signature.codec) &&
    (normalize(signature.label) === "" || normalize(track.label) === normalize(signature.label)) &&
    Boolean(track.forced) === Boolean(signature.forced) &&
    Boolean(track.hearing_impaired) === Boolean(signature.hearing_impaired)
  );
}

function findExactSubtitleSignatureMatch(
  tracks: PlayerSubtitleInfo[],
  signature: PlayerSubtitleTrackSignature | null,
  currentTrackIndex: number | null | undefined,
): number | null {
  if (!signature) return null;
  // An empty label still works as a wildcard when another episode only
  // has named tracks. Prefer an unnamed track if this file has one.
  let first: number | null = null;
  let unnamed: number | null = null;
  for (const track of tracks) {
    if (!subtitleTrackMatchesSignature(track, signature)) continue;
    if (track.index === currentTrackIndex) return track.index;
    first ??= track.index;
    if (!normalize(track.label)) unnamed ??= track.index;
  }
  return unnamed ?? first;
}

function scoreSignatureFallback(
  track: PlayerSubtitleInfo,
  signature: PlayerSubtitleTrackSignature | null,
): number {
  if (!signature) return 0;
  let score = 0;
  if (normalize(track.source) === normalize(signature.source)) score += 4;
  if (Boolean(track.forced) === Boolean(signature.forced)) score += 2;
  if (Boolean(track.hearing_impaired) === Boolean(signature.hearing_impaired)) score += 2;
  if (normalize(track.codec) === normalize(signature.codec)) score += 1;
  if (normalize(track.label) === normalize(signature.label)) score += 1;
  return score;
}

/** Sort subtitle tracks: embedded first, then external, then downloaded. */
export function sortSubtitlesBySource(tracks: PlayerSubtitleInfo[]): PlayerSubtitleInfo[] {
  return [...tracks].sort((a, b) => sourcePriority(a) - sourcePriority(b));
}

/**
 * Find the best subtitle track index for a given language: exact tag, then
 * bare language, then another variant of the same language. Within a language
 * rank, order candidates by trackPriority.
 * Returns the track's backend index (track.index) or -1 if no match.
 */
export function findPreferredSubtitleIndex(tracks: PlayerSubtitleInfo[], language: string): number {
  let bestIdx = -1;
  let bestLanguageRank = 3;
  let bestPriority = Infinity;

  for (const track of tracks) {
    if (!track) continue;
    const languageRank = languageMatchRank(track.language, language);
    if (languageRank < 0) continue;
    const priority = trackPriority(track);
    if (
      languageRank < bestLanguageRank ||
      (languageRank === bestLanguageRank && priority < bestPriority)
    ) {
      bestLanguageRank = languageRank;
      bestPriority = priority;
      bestIdx = track.index;
    }
  }

  return bestIdx;
}

function findPreferredSubtitleIndexWithSignature(
  tracks: PlayerSubtitleInfo[],
  language: string,
  signature: PlayerSubtitleTrackSignature | null,
): number {
  let bestTrack: PlayerSubtitleInfo | null = null;
  let bestScore = -1;
  let bestLanguageRank = 3;
  let bestPriority = Infinity;

  for (const track of tracks) {
    if (!track) continue;
    const languageRank = languageMatchRank(track.language, language);
    if (languageRank < 0) continue;
    const priority = trackPriority(track);
    const score = scoreSignatureFallback(track, signature);
    if (
      bestTrack === null ||
      languageRank < bestLanguageRank ||
      (languageRank === bestLanguageRank &&
        (score > bestScore || (score === bestScore && priority < bestPriority)))
    ) {
      bestTrack = track;
      bestScore = score;
      bestLanguageRank = languageRank;
      bestPriority = priority;
    }
  }

  return bestTrack?.index ?? -1;
}

export interface SubtitleAutoSelectOptions {
  mode: SubtitleMode;
  tracks: PlayerSubtitleInfo[];
  /** Effective subtitle language: null when never set, "" when None was picked. */
  preferredLanguage: string | null;
  /**
   * Effective fallback subtitle language, used when no playable track is in the
   * preferred language, or only forced ones. null, "" and und mean none.
   */
  fallbackLanguage?: string | null;
  preferredTrackSignature?: PlayerSubtitleTrackSignature | null;
  /** The track already chosen; it wins when several match the signature. */
  currentTrackIndex?: number | null;
  /** Language of the audio track that plays; null or und when unknown. */
  audioLanguage: string | null;
  showForcedSubtitles: boolean;
}

function findForcedSubtitleIndex(
  tracks: PlayerSubtitleInfo[],
  language: string | null | undefined,
): number | null {
  if (!language) return null;
  const match = findPreferredSubtitleIndex(
    tracks.filter((track) => track.forced),
    language,
  );
  return match >= 0 ? match : null;
}

/**
 * Determines which subtitle track to auto-select on playback start.
 * Returns the track's backend index, or null if no track should be selected.
 *
 * Auto compares the audio that plays with the subtitle language, as the
 * Android and Apple players and the server's Jellyfin mapping do: audio
 * already in the subtitle language needs no full subtitles (only its forced
 * track, when forced subtitles are on); any other audio gets the subtitle
 * language's best full track. With no subtitle language set, neither Auto nor
 * Always shows full subtitles, only that forced track. Unknown audio never
 * counts as a match.
 *
 * A fallback language is tried when the preferred language has no playable
 * track. In Auto, audio already in the fallback language needs no full
 * subtitles either; Always ignores the audio. When the preferred language has
 * only forced tracks, a full fallback track replaces them, and without one the
 * forced track stays.
 */
export function resolveSubtitleAutoSelect(options: SubtitleAutoSelectOptions): number | null {
  const {
    mode,
    tracks,
    preferredLanguage,
    preferredTrackSignature,
    currentTrackIndex,
    showForcedSubtitles,
  } = options;
  const signature = preferredTrackSignature ?? null;

  const playable = tracks.filter((track) => track && isDeliverableSubtitleCodec(track.codec));
  if (playable.length === 0) return null;
  const preferredSubtitleLang = normalizeConcreteLanguage(preferredLanguage);
  const audioLang = normalizeConcreteLanguage(options.audioLanguage);
  // A regional variant of the preferred language was already tried with it.
  const fallbackCandidate = normalizeConcreteLanguage(options.fallbackLanguage);
  const fallbackLang =
    preferredSubtitleLang && !sameLanguageCode(fallbackCandidate, preferredSubtitleLang)
      ? fallbackCandidate
      : null;
  /** The preferred language's best track, or the fallback's; -1 for neither. */
  const matchLanguages = (preferred: string, fallback: string | null): number => {
    const match = findPreferredSubtitleIndexWithSignature(playable, preferred, signature);
    if (!fallback) return match;
    if (match < 0) return findPreferredSubtitleIndexWithSignature(playable, fallback, signature);
    const full = playable.filter((track) => !track.forced);
    if (findPreferredSubtitleIndex(full, preferred) >= 0) return match;
    const fullFallback = findPreferredSubtitleIndexWithSignature(full, fallback, signature);
    return fullFallback >= 0 ? fullFallback : match;
  };
  const forcedForAudio = () =>
    showForcedSubtitles ? findForcedSubtitleIndex(playable, audioLang) : null;

  switch (mode) {
    case "off":
      return forcedForAudio();

    case "always": {
      const exactMatch = findExactSubtitleSignatureMatch(playable, signature, currentTrackIndex);
      if (exactMatch !== null) return exactMatch;
      if (!preferredLanguage) return forcedForAudio();
      const match = matchLanguages(preferredLanguage, fallbackLang);
      return match >= 0 ? match : null;
    }

    case "auto": {
      const exactMatch = findExactSubtitleSignatureMatch(playable, signature, currentTrackIndex);
      if (exactMatch !== null) return exactMatch;
      if (!preferredSubtitleLang || sameLanguageCode(audioLang, preferredSubtitleLang)) {
        return forcedForAudio();
      }
      const match = matchLanguages(
        preferredSubtitleLang,
        sameLanguageCode(audioLang, fallbackLang) ? null : fallbackLang,
      );
      return match >= 0 ? match : forcedForAudio();
    }

    default:
      return null;
  }
}
