import type { components } from "./schema";
import { v2, V2ProblemError } from "./request";

export type TVCapabilities = components["schemas"]["TVCapabilities"];
export type TVChannel = components["schemas"]["TVChannel"];
export type TVCollection = components["schemas"]["TVCollection"];
export type TVCollectionList = components["schemas"]["TVCollectionList"];
export type TVGroup = components["schemas"]["TVGroup"];
export type TVGroupList = components["schemas"]["TVGroupList"];
export type TVGuidePage = components["schemas"]["TVGuide"];
export type TVGuideRow = components["schemas"]["TVGuideRow"];
export type TVGuideCell = components["schemas"]["TVGuideCell"];
export type TVProgram = components["schemas"]["TVProgram"];
export type TVProgramKind = NonNullable<TVProgram["kind"]>;
export type TVTune = components["schemas"]["TVTune"];
export type TVProgramSummary = components["schemas"]["TVProgramSummary"];
export type TVOnNowPage = components["schemas"]["TVOnNow"];
export type TVOnNowItem = components["schemas"]["TVOnNowItem"];
export type TVOnNowProgram = components["schemas"]["TVOnNowProgram"];
export type TVChannelColor = NonNullable<TVChannel["color"]>;
export type TVChannelList = components["schemas"]["TVChannelList"];
/** Where a page sits in its list: `offset`, `total` and `previous_cursor`. */
export type TVListPosition = components["schemas"]["TVListPosition"];

/**
 * The search and the opening position the channel list, the guide and On Now
 * take. `around` and `from_number` open a first page and are never sent with
 * `cursor`; `from_number` needs lineup order (no `collection_id`, no `q`).
 */
export interface TVListQuery {
  include_personal?: boolean;
  personal_only?: boolean;
  /**
   * Words the channel's name or call sign holds, its number begins with, or
   * the title of a program on now or in the next 24 hours holds; ranked.
   */
  q?: string;
  /** Open the first page with this channel near its middle; 404 when the list does not hold it. */
  around?: string;
  /** Open the first page at the first channel numbered this or after (number entry). */
  from_number?: string;
  /**
   * Open the first page at this place in the list (0-based, as `position.offset`):
   * a jump after a scrollbar drag. Past `position.total` the page is empty and
   * `position.previous_cursor` reads the last page.
   */
  offset?: number;
}

/** How wide the page draws the artwork of program summaries, in device pixels. */
export interface TVArtworkWidths {
  backdrop_width?: number;
  poster_width?: number;
  logo_width?: number;
}

export interface TVGuidePageQuery extends TVArtworkWidths, TVListQuery {
  start: string;
  end: string;
  limit: number;
  cursor?: string;
  collection_id?: string;
  favorites_only?: boolean;
  /** One group's channels, as `readTVGroups` names it. */
  group?: string;
  /** The channels whose program on now is of this kind (`program.kind`). */
  program_kind?: TVProgramKind;
  /** One channel's row, listed or not. Never sent with the filters above or `q`, `around`, `from_number`. */
  channel_id?: string;
  /** `summary` adds what the catalog shows of each program's item. */
  include?: "summary"[];
}

export interface TVOnNowPageQuery extends TVArtworkWidths, TVListQuery {
  limit: number;
  cursor?: string;
  collection_id?: string;
  favorites_only?: boolean;
  /** The listed channels no collection the profile is shown holds. Not with `collection_id`. */
  uncollected?: boolean;
  /** One group's channels, as `readTVGroups` names it. */
  group?: string;
  /** The channels whose program on now is of this kind (`program.kind`). */
  program_kind?: TVProgramKind;
  /** One channel's item, listed or not. Never sent with the filters above or `q`, `around`, `from_number`. */
  channel_id?: string;
  /** How many programs after the one on air each item lists, 0 to 5. */
  upcoming?: number;
}

/** Whether TV channels are on and the acting profile may use them. */
export function readTVCapabilities(signal?: AbortSignal): Promise<TVCapabilities> {
  return v2("GET /api/v2/tv/capabilities", { signal });
}

export function readTVCollections(
  includeHidden: boolean,
  signal?: AbortSignal,
  includePersonal = false,
) {
  return v2("GET /api/v2/tv/collections", {
    query: {
      ...(includeHidden ? { include_hidden: true } : {}),
      ...(includePersonal ? { include_personal: true } : {}),
    },
    signal,
  });
}

/**
 * One page of the groups of the profile's live channels, by name, each with
 * its count for this profile. Follow `page.next_cursor` while `page.has_more`.
 */
export function readTVGroups(
  query: { limit?: number; cursor?: string } = {},
  signal?: AbortSignal,
): Promise<TVGroupList> {
  return v2("GET /api/v2/tv/groups", { query, signal });
}

/**
 * One page of the profile's channels. With
 * `q`, `around` or `from_number` it is one page of a search or a page opened
 * at a channel: `position.previous_cursor` and `page.next_cursor` page both ways.
 */
export function readTVChannels(
  query: {
    limit?: number;
    cursor?: string;
    group?: string;
    program_kind?: TVProgramKind;
    manage?: boolean;
    hidden_only?: boolean;
    collection_id?: string;
    favorites_only?: boolean;
  } & TVListQuery = {},
  signal?: AbortSignal,
): Promise<TVChannelList> {
  return v2("GET /api/v2/tv/channels", { query, signal });
}

export function readTVChannel(channelId: string, signal?: AbortSignal): Promise<TVChannel> {
  return v2("GET /api/v2/tv/channels/{channel_id}", { path: { channel_id: channelId }, signal });
}

export function readTVGuidePage(
  query: TVGuidePageQuery,
  signal?: AbortSignal,
): Promise<TVGuidePage> {
  return v2("GET /api/v2/tv/guide", { query, signal });
}

/** What is on air and what follows, a page of the profile's listed channels at a time. */
export function readTVOnNowPage(
  query: TVOnNowPageQuery,
  signal?: AbortSignal,
): Promise<TVOnNowPage> {
  return v2("GET /api/v2/tv/on-now", { query, signal });
}

export function readTVProgram(programId: string, signal?: AbortSignal): Promise<TVProgram> {
  return v2("GET /api/v2/tv/programs/{program_id}", {
    path: { program_id: programId },
    signal,
  });
}

/** What the acting profile gets on a channel now. Starts nothing; safe to repeat. */
export function tuneTVChannel(channelId: string, signal?: AbortSignal): Promise<TVTune> {
  return v2("POST /api/v2/tv/channels/{channel_id}/tune", {
    path: { channel_id: channelId },
    signal,
  });
}

export function setTVFavorite(channelId: string, favorite: boolean) {
  const path = { channel_id: channelId };
  return favorite
    ? v2("PUT /api/v2/tv/favorites/{channel_id}", { path })
    : v2("DELETE /api/v2/tv/favorites/{channel_id}", { path });
}

export function setTVCollectionHidden(collectionId: string, hidden: boolean) {
  const path = { collection_id: collectionId };
  return hidden
    ? v2("PUT /api/v2/tv/hidden-collections/{collection_id}", { path })
    : v2("DELETE /api/v2/tv/hidden-collections/{collection_id}", { path });
}

/** A guide cursor issued under an earlier lineup: start again from the first page. */
export function isInvalidTVCursor(error: unknown): boolean {
  return error instanceof V2ProblemError && error.problemType === "invalid_cursor";
}

/** Every viewer route but the capability document answers this while TV channels are off. */
export function isTVDisabled(error: unknown): boolean {
  return error instanceof V2ProblemError && error.problemType === "capability_disabled";
}

/** Hiding a collection alone does not opt out of resuming an accessible channel. */
export function explicitlyHidden(channel: TVChannel) {
  return channel.hidden || channel.server_hidden;
}
