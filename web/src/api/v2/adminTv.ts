/**
 * The admin side of TV channels: the on/off switch, scheduled channels and
 * their schedule rules, channel collections, and the collections granted to a
 * profile. Every guarded write sends the validator its read handed back; the
 * bulk edit carries one per item instead.
 */
import {
  adminAuthorityScope,
  captureAdminAuthority,
  requireAdminAuthority,
  type AdminAuthority,
} from "./adminAuthority";
import { requiredETag, withETag } from "./etag";
import { problemFieldDetail, v2, V2ProblemError, type V2Body } from "./request";
import type { components } from "./schema";

import type { PROGRAM_KINDS } from "@/lib/tv/programKind";

type Schemas = components["schemas"];

export type AdminTvSettings = Schemas["AdminTVSettings"];
export type AdminTvProgramImages = Schemas["AdminTVProgramImages"];
export type AdminTvChannel = Schemas["AdminTVChannel"];
export type AdminTvScheduleRule = Schemas["AdminTVScheduleRule"];
export type AdminTvScheduleRuleBody = Schemas["AdminTVScheduleRuleBody"];
export type AdminTvSchedulePreview = Schemas["AdminTVSchedulePreview"];
export type AdminTvWarning = Schemas["AdminTVScheduleRuleResult"]["warnings"][number];
export type AdminTvChannelPatch = Schemas["AdminTVChannelPatch"];
export type AdminTvChannelCreate = Schemas["AdminTVChannelCreate"];
export type AdminTvBulkItem = Schemas["AdminTVChannelBulkItem"];
export type AdminTvCollection = Schemas["AdminTVCollection"];
export type AdminTvCollectionBody = Schemas["AdminTVCollectionBody"];
export type AdminTvCollectionCreateBody = Schemas["AdminTVCollectionCreateBody"];
export type AdminTvChannelRef = Schemas["AdminTVChannelRef"];
export type AdminTvChannelNumbers = Schemas["AdminTVChannelNumbers"];
export type AdminTvChannelOnAir = Schemas["AdminTVChannelOnAir"];
export type AdminTvOnAirProgram = Schemas["AdminTVOnAirProgram"];
export type AdminTvBulkCreateItem = Schemas["AdminTVChannelBulkCreateItem"];
export type AdminTvGrantedProfile = Schemas["AdminTVGrantedProfile"];
export type AdminTvProfileRef = Schemas["AdminTVProfileRef"];

/** What one bulk creation carries: a tenth of what a server holds. */
export const TV_BULK_CREATE_LIMIT = 50;

/** What a server lets one bulk edit carry. */
export const TV_BULK_EDIT_LIMIT = 200;

export const captureAdminTvAuthority = captureAdminAuthority;
export const adminTvScope = adminAuthorityScope;

/** A record with the validator and authority its next guarded write needs. */
export interface Guarded<T> {
  value: T;
  etag: string;
  profileContext: AdminAuthority;
}

/** Whether a save was refused because the record changed since it was read. */
export const isTvEditConflict = (error: unknown) =>
  error instanceof V2ProblemError && error.status === 412;

/** Whether a creation was refused because the server already holds as many as it allows. */
export const isTvLimitReached = (error: unknown) =>
  error instanceof V2ProblemError && error.status === 409;

/**
 * Why a switch of a whole selection was refused, with nothing switched: it
 * holds another number of channels than was shown, or another switch is
 * still running. Undefined for any other failure.
 */
export function tvSwitchRefusal(error: unknown): "count_changed" | "switch_running" | undefined {
  if (!(error instanceof V2ProblemError) || error.status !== 409) return undefined;
  const code = error.problem.errors?.[0]?.code;
  return code === "count_changed" || code === "switch_running" ? code : undefined;
}

/** Whether the server was too busy to compute a preview and said to try again. */
export const isTvPreviewBusy = (error: unknown) =>
  error instanceof V2ProblemError && error.status === 503;

/**
 * A refused write's field errors, keyed by the member the server names after
 * `body.` (`name`, `number`, `schedule_rule.filter.groups[0].rules[1]`, ...), each with its text
 * for display. Empty when the refusal names no field.
 */
export function tvFieldErrors(error: unknown): Record<string, string> {
  const out: Record<string, string> = {};
  if (!(error instanceof V2ProblemError)) return out;
  for (const fieldError of error.problem.errors ?? []) {
    const location = fieldError.location ?? "";
    if (!location.startsWith("body.")) continue;
    const key = location.slice("body.".length);
    if (key && !Object.hasOwn(out, key)) out[key] = problemFieldDetail(fieldError);
  }
  return out;
}

export async function everyPage<T>(
  read: (cursor: string | undefined) => Promise<{
    items: T[];
    page?: { has_more: boolean; next_cursor?: string | null };
  }>,
  context: AdminAuthority,
): Promise<T[]> {
  const items: T[] = [];
  const seen = new Set<string>();
  let cursor: string | undefined;
  for (;;) {
    requireAdminAuthority(context);
    const body = await read(cursor);
    requireAdminAuthority(context);
    items.push(...body.items);
    if (!body.page?.has_more) return items;
    const next = body.page.next_cursor;
    // A cursor that repeats would loop forever; the list read so far is not the whole list.
    if (!next || seen.has(next)) throw new Error("Invalid TV list continuation.");
    seen.add(next);
    cursor = next;
  }
}

// --- Settings ---------------------------------------------------------------

export async function getAdminTvSettings(
  profileContext = captureAdminTvAuthority(),
): Promise<Guarded<AdminTvSettings>> {
  requireAdminAuthority(profileContext);
  const { body, etag } = await withETag("GET /api/v2/admin/tv/settings", { profileContext });
  requireAdminAuthority(profileContext);
  return { value: body, etag, profileContext };
}

/** How the server that answers saves the pictures guides name for programs. */
export async function getAdminTvProgramImages(
  profileContext: AdminAuthority,
  signal?: AbortSignal,
): Promise<AdminTvProgramImages> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/program-images", { profileContext, signal });
  requireAdminAuthority(profileContext);
  return body;
}

/** Removes every saved guide picture; each is saved again when it is next seen. */
export async function clearAdminTvProgramImages(
  profileContext: AdminAuthority,
): Promise<AdminTvProgramImages> {
  requireAdminAuthority(profileContext);
  const body = await v2("POST /api/v2/admin/tv/program-images/clear", {
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return body;
}

// --- Channels ---------------------------------------------------------------

/** What narrows the admin channel list; the server applies every member. */
export interface AdminTvChannelFilter {
  q?: string;
  enabled?: boolean;
  kind?: "scheduled" | "live";
  source_id?: string;
  /** One group of that live source, as the source names it. */
  source_group?: string;
  collection_id?: string;
  uncollected?: boolean;
  /** `false` keeps the scheduled channels with nothing to play. */
  has_rule?: boolean;
  /** `false` keeps the live channels whose source is off, whatever their own switch says. */
  source_enabled?: boolean;
  /** The channels turned on whose source is on too. */
  available?: boolean;
  /** Those of `available` whose number another of them has too. */
  shares_number?: boolean;
  /** Without the live channels their source no longer lists. */
  listed?: boolean;
  /** The channels that mostly show this kind of program. */
  mostly?: (typeof PROGRAM_KINDS)[number];
  /** Only these channels, at most 200: the rows of a part of a list a page holds by id. */
  ids?: readonly string[];
}

export type AdminTvChannelSort = "created_at" | "-created_at" | "number" | "name";

/** A page of the admin channel list as the server filters and orders it. */
export interface AdminTvChannelQuery extends AdminTvChannelFilter {
  sort?: AdminTvChannelSort;
  limit: number;
  cursor?: string;
}

export type AdminTvChannelCounts = Schemas["AdminTVChannelList"]["counts"];

function channelFilterQuery(filter: AdminTvChannelFilter) {
  const flag = (value: boolean): "true" | "false" => (value ? "true" : "false");
  return {
    ...(filter.q ? { q: filter.q } : {}),
    ...(filter.enabled !== undefined ? { enabled: flag(filter.enabled) } : {}),
    ...(filter.kind ? { kind: filter.kind } : {}),
    ...(filter.source_id ? { source_id: filter.source_id } : {}),
    ...(filter.source_group ? { source_group: filter.source_group } : {}),
    ...(filter.collection_id ? { collection_id: filter.collection_id } : {}),
    ...(filter.uncollected ? { uncollected: true } : {}),
    ...(filter.has_rule !== undefined ? { has_rule: flag(filter.has_rule) } : {}),
    ...(filter.source_enabled !== undefined ? { source_enabled: flag(filter.source_enabled) } : {}),
    ...(filter.available ? { available: true } : {}),
    ...(filter.shares_number ? { shares_number: true } : {}),
    ...(filter.listed ? { listed: true } : {}),
    ...(filter.mostly ? { mostly: filter.mostly } : {}),
    ...(filter.ids ? { ids: [...filter.ids] } : {}),
  };
}

/**
 * One page of the channel list. The server filters, searches, orders and
 * counts; every page carries the counts of the moment its rows are of.
 */
export async function listAdminTvChannelPage(
  query: AdminTvChannelQuery,
  profileContext = captureAdminTvAuthority(),
  signal?: AbortSignal,
): Promise<{ items: AdminTvChannel[]; nextCursor?: string; counts: AdminTvChannelCounts }> {
  requireAdminAuthority(profileContext);
  const { limit, cursor, sort, ...filter } = query;
  const body = await v2("GET /api/v2/admin/tv/channels", {
    query: {
      limit,
      ...(sort ? { sort } : {}),
      ...channelFilterQuery(filter),
      ...(cursor ? { cursor } : {}),
    },
    profileContext,
    signal,
  });
  requireAdminAuthority(profileContext);
  return {
    items: body.items,
    nextCursor: body.page?.has_more ? (body.page.next_cursor ?? undefined) : undefined,
    counts: body.counts,
  };
}

/** Only scheduled channels have a server limit (500), so only these can be read in full. */
export function listAdminTvScheduledChannels(
  profileContext = captureAdminTvAuthority(),
  signal?: AbortSignal,
) {
  return everyPage<AdminTvChannel>(
    (cursor) =>
      v2("GET /api/v2/admin/tv/channels", {
        query: { limit: 200, kind: "scheduled", cursor },
        profileContext,
        signal,
      }),
    profileContext,
  );
}

/**
 * The filters a switch takes: the list's, but for ids, which the server's
 * switch does not read. A filter that carries ids is not one of these, so a
 * list narrowed by ids cannot be handed to a switch.
 */
export type AdminTvChannelSwitchFilter = Omit<AdminTvChannelFilter, "ids" | "mostly" | "listed"> & {
  ids?: never;
};

/** A filter as a request that acts on all of it names it: what it keeps, or every channel. */
function wholeOf(filter: AdminTvChannelSwitchFilter) {
  if ((filter as AdminTvChannelFilter).ids !== undefined)
    throw new Error("A switch by filter takes no ids.");
  const { q, enabled: on, has_rule: hasRule, uncollected, ids: _never, ...rest } = filter;
  const sent = {
    ...(q ? { q } : {}),
    ...(on !== undefined ? { enabled: on } : {}),
    ...(hasRule !== undefined ? { has_rule: hasRule } : {}),
    ...(uncollected ? { uncollected: true } : {}),
    ...rest,
  };
  return Object.keys(sent).length > 0 ? { filter: sent } : { all: true };
}

/**
 * Deletes every channel the filter keeps, on the server, as
 * switchAdminTvChannels switches them: only while it keeps `expected` channels.
 */
export async function deleteAdminTvChannels(
  filter: AdminTvChannelSwitchFilter,
  expected: number,
  profileContext = captureAdminTvAuthority(),
): Promise<Schemas["AdminTVChannelsDeleteResult"]> {
  requireAdminAuthority(profileContext);
  const result = await v2("POST /api/v2/admin/tv/channels/delete", {
    body: { ...wholeOf(filter), expected_matched: expected },
    profileContext,
    retryAuthentication: false,
    // A run lasts at most 90 seconds on the server.
    timeoutMs: 120_000,
  });
  requireAdminAuthority(profileContext);
  return result;
}

/**
 * Turns every channel the filter keeps on or off, on the server: no id is
 * sent. `expected` is how many channels the list on screen says the filter
 * keeps; the server switches nothing (409) if it keeps another number now.
 * A filter that narrows nothing is sent as `all`: every channel is asked
 * for by name, never by an empty filter. A filter by ids is refused here:
 * left out of what is sent, the ids would widen the switch to every channel
 * the rest of the filter keeps.
 */
export async function switchAdminTvChannels(
  enabled: boolean,
  filter: AdminTvChannelSwitchFilter,
  expected: number,
  profileContext = captureAdminTvAuthority(),
): Promise<Schemas["AdminTVChannelSwitchResult"]> {
  requireAdminAuthority(profileContext);
  const result = await v2("POST /api/v2/admin/tv/channels/switch", {
    body: {
      enabled,
      ...wholeOf(filter),
      expected_matched: expected,
    },
    profileContext,
    retryAuthentication: false,
    // A run lasts at most 90 seconds on the server.
    timeoutMs: 120_000,
  });
  requireAdminAuthority(profileContext);
  return result;
}

/** What one read of ids carries at most: as many channels as a collection holds. */
export const TV_CHANNEL_IDS_LIMIT = 10_000;

/**
 * The ids of the channels a filter keeps, in the lineup's order, and how
 * many it keeps in all: for a page that builds a list of ids of its own.
 * No channel is read. When `matching` is more than `ids` holds, the limit
 * cut them: the caller has a part of the list, and says so.
 */
export async function listAdminTvChannelIds(
  filter: AdminTvChannelFilter,
  profileContext = captureAdminTvAuthority(),
  signal?: AbortSignal,
): Promise<{ ids: string[]; matching: number }> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/channel-ids", {
    query: { ...channelFilterQuery(filter), limit: TV_CHANNEL_IDS_LIMIT },
    profileContext,
    signal,
  });
  requireAdminAuthority(profileContext);
  return { ids: body.ids, matching: body.matching };
}

/** What the most recent switch of a whole filtered list did, as the activity log has it. */
export interface AdminTvLastSwitch {
  at: string;
  enabled: boolean;
  changed: number;
  failed: number;
}

/** The activity log's latest switch by filter, or null when there has been none. */
export async function getLastAdminTvChannelSwitch(
  profileContext = captureAdminTvAuthority(),
  signal?: AbortSignal,
): Promise<AdminTvLastSwitch | null> {
  requireAdminAuthority(profileContext);
  const page = await v2("GET /api/v2/admin/logs/audit", {
    query: { action: "tv_channel.switched", limit: 1 },
    profileContext,
    signal,
  });
  requireAdminAuthority(profileContext);
  const entry = page.items[0];
  if (!entry) return null;
  // Each count is a change of its own, its value as the log prints it.
  const value = (field: string) =>
    String(entry.changes?.find((change) => change.field === field)?.after ?? "");
  return {
    at: entry.timestamp,
    enabled: value("enabled") === "true",
    changed: Number(value("changed")) || 0,
    failed: Number(value("failed")) || 0,
  };
}

export async function getAdminTvChannel(
  id: string,
  profileContext = captureAdminTvAuthority(),
): Promise<Guarded<AdminTvChannel>> {
  requireAdminAuthority(profileContext);
  const { body, etag } = await withETag("GET /api/v2/admin/tv/channels/{channel_id}", {
    path: { channel_id: id },
    profileContext,
  });
  requireAdminAuthority(profileContext);
  return { value: body, etag, profileContext };
}

export interface TvChannelWrite {
  channel: Guarded<AdminTvChannel>;
  warnings: AdminTvWarning[];
}

function written(
  body: Schemas["AdminTVChannelWritten"],
  etag: string,
  profileContext: AdminAuthority,
): TvChannelWrite {
  const { warnings, number_in_use: _inUse, number_used_by: _usedBy, ...channel } = body;
  return {
    channel: { value: channel, etag, profileContext },
    warnings,
  };
}

/**
 * Creates a channel. With `schedule_rule` and `collection_ids` the channel,
 * its rule and its memberships are stored together or not at all; with
 * `auto_number` and no number it gets the next free one.
 */
export async function createAdminTvChannel(
  body: AdminTvChannelCreate,
  profileContext = captureAdminTvAuthority(),
): Promise<TvChannelWrite> {
  requireAdminAuthority(profileContext);
  const channel = await v2("POST /api/v2/admin/tv/channels", {
    body,
    profileContext,
    retryAuthentication: false,
    // A channel created on with a rule is built before the answer.
    timeoutMs: 60_000,
  });
  requireAdminAuthority(profileContext);
  return written(channel, channel.etag, profileContext);
}

/**
 * A copy of a channel: what it plays and how it looks, turned off, without a
 * logo, under the next free number unless one is given.
 */
export async function duplicateAdminTvChannel(
  id: string,
  body: Schemas["AdminTVChannelDuplicateBody"] = {},
  profileContext = captureAdminTvAuthority(),
): Promise<TvChannelWrite> {
  requireAdminAuthority(profileContext);
  const channel = await v2("POST /api/v2/admin/tv/channels/{channel_id}/duplicate", {
    path: { channel_id: id },
    body,
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return written(channel, channel.etag, profileContext);
}

/**
 * Several channels at once, all or none. A dry run writes nothing and says
 * what each draft would get: its number, and how many titles its rule selects.
 */
export async function bulkCreateAdminTvChannels(
  items: AdminTvChannelCreate[],
  options: {
    dryRun: boolean;
    /** The number the drafts that name none count from; the server's next free one without it. */
    startNumber?: number;
    signal?: AbortSignal;
    profileContext?: AdminAuthority;
  },
): Promise<AdminTvBulkCreateItem[]> {
  if (items.length === 0 || items.length > TV_BULK_CREATE_LIMIT)
    throw new RangeError(`A bulk creation takes 1 to ${TV_BULK_CREATE_LIMIT} channels.`);
  const profileContext = options.profileContext ?? captureAdminTvAuthority();
  requireAdminAuthority(profileContext);
  const body = await v2("POST /api/v2/admin/tv/channels/bulk-create", {
    body: {
      dry_run: options.dryRun,
      ...(options.startNumber === undefined ? {} : { start_number: options.startNumber }),
      items,
    },
    signal: options.signal,
    profileContext,
    retryAuthentication: false,
    // The server gives a dry run and the builds of a write about 45 seconds.
    timeoutMs: 60_000,
  });
  requireAdminAuthority(profileContext);
  return body.items;
}

/** The next free channel number and, with `number`, which channels have that one. */
export function getAdminTvChannelNumbers(
  number?: string,
  options: { signal?: AbortSignal; profileContext?: AdminAuthority } = {},
): Promise<AdminTvChannelNumbers> {
  return v2("GET /api/v2/admin/tv/channel-numbers", {
    query: { number: number || undefined },
    signal: options.signal,
    profileContext: options.profileContext,
  });
}

/** What a scheduled channel has on now, and how many are watching it. */
export function getAdminTvChannelOnAir(
  id: string,
  options: { signal?: AbortSignal; profileContext?: AdminAuthority } = {},
): Promise<AdminTvChannelOnAir> {
  return v2("GET /api/v2/admin/tv/channels/{channel_id}/on-air", {
    path: { channel_id: id },
    signal: options.signal,
    profileContext: options.profileContext,
  });
}

/**
 * Replaces the set of TV collections that list the channel. It takes no
 * validator (the channel's does not cover its collections) and answers the
 * channel under the validator it has.
 */
export async function replaceAdminTvChannelCollections(
  editor: Guarded<AdminTvChannel>,
  collectionIds: string[],
): Promise<Guarded<AdminTvChannel>> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  const body = await v2("PUT /api/v2/admin/tv/channels/{channel_id}/collections", {
    path: { channel_id: editor.value.id },
    body: { collection_ids: collectionIds },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return { value: body, etag: body.etag, profileContext };
}

export async function updateAdminTvChannel(
  editor: Guarded<AdminTvChannel>,
  patch: AdminTvChannelPatch,
): Promise<TvChannelWrite> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  const { body, etag } = await withETag("PATCH /api/v2/admin/tv/channels/{channel_id}", {
    path: { channel_id: editor.value.id },
    body: patch,
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return written(body, etag, profileContext);
}

export async function putAdminTvScheduleRule(
  editor: Guarded<AdminTvChannel>,
  rule: AdminTvScheduleRuleBody,
  replaceProgramId?: string,
): Promise<TvChannelWrite> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  const { body, etag } = await withETag(
    "PUT /api/v2/admin/tv/channels/{channel_id}/schedule-rule",
    {
      path: { channel_id: editor.value.id },
      body: replaceProgramId ? { ...rule, replace_program_id: replaceProgramId } : rule,
      headers: { "If-Match": requiredETag(editor.etag) },
      profileContext,
      retryAuthentication: false,
    },
  );
  requireAdminAuthority(profileContext);
  return { channel: { value: body.channel, etag, profileContext }, warnings: body.warnings };
}

/** What a channel logo upload accepts; the server decodes the file and decides. */
export const TV_LOGO_ACCEPT = "image/png,image/jpeg,image/webp";
export const TV_LOGO_MAX_BYTES = 10 * 1024 * 1024;
/** A channel's images: its logo, and one that shows over the picture in place of it. */
export type ChannelImage = "logo" | "on-screen-logo";

/**
 * Uploads the channel's logo, replacing the one it has. The answer is the
 * channel with its new validator. A file the server cannot read as an image
 * is refused at `body.image` (`tvFieldErrors` keys it `image`).
 */
export async function putAdminTvChannelLogo(
  editor: Guarded<AdminTvChannel>,
  image: Blob,
  which: ChannelImage = "logo",
): Promise<Guarded<AdminTvChannel>> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  const { body, etag } = await withETag(`PUT /api/v2/admin/tv/channels/{channel_id}/${which}`, {
    path: { channel_id: editor.value.id },
    form: { image },
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return { value: body, etag, profileContext };
}

/**
 * Removes the channel's logo. The answer has no body and no validator, though
 * the channel's validator moved: the caller reads the channel again before
 * its next guarded write, and the removal stands whether or not that read works.
 */
export async function deleteAdminTvChannelLogo(
  editor: Guarded<AdminTvChannel>,
  which: ChannelImage = "logo",
): Promise<void> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  await v2(`DELETE /api/v2/admin/tv/channels/{channel_id}/${which}`, {
    path: { channel_id: editor.value.id },
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
}

export async function deleteAdminTvChannel(editor: Guarded<AdminTvChannel>) {
  requireAdminAuthority(editor.profileContext);
  await v2("DELETE /api/v2/admin/tv/channels/{channel_id}", {
    path: { channel_id: editor.value.id },
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext: editor.profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(editor.profileContext);
}

/**
 * One all-or-nothing edit of up to `TV_BULK_EDIT_LIMIT` channels. Each item
 * carries the etag its row was listed with, so a channel someone else changed
 * meanwhile refuses the whole edit.
 */
export async function bulkUpdateAdminTvChannels(
  items: AdminTvBulkItem[],
  profileContext = captureAdminTvAuthority(),
) {
  if (items.length === 0 || items.length > TV_BULK_EDIT_LIMIT)
    throw new RangeError(`A bulk edit takes 1 to ${TV_BULK_EDIT_LIMIT} channels.`);
  requireAdminAuthority(profileContext);
  const body = await v2("PATCH /api/v2/admin/tv/channels/bulk", {
    body: { items },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return body.items;
}

/** What a rule would schedule, computed without storing anything. */
export function previewAdminTvScheduleRule(
  rule: V2Body<"POST /api/v2/admin/tv/schedule-rule-preview">,
  options: { signal?: AbortSignal; profileContext?: AdminAuthority } = {},
) {
  return v2("POST /api/v2/admin/tv/schedule-rule-preview", {
    body: rule,
    signal: options.signal,
    profileContext: options.profileContext,
    // The server gives up after about 20 seconds and says so with a 503.
    timeoutMs: 30_000,
  });
}

// --- Collections ------------------------------------------------------------

/** List counts without member IDs or profile records. Editors load one collection by ID. */
export function listAdminTvCollections(profileContext = captureAdminTvAuthority()) {
  return everyPage<AdminTvCollection>(
    (cursor) =>
      v2("GET /api/v2/admin/tv/collections", {
        query: { limit: 200, cursor, summary: true },
        profileContext,
      }),
    profileContext,
  );
}

/** A drop is relative to the list the admin saw, even if the server has changed since. */
export async function reorderAdminTvCollections(
  before: string[],
  after: string[],
  profileContext = captureAdminTvAuthority(),
) {
  const { body, etag } = await withETag("GET /api/v2/admin/tv/collection-order", {
    profileContext,
  });
  requireAdminAuthority(profileContext);
  const matches = (ids: string[]) =>
    ids.length === body.collection_ids.length &&
    ids.every((id, i) => id === body.collection_ids[i]);
  if (matches(after)) return true;
  if (!matches(before)) return false;
  await v2("PUT /api/v2/admin/tv/collection-order", {
    body: { collection_ids: after },
    headers: { "If-Match": etag },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return true;
}

export async function getAdminTvCollection(
  id: string,
  profileContext = captureAdminTvAuthority(),
): Promise<Guarded<AdminTvCollection>> {
  requireAdminAuthority(profileContext);
  const { body, etag } = await withETag("GET /api/v2/admin/tv/collections/{collection_id}", {
    path: { collection_id: id },
    profileContext,
  });
  requireAdminAuthority(profileContext);
  return { value: body, etag, profileContext };
}

/**
 * Creates a collection: an empty one; with `follows`, one linked to a live
 * source's group, whose channels are the group's switched-on channels at
 * every read; or with `from_group`, an ordinary one that starts with them.
 */
export async function createAdminTvCollection(
  body: AdminTvCollectionCreateBody,
  profileContext = captureAdminTvAuthority(),
): Promise<AdminTvCollection> {
  requireAdminAuthority(profileContext);
  const collection = await v2("POST /api/v2/admin/tv/collections", {
    body,
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return collection;
}

export async function updateAdminTvCollection(
  editor: Guarded<AdminTvCollection>,
  body: AdminTvCollectionBody,
): Promise<Guarded<AdminTvCollection>> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  const result = await withETag("PATCH /api/v2/admin/tv/collections/{collection_id}", {
    path: { collection_id: editor.value.id },
    body,
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return { value: result.body, etag: result.etag, profileContext };
}

/** Replaces the collection's whole channel list, in the order given. */
export async function replaceAdminTvCollectionChannels(
  editor: Guarded<AdminTvCollection>,
  channelIds: string[],
): Promise<Guarded<AdminTvCollection>> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  const result = await withETag("PUT /api/v2/admin/tv/collections/{collection_id}/channels", {
    path: { collection_id: editor.value.id },
    body: { channel_ids: channelIds },
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return { value: result.body, etag: result.etag, profileContext };
}

/**
 * Replaces everything the collection holds in one write: its own channels in
 * the order given, the source groups it keeps in sync, and the channels left
 * out of those groups.
 */
export async function replaceAdminTvCollectionContents(
  editor: Guarded<AdminTvCollection>,
  contents: Schemas["AdminTVCollectionContentsBody"],
): Promise<Guarded<AdminTvCollection>> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  const result = await withETag("PUT /api/v2/admin/tv/collections/{collection_id}/contents", {
    path: { collection_id: editor.value.id },
    body: contents,
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return { value: result.body, etag: result.etag, profileContext };
}

export async function deleteAdminTvCollection(editor: Guarded<AdminTvCollection>) {
  requireAdminAuthority(editor.profileContext);
  await v2("DELETE /api/v2/admin/tv/collections/{collection_id}", {
    path: { collection_id: editor.value.id },
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext: editor.profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(editor.profileContext);
}

// --- Grants from the collection ---------------------------------------------

/** Every profile the collection is granted to, with its account and whether it is a child's. */
export async function listAdminTvCollectionProfiles(
  collectionId: string,
  profileContext = captureAdminTvAuthority(),
): Promise<AdminTvGrantedProfile[]> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/collections/{collection_id}/profiles", {
    path: { collection_id: collectionId },
    profileContext,
  });
  requireAdminAuthority(profileContext);
  return body.profiles;
}

/**
 * Replaces the set of profiles the collection is granted to, in one
 * transaction. A profile left out loses this collection and keeps its others.
 */
export async function replaceAdminTvCollectionProfiles(
  collectionId: string,
  profiles: AdminTvProfileRef[],
  profileContext = captureAdminTvAuthority(),
): Promise<AdminTvGrantedProfile[]> {
  requireAdminAuthority(profileContext);
  const body = await v2("PUT /api/v2/admin/tv/collections/{collection_id}/profiles", {
    path: { collection_id: collectionId },
    body: { profiles },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return body.profiles;
}
