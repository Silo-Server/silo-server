/** The detail forms of a channel and of a collection, and the partial writes they turn into. */
import type {
  AdminTvChannel,
  AdminTvChannelCreate,
  AdminTvChannelPatch,
  AdminTvCollection,
  AdminTvCollectionBody,
} from "@/api/v2/adminTv";
import type { TVChannelColor } from "@/api/v2/tv";
import type { MessageKey } from "@/i18n";
import { knownChannelColor } from "@/lib/tv/channelColor";
import { DEFAULT_ON_SCREEN_LOGO, type OnScreenLogo } from "@/lib/tv/onScreenLogo";
import { PROGRAM_KINDS } from "@/lib/tv/programKind";

/** The kind set for a channel's programs: "" while each is worked out, "none" for no kind. */
export type ChannelProgramKind = (typeof PROGRAM_KINDS)[number] | "none" | "";

/** A stored kind as the menu shows it; one this build does not know shows as worked out. */
export const knownProgramKind = (kind: string | undefined): ChannelProgramKind =>
  kind === "none" ? "none" : (PROGRAM_KINDS.find((known) => known === kind) ?? "");

export interface ChannelDetails {
  name: string;
  number: string;
  callsign: string;
  rating: string;
  /** One of the channel colors, or "" for none. */
  color: TVChannelColor | "";
  enabled: boolean;
  /**
   * The minimum guide duration in seconds, as typed: programs shorter than it
   * that follow one another are one entry in the guide. "0" shows every program.
   */
  guideMin: string;
  /** What every program on the channel is, or "" to have each worked out. */
  programKind: ChannelProgramKind;
  /** How the logo shows over the picture; null while it was never set. */
  screenLogo: OnScreenLogo | null;
}

export const CHANNEL_DETAIL_LABEL: Record<keyof ChannelDetails, MessageKey> = {
  name: "web.admin.tv.channels.field.name",
  number: "web.admin.tv.channels.field.number",
  callsign: "web.admin.tv.channels.field.callsign",
  rating: "web.admin.tv.channels.field.rating",
  color: "web.admin.tv.channels.field.color",
  enabled: "web.admin.tv.channels.field.enabled",
  guideMin: "web.admin.tv.channels.field.guideMin",
  programKind: "web.admin.tv.channels.field.programKind",
  screenLogo: "web.admin.tv.channels.field.screenLogo",
};

/** The server's limits for a channel's minimum guide duration, in seconds. */
export const GUIDE_MIN_SECONDS_MAX = 3600;

/**
 * Whether what is typed cannot be a channel's number: it is digits, with one
 * more part after a point or a dash (5, 5.1, 5-2). Empty is no number. A
 * number the channel has or its source gives (`known`) may stay as it is,
 * whatever it looks like.
 */
export function isBadChannelNumber(text: string, ...known: (string | undefined)[]): boolean {
  const number = text.trim();
  return number !== "" && !known.includes(number) && !/^\d+([.-]\d+)?$/.test(number);
}

/** The seconds a minimum guide duration was typed as, or null when it is not one the server takes. */
export function parseGuideMin(text: string): number | null {
  const typed = text.trim();
  if (!/^\d{1,4}$/.test(typed)) return null;
  const seconds = Number(typed);
  return seconds <= GUIDE_MIN_SECONDS_MAX ? seconds : null;
}

export function channelDetailsOf(channel: AdminTvChannel): ChannelDetails {
  return {
    name: channel.name,
    number: channel.number ?? "",
    callsign: channel.callsign ?? "",
    rating: channel.content_rating ?? "",
    color: knownChannelColor(channel.color) ?? "",
    enabled: channel.enabled,
    guideMin: String(channel.guide_min_duration_seconds),
    programKind: knownProgramKind(channel.program_kind),
    screenLogo: channel.on_screen_logo ?? null,
  };
}

/** What a logo that was never set reads as: off, with nothing chosen to keep. */
const UNSET_LOGO: OnScreenLogo = { ...DEFAULT_ON_SCREEN_LOGO, enabled: false };

/** Member by member: a draft's are not in the order the server answers them in. */
function sameLogo(a: OnScreenLogo, b: OnScreenLogo | null): boolean {
  const stored = b ?? UNSET_LOGO;
  return (Object.keys(a) as (keyof OnScreenLogo)[]).every((key) => a[key] === stored[key]);
}

/** Only what changed; an emptied optional field is cleared with an explicit null. */
export function channelPatch(draft: ChannelDetails, stored: AdminTvChannel): AdminTvChannelPatch {
  const base = channelDetailsOf(stored);
  const patch: AdminTvChannelPatch = {};
  const name = draft.name.trim();
  if (name !== base.name) patch.name = name;
  const number = draft.number.trim();
  if (number !== base.number) patch.number = number || null;
  const callsign = draft.callsign.trim();
  if (callsign !== base.callsign) patch.callsign = callsign || null;
  const rating = draft.rating.trim();
  if (rating !== base.rating) patch.content_rating = rating || null;
  if (draft.color !== base.color) patch.color = draft.color || null;
  if (draft.programKind !== base.programKind) patch.program_kind = draft.programKind || null;
  if (draft.enabled !== base.enabled) patch.enabled = draft.enabled;
  // One set up and left off is sent too: the server keeps it for when it is turned on.
  if (draft.screenLogo && !sameLogo(draft.screenLogo, base.screenLogo))
    patch.on_screen_logo = draft.screenLogo;
  // A value the server would refuse is not sent: the form says so before it saves.
  const guideMin = parseGuideMin(draft.guideMin);
  if (guideMin !== null && guideMin !== stored.guide_min_duration_seconds) {
    patch.guide_min_duration_seconds = guideMin;
  }
  return patch;
}

/**
 * A new channel as the builder first shows it: on, with the server's default
 * minimum guide duration. Its number is filled in from the server's next free one.
 */
export function newChannelDetails(number = ""): ChannelDetails {
  return {
    name: "",
    number,
    callsign: "",
    rating: "",
    color: "",
    enabled: true,
    guideMin: "300",
    programKind: "",
    screenLogo: null,
  };
}

/** The identity a creation sends: what is filled in, and nothing for what is left empty. */
export function channelCreateBody(draft: ChannelDetails): AdminTvChannelCreate {
  const number = draft.number.trim();
  const callsign = draft.callsign.trim();
  const rating = draft.rating.trim();
  const guideMin = parseGuideMin(draft.guideMin);
  return {
    name: draft.name.trim(),
    ...(number ? { number } : {}),
    ...(callsign ? { callsign } : {}),
    ...(rating ? { content_rating: rating } : {}),
    ...(draft.color ? { color: draft.color } : {}),
    ...(draft.programKind ? { program_kind: draft.programKind } : {}),
    ...(draft.screenLogo && !sameLogo(draft.screenLogo, null)
      ? { on_screen_logo: draft.screenLogo }
      : {}),
    enabled: draft.enabled,
    ...(guideMin !== null ? { guide_min_duration_seconds: guideMin } : {}),
  };
}

/** The movie and TV ratings in order of strictness; any other the catalog uses is listed after. */
const MOVIE_RATINGS = ["G", "PG", "PG-13", "R", "NC-17"];
const TV_RATINGS = ["TV-Y", "TV-Y7", "TV-Y7-FV", "TV-G", "TV-PG", "TV-14", "TV-MA"];

export interface RatingGroups {
  movie: string[];
  tv: string[];
  other: string[];
}

/**
 * The ratings the catalog uses, as the rating menu groups them. A channel's
 * stored rating the catalog no longer has is kept in its group, so opening
 * the page never loses it.
 */
export function groupRatings(known: readonly string[], stored = ""): RatingGroups {
  const all = new Set(known.map((rating) => rating.trim()).filter(Boolean));
  if (stored.trim()) all.add(stored.trim());
  const pick = (order: readonly string[], belongs: (rating: string) => boolean) => [
    ...order.filter((rating) => all.has(rating)),
    ...[...all].filter((rating) => belongs(rating) && !order.includes(rating)),
  ];
  const movie = pick(MOVIE_RATINGS, () => false);
  const tv = pick(TV_RATINGS, (rating) => /^TV-/i.test(rating));
  const placed = new Set([...movie, ...tv]);
  return { movie, tv, other: [...all].filter((rating) => !placed.has(rating)) };
}

/** The members the server names when it refuses an identity field. */
export const IDENTITY_FIELDS = [
  "name",
  "number",
  "callsign",
  "content_rating",
  "color",
  "program_kind",
  "guide_min_duration_seconds",
  "image",
] as const;
export type IdentityField = (typeof IDENTITY_FIELDS)[number];

export type CollectionOrder = AdminTvCollection["channel_order"];
export const COLLECTION_ORDERS: readonly CollectionOrder[] = ["manual", "number", "name"];
export const COLLECTION_ORDER_LABEL: Record<CollectionOrder, MessageKey> = {
  manual: "web.admin.tv.collections.order.manual",
  number: "web.admin.tv.collections.order.number",
  name: "web.admin.tv.collections.order.name",
};

export interface CollectionDetails {
  name: string;
  defaultVisible: boolean;
  order: CollectionOrder;
}

export const collectionDetailsOf = (collection: AdminTvCollection): CollectionDetails => ({
  name: collection.name,
  defaultVisible: collection.default_visible,
  order: collection.channel_order,
});

/** Only what changed. */
export function collectionPatch(
  draft: CollectionDetails,
  stored: AdminTvCollection,
): AdminTvCollectionBody {
  const patch: AdminTvCollectionBody = {};
  const name = draft.name.trim();
  if (name !== stored.name) patch.name = name;
  if (draft.defaultVisible !== stored.default_visible) patch.default_visible = draft.defaultVisible;
  if (draft.order !== stored.channel_order) patch.channel_order = draft.order;
  return patch;
}
