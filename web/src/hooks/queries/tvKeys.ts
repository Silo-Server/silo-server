import { LINEUP_WINDOW } from "@/lib/tv/lineupWindow";

/** The profile part of a TV query key; every TV answer is one profile's. */
export type ProfileId = string | null;
export const keyProfile = (profileId: ProfileId) => profileId ?? "none";

/**
 * Every TV read is the acting profile's own projection (its channels, its
 * favorites, what it may play), so every key carries the profile and one
 * profile's answer can never show for the next.
 */
export const tvKeys = {
  capabilities: (profileId: ProfileId) => ["tv", keyProfile(profileId), "capabilities"] as const,
  lineup: (profileId: ProfileId) => ["tv", keyProfile(profileId), "lineup"] as const,
  collections: (profileId: ProfileId, includeHidden: boolean, includePersonal = false) =>
    [
      ...tvKeys.lineup(profileId),
      "collections",
      includeHidden ? "all" : "shown",
      ...(includePersonal ? ["with-personal"] : []),
    ] as const,
  personal: (profileId: ProfileId) => [...tvKeys.lineup(profileId), "personal"] as const,
  /** The profile's On Now rows on Home, read again with the lineup. */
  homeRows: (profileId: ProfileId) => [...tvKeys.lineup(profileId), "homeRows"] as const,
  channel: (profileId: ProfileId, channelId: string) =>
    [...tvKeys.lineup(profileId), "channel", channelId] as const,
  /** Every stretch of the lineup read around a channel (the player's neighbours). */
  lineupWindows: (profileId: ProfileId) => [...tvKeys.lineup(profileId), LINEUP_WINDOW] as const,
  guides: (profileId: ProfileId) => ["tv", keyProfile(profileId), "guide"] as const,
  /**
   * One block of the Full Guide: a page of rows of one list over one stretch.
   * Under the guides' root, so every reload of the schedule reaches it.
   */
  guideBlocks: (profileId: ProfileId) => [...tvKeys.guides(profileId), "block"] as const,
  guideBlock: (
    profileId: ProfileId,
    filterKey: string,
    revision: string,
    startMs: number,
    endMs: number,
    block: number,
  ) => [...tvKeys.guideBlocks(profileId), filterKey, revision, startMs, endMs, block] as const,
  /** How many channels a list holds. */
  listCount: (profileId: ProfileId, filterKey: string) =>
    [...tvKeys.lineup(profileId), "count", filterKey] as const,
  /** Where one channel is in a list, read once for a channel the guide has not read yet. */
  rowOf: (profileId: ProfileId, filterKey: string, channelId: string) =>
    [...tvKeys.lineup(profileId), "row-of", filterKey, channelId] as const,
  onNows: (profileId: ProfileId) => ["tv", keyProfile(profileId), "on-now"] as const,
  /** On Now's blocks, kept by the lineup they were read under (see `useTVOnNowBlocks`). */
  onNowBlocks: (profileId: ProfileId) => [...tvKeys.onNows(profileId), "block"] as const,
  /**
   * One channel's On Now item with what follows it. Under the On Now root,
   * and a list of one like any other, so a favorite turned on and a reload of
   * the schedule's reads reach it too.
   */
  onNowChannel: (profileId: ProfileId, channelId: string) =>
    [...tvKeys.onNows(profileId), "channel", channelId] as const,
  programs: (profileId: ProfileId) => ["tv", keyProfile(profileId), "program"] as const,
  program: (profileId: ProfileId, programId: string) =>
    [...tvKeys.programs(profileId), programId] as const,
};
