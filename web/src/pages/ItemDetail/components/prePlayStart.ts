import type { PrePlaySubtitleSelection } from "@/player/types";

/** The audio, subtitle and version picks a detail page holds before playback starts. */
export interface PrePlayPicks {
  audioSelectionMode?: "auto" | "explicit";
  explicitAudioTrackIndex?: number | null;
  prePlaySubtitleMode?: "auto" | "off" | "explicit";
  explicitSubtitleSelection?: PrePlaySubtitleSelection | null;
  versionPicked?: boolean;
}

/** What a playback starts with besides the picks. */
export interface PrePlayBase {
  contentId: string;
  fileId?: number;
  libraryId?: number;
  restart?: boolean;
  returnHref?: string;
}

/**
 * The start input of a playback begun from a detail page: the page's own
 * Play button and the "Catch Me Up" dialog's Play both build it here, so the
 * viewer's audio, subtitle and version picks reach the player either way.
 */
export function buildPrePlayStartInput(
  {
    audioSelectionMode = "auto",
    explicitAudioTrackIndex = null,
    prePlaySubtitleMode = "auto",
    explicitSubtitleSelection = null,
    versionPicked = false,
  }: PrePlayPicks,
  base: PrePlayBase,
) {
  return {
    ...base,
    audioTrackIndex:
      audioSelectionMode === "explicit" &&
      explicitAudioTrackIndex != null &&
      explicitAudioTrackIndex >= 0
        ? explicitAudioTrackIndex
        : undefined,
    prePlaySubtitleMode,
    prePlaySubtitleSelection: prePlaySubtitleMode === "explicit" ? explicitSubtitleSelection : null,
    versionPicked,
  };
}
