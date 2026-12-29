import {
  canonicalLanguageWireValue,
  languageIdentity,
  normalizeLanguageCode,
} from "@/lib/languageTags";
import type { PlayerConfig } from "../context/PlayerConfigContext";
import { playerV2, type PlayerV2Body } from "../player-v2";
import type { PlayerAudioTrack, PlayerFileVersion } from "../types";
import { runPlayerTrackPreferenceWrite } from "./trackPreferenceWrites";

export type AudioPreferenceBody = PlayerV2Body<"PUT /api/v2/audio-prefs/{series_id}">;

// Codes that name no spoken language. Saving one as the series language would
// invent a preference the viewer never expressed.
const NON_LANGUAGE_CODES = new Set(["und", "mul", "zxx", "mis"]);

function preferredAudioLanguage(language: string | undefined): string | undefined {
  const tag = canonicalLanguageWireValue(language);
  if (!tag || NON_LANGUAGE_CODES.has(normalizeLanguageCode(tag))) return undefined;
  return tag;
}

/** An audio track the viewer picked, by its position in one file. */
export interface AudioPick {
  fileId: number;
  index: number;
}

function trimmed(value: string | undefined): string | undefined {
  return value?.trim() || undefined;
}

function audioTrackSignature(track: PlayerAudioTrack) {
  return {
    language: trimmed(track.language),
    title: trimmed(track.title),
    embedded_title: trimmed(track.embedded_title),
    codec: trimmed(track.codec),
    layout: trimmed(track.layout),
    channels: track.channels || undefined,
  };
}

/**
 * Equal for tracks with the same details. Ignores case and the spelling of the
 * language, as the server does. MP4 files say "und" where others have no tag.
 */
function audioTrackKey(track: PlayerAudioTrack): string {
  const language = languageIdentity(track.language ?? "");
  return JSON.stringify({
    ...audioTrackSignature(track),
    language: language === "und" ? "" : language,
  }).toLowerCase();
}

function hasKnownCodec(track: PlayerAudioTrack): boolean {
  const codec = track.codec?.trim().toLowerCase();
  return !!codec && codec !== "unknown";
}

/** Whether the server would choose `track` of `tracks`. It skips unknown codecs if it can. */
export function isAudioTrackEligible(
  track: PlayerAudioTrack,
  tracks: readonly PlayerAudioTrack[],
): boolean {
  return hasKnownCodec(track) || !tracks.some(hasKnownCodec);
}

/**
 * The index to start `fileId` with after the viewer picked `pick`, or null to
 * let the server match the saved pick there. The server takes the first of
 * several identical tracks, and may not match a track that names no language.
 * So an identical track at the same position keeps the pick. A pick with no
 * language follows its only identical track, or else keeps its position.
 */
export function audioPickIndexOn(
  fileId: number,
  pick: AudioPick | null,
  versions: readonly Pick<PlayerFileVersion, "file_id" | "audio_tracks">[],
): number | null {
  if (!pick) return null;
  const tracksOf = (id: number) =>
    versions.find((version) => version.file_id === id)?.audio_tracks ?? [];
  const pickedTracks = tracksOf(pick.fileId);
  const tracks = tracksOf(fileId);
  const picked = pickedTracks[pick.index];
  const samePosition = tracks[pick.index];
  if (!picked || !samePosition) return null;

  const pickedKey = audioTrackKey(picked);
  const isIdentical = (track: PlayerAudioTrack) => audioTrackKey(track) === pickedKey;
  let index = pick.index;
  if (!isIdentical(samePosition)) {
    if (preferredAudioLanguage(picked.language)) return null;
    const isUnique = pickedTracks.filter(isIdentical).length === 1;
    const moved = isUnique ? tracks.findIndex(isIdentical) : -1;
    if (moved >= 0) index = moved;
    else if (preferredAudioLanguage(samePosition.language)) return null;
  }
  const target = tracks[index];
  return target && isAudioTrackEligible(target, tracks) ? index : null;
}

/**
 * The body that saves `track`, at `trackIndex` in its file's audio list, as
 * the series' audio choice.
 *
 * The signature carries the catalog's own fields for the track: the server
 * recognizes the track in other episodes by matching them exactly against its
 * probed tracks, so values the browser reports would never match. `default`
 * is left out because it says nothing about which track the viewer wants.
 */
export function buildAudioPreferenceBody(
  trackIndex: number,
  track: PlayerAudioTrack,
): AudioPreferenceBody {
  const signature = audioTrackSignature(track);
  return {
    audio_track_index: trackIndex,
    audio_language: preferredAudioLanguage(track.language),
    track_signature: Object.values(signature).some((value) => value !== undefined)
      ? signature
      : undefined,
  };
}

/**
 * Saves an in-player audio pick for the series, after earlier writes for it,
 * for the profile that made it.
 */
export function sendAudioChoiceRequest(
  config: PlayerConfig,
  seriesId: string,
  body: AudioPreferenceBody,
): Promise<unknown> {
  return runPlayerTrackPreferenceWrite(config, "audio", seriesId, (ownerConfig) =>
    playerV2(ownerConfig, "PUT /api/v2/audio-prefs/{series_id}", {
      path: { series_id: seriesId },
      body,
    }),
  );
}
