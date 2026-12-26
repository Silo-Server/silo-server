/**
 * The admin side of live channels: the sources channels are ingested from
 * (network tuners and playlist sources), the guide sources their programs
 * come from, the mapping between the two, the refresh jobs, and what is
 * being watched now.
 *
 * No answer carries an address: a source says `config_present`. An address
 * is only ever sent, and sending one replaces the stored one whole.
 */
import {
  captureAdminAuthority,
  requireAdminAuthority,
  type AdminAuthority,
} from "./adminAuthority";
import type { Guarded } from "./adminTv";
import { requiredETag, withETag } from "./etag";
import { isNotFoundProblem, v2 } from "./request";
import type { components } from "./schema";

type Schemas = components["schemas"];

export type AdminTvSource = Schemas["AdminTVSource"];
export type AdminTvSourceCreate = Schemas["AdminTVSourceCreate"];
export type AdminTvSourcePatch = Schemas["AdminTVSourcePatch"];
export type AdminTvSourceTest = Schemas["AdminTVSourceTest"];
export type AdminTvSourceTestResult = Schemas["AdminTVSourceTestResult"];
export type AdminTvSourceChannel = Schemas["AdminTVSourceChannel"];
export type AdminTvSourceGroup = Schemas["AdminTVSourceGroup"];
export type AdminTvSourceChannelSwitch = Schemas["AdminTVSourceChannelSwitch"];
export type AdminTvSourceChannelSwitchResult = Schemas["AdminTVSourceChannelSwitchResult"];
export type AdminTvPlaylistConfig = Schemas["AdminTVPlaylistConfig"];
export type AdminTvDiscoveredTuner = Schemas["AdminTVDiscoveredTuner"];
export type AdminTvGuideSource = Schemas["AdminTVGuideSource"];
export type AdminTvGuideSourceBody = Schemas["AdminTVGuideSourceBody"];
export type AdminTvGuideSuggestion = Schemas["AdminTVGuideSuggestion"];
export type AdminTvGuideMapping = Schemas["AdminTVGuideMapping"];
export type AdminTvChannelGuideBody = Schemas["AdminTVChannelGuideBody"];
export type AdminTvJob = Schemas["AdminTVJob"];
export type AdminTvStreams = Schemas["AdminTVStreams"];
export type AdminTvIngest = Schemas["AdminTVIngest"];
export type AdminTvLiveViewer = Schemas["AdminTVLiveViewer"];
export type AdminTvFailure = NonNullable<AdminTvJob["failure"]>;
export type AdminTvRejectReason = Schemas["AdminTVReasonCount"]["reason"];

const guarded = <T extends { etag: string }>(
  value: T,
  profileContext: AdminAuthority,
): Guarded<T> => ({ value, etag: value.etag, profileContext });

// --- Sources ----------------------------------------------------------------

export async function listAdminTvSources(profileContext = captureAdminAuthority()) {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/sources", { profileContext });
  requireAdminAuthority(profileContext);
  return body.items;
}

export async function getAdminTvSource(
  id: string,
  profileContext = captureAdminAuthority(),
): Promise<Guarded<AdminTvSource>> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/sources/{source_id}", {
    path: { source_id: id },
    profileContext,
  });
  requireAdminAuthority(profileContext);
  return guarded(body, profileContext);
}

/** A new source. It is created turned off. */
export async function createAdminTvSource(
  body: AdminTvSourceCreate,
  profileContext = captureAdminAuthority(),
): Promise<AdminTvSource> {
  requireAdminAuthority(profileContext);
  const { body: created } = await withETag("POST /api/v2/admin/tv/sources", {
    body,
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return created;
}

export async function updateAdminTvSource(
  editor: Guarded<AdminTvSource>,
  patch: AdminTvSourcePatch,
): Promise<Guarded<AdminTvSource>> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  const { body } = await withETag("PATCH /api/v2/admin/tv/sources/{source_id}", {
    path: { source_id: editor.value.id },
    body: patch,
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return guarded(body, profileContext);
}

export async function deleteAdminTvSource(editor: Guarded<AdminTvSource>): Promise<void> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  await v2("DELETE /api/v2/admin/tv/sources/{source_id}", {
    path: { source_id: editor.value.id },
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
}

/** Tries a source that is not stored yet: what it answers, and how many channels it lists. */
export async function testAdminTvSourceDraft(
  body: AdminTvSourceTest,
  profileContext = captureAdminAuthority(),
): Promise<AdminTvSourceTestResult> {
  requireAdminAuthority(profileContext);
  const result = await v2("POST /api/v2/admin/tv/sources/test", {
    body,
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return result;
}

/**
 * How many channels the source no longer lists a removal window of `days`
 * would make due: those it would remove by its second successful refresh
 * from now. Asked before saving a lower window.
 */
export async function getAdminTvSourceRemovalDue(
  id: string,
  days: number,
  profileContext = captureAdminAuthority(),
): Promise<number> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/sources/{source_id}/removal-due", {
    path: { source_id: id },
    query: { remove_unlisted_after_days: days },
    profileContext,
  });
  requireAdminAuthority(profileContext);
  return body.removal_due_count;
}

/** Tries a stored source with the address the server holds for it. */
export async function testAdminTvSource(
  id: string,
  profileContext = captureAdminAuthority(),
): Promise<AdminTvSourceTestResult> {
  requireAdminAuthority(profileContext);
  const result = await v2("POST /api/v2/admin/tv/sources/{source_id}/test", {
    path: { source_id: id },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return result;
}

/**
 * Queues a read of the source's lineup and answers its job at once. With
 * `force`, what it reads is applied even when it would mark most of the
 * source's channels absent (a held refresh), and the server records it.
 */
export async function refreshAdminTvSource(
  id: string,
  profileContext = captureAdminAuthority(),
  force = false,
): Promise<AdminTvJob> {
  requireAdminAuthority(profileContext);
  const job = await v2("POST /api/v2/admin/tv/sources/{source_id}/refresh", {
    path: { source_id: id },
    ...(force ? { query: { force: true } } : {}),
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return job;
}

/** The id of the source, or guide source, read from this very address already; undefined when none is. */
export async function lookupAdminTvAddress(
  of: "source" | "guide",
  url: string,
  signal?: AbortSignal,
  profileContext = captureAdminAuthority(),
): Promise<string | undefined> {
  requireAdminAuthority(profileContext);
  const options = { body: { url }, profileContext, retryAuthentication: false, signal } as const;
  const match =
    of === "guide"
      ? await v2("POST /api/v2/admin/tv/guide-sources/lookup", options)
      : await v2("POST /api/v2/admin/tv/sources/lookup", options);
  requireAdminAuthority(profileContext);
  return match.id;
}

/** The tuners that answer on the server's network. */
export async function discoverAdminTvTuners(
  profileContext = captureAdminAuthority(),
): Promise<AdminTvDiscoveredTuner[]> {
  requireAdminAuthority(profileContext);
  const body = await v2("POST /api/v2/admin/tv/sources/tuner/discover", {
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return body.items;
}

/** What narrows a page of a source's channels; the server filters, searches and pages. */
export interface AdminTvSourceChannelQuery {
  channel_id?: string;
  limit?: number;
  cursor?: string;
  group?: string;
  enabled?: boolean;
  present?: boolean;
  /** Channels a guide maps (true), or those none does (false). */
  matched?: boolean;
  /** Channels with this match alone. */
  match?: AdminTvGuideMapping["match"];
  /** Channels that can be played (true), or those that cannot (false). */
  playable?: boolean;
  q?: string;
}

const flag = (value: boolean | undefined) =>
  value === undefined ? undefined : value ? "true" : "false";

/**
 * One page of a source's channels, the ones it no longer lists included. A
 * source has no bound on its channels, so a page is read at a time; the
 * cursor of the next is sent with the same filters.
 */
export async function listAdminTvSourceChannelPage(
  id: string,
  query: AdminTvSourceChannelQuery,
  profileContext = captureAdminAuthority(),
  signal?: AbortSignal,
): Promise<{ items: AdminTvSourceChannel[]; nextCursor?: string; matching?: number }> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/sources/{source_id}/channels", {
    path: { source_id: id },
    query: {
      ...(query.limit ? { limit: query.limit } : {}),
      ...(query.channel_id ? { channel_id: query.channel_id } : {}),
      ...(query.group !== undefined ? { group: query.group } : {}),
      ...(query.enabled !== undefined ? { enabled: flag(query.enabled) } : {}),
      ...(query.present !== undefined ? { present: flag(query.present) } : {}),
      ...(query.matched !== undefined ? { matched: flag(query.matched) } : {}),
      ...(query.match ? { match: query.match } : {}),
      ...(query.playable !== undefined ? { playable: flag(query.playable) } : {}),
      ...(query.q ? { q: query.q } : {}),
      ...(query.cursor ? { cursor: query.cursor } : {}),
    },
    profileContext,
    signal,
  });
  requireAdminAuthority(profileContext);
  return {
    items: body.items,
    nextCursor: body.page?.has_more ? (body.page.next_cursor ?? undefined) : undefined,
    // How many the filters keep in all, with the first page.
    matching: body.matching,
  };
}

export const TV_SOURCE_GROUP_PAGE = 50;

/** Read one page of groups. The cursor belongs to the search that produced it. */
export async function listAdminTvSourceGroups(
  id: string,
  query: { q?: string; cursor?: string; limit?: number },
  profileContext = captureAdminAuthority(),
  signal?: AbortSignal,
) {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/sources/{source_id}/groups", {
    path: { source_id: id },
    query: {
      limit: query.limit ?? TV_SOURCE_GROUP_PAGE,
      ...(query.q ? { q: query.q } : {}),
      ...(query.cursor ? { cursor: query.cursor } : {}),
    },
    profileContext,
    signal,
  });
  requireAdminAuthority(profileContext);
  const nextCursor = body.page?.has_more ? (body.page.next_cursor ?? undefined) : undefined;
  if (body.page?.has_more && (!nextCursor || nextCursor === query.cursor))
    throw new Error("Invalid source group pagination.");
  return { items: body.items, nextCursor };
}

/** Counts for the named groups only. A group that has disappeared is absent. */
export async function lookupAdminTvSourceGroups(
  id: string,
  groups: string[],
  profileContext = captureAdminAuthority(),
  signal?: AbortSignal,
) {
  requireAdminAuthority(profileContext);
  const body = await v2("POST /api/v2/admin/tv/sources/{source_id}/groups/lookup", {
    path: { source_id: id },
    body: { groups },
    profileContext,
    signal,
  });
  requireAdminAuthority(profileContext);
  return body.groups;
}

/** Turns a whole source, what a filter of its channels keeps, or some channels on or off, in one write. */
export async function switchAdminTvSourceChannels(
  id: string,
  body: AdminTvSourceChannelSwitch,
  profileContext = captureAdminAuthority(),
): Promise<AdminTvSourceChannelSwitchResult> {
  requireAdminAuthority(profileContext);
  const result = await v2("POST /api/v2/admin/tv/sources/{source_id}/channels/switch", {
    path: { source_id: id },
    body,
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return result;
}

// --- Guide sources ----------------------------------------------------------

export async function listAdminTvGuideSources(profileContext = captureAdminAuthority()) {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/guide-sources", { profileContext });
  requireAdminAuthority(profileContext);
  return body.items;
}

export async function getAdminTvGuideSource(
  id: string,
  profileContext = captureAdminAuthority(),
): Promise<Guarded<AdminTvGuideSource>> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/guide-sources/{guide_source_id}", {
    path: { guide_source_id: id },
    profileContext,
  });
  requireAdminAuthority(profileContext);
  return guarded(body, profileContext);
}

/** A new guide source. It is created turned off. */
export async function createAdminTvGuideSource(
  body: AdminTvGuideSourceBody,
  profileContext = captureAdminAuthority(),
): Promise<AdminTvGuideSource> {
  requireAdminAuthority(profileContext);
  const { body: created } = await withETag("POST /api/v2/admin/tv/guide-sources", {
    body,
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return created;
}

export async function updateAdminTvGuideSource(
  editor: Guarded<AdminTvGuideSource>,
  patch: AdminTvGuideSourceBody,
): Promise<Guarded<AdminTvGuideSource>> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  const { body } = await withETag("PATCH /api/v2/admin/tv/guide-sources/{guide_source_id}", {
    path: { guide_source_id: editor.value.id },
    body: patch,
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return guarded(body, profileContext);
}

export async function deleteAdminTvGuideSource(editor: Guarded<AdminTvGuideSource>): Promise<void> {
  const { profileContext } = editor;
  requireAdminAuthority(profileContext);
  await v2("DELETE /api/v2/admin/tv/guide-sources/{guide_source_id}", {
    path: { guide_source_id: editor.value.id },
    headers: { "If-Match": requiredETag(editor.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
}

/**
 * Queues a read of the guide source and answers its job at once. With
 * `force`, what it reads is published even when it would drop most of the
 * guide (a held refresh), and the server records it.
 */
export async function refreshAdminTvGuideSource(
  id: string,
  profileContext = captureAdminAuthority(),
  force = false,
): Promise<AdminTvJob> {
  requireAdminAuthority(profileContext);
  const job = await v2("POST /api/v2/admin/tv/guide-sources/{guide_source_id}/refresh", {
    path: { guide_source_id: id },
    ...(force ? { query: { force: true } } : {}),
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return job;
}

/** The most guide channels one page carries. */
const TV_GUIDE_CHANNEL_PAGE = 100;

/** One page of the channels a guide source's document names, kept to those holding `q`. */
export async function listAdminTvGuideChannels(
  id: string,
  query: { q?: string; cursor?: string },
  profileContext = captureAdminAuthority(),
  signal?: AbortSignal,
) {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/guide-sources/{guide_source_id}/channels", {
    path: { guide_source_id: id },
    query: {
      limit: TV_GUIDE_CHANNEL_PAGE,
      ...(query.q ? { q: query.q } : {}),
      ...(query.cursor ? { cursor: query.cursor } : {}),
    },
    profileContext,
    signal,
  });
  requireAdminAuthority(profileContext);
  return {
    items: body.items,
    nextCursor: body.page?.has_more ? (body.page.next_cursor ?? undefined) : undefined,
  };
}

/** How many guide channels a channel is offered at once. */
const TV_GUIDE_SUGGESTIONS = 8;

/**
 * The guide channels that could be a live channel's own, best first: the one
 * its guide id names, then those with its name, then those whose names resemble
 * it as automatic matching judges; last, a guide id shared with other channels,
 * shown and not offered. `partial` says a guide was too large to compare its
 * names. An offer only: nothing is mapped until one is picked with
 * putAdminTvChannelGuide.
 */
export async function listAdminTvGuideSuggestions(
  channelId: string,
  profileContext = captureAdminAuthority(),
  signal?: AbortSignal,
) {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/channels/{channel_id}/guide-suggestions", {
    path: { channel_id: channelId },
    query: { limit: TV_GUIDE_SUGGESTIONS },
    profileContext,
    signal,
  });
  requireAdminAuthority(profileContext);
  return body;
}

/** Sets where one live channel's guide comes from, under the channel's own validator. */
export async function putAdminTvChannelGuide(
  channel: Pick<AdminTvSourceChannel, "channel_id" | "etag">,
  body: AdminTvChannelGuideBody,
  profileContext = captureAdminAuthority(),
): Promise<AdminTvSourceChannel> {
  requireAdminAuthority(profileContext);
  const written = await v2("PUT /api/v2/admin/tv/channels/{channel_id}/guide", {
    path: { channel_id: channel.channel_id },
    body,
    headers: { "If-Match": requiredETag(channel.etag) },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
  return written;
}

// --- Jobs and streams -------------------------------------------------------

/**
 * A refresh job, or `null` when the server does not know it. Unknown is not
 * failed: a finished job is kept for an hour, and another server of the
 * deployment may hold it. The caller stops asking and reads the source again.
 */
export async function getAdminTvJob(
  id: string,
  profileContext = captureAdminAuthority(),
  signal?: AbortSignal,
): Promise<AdminTvJob | null> {
  requireAdminAuthority(profileContext);
  try {
    const job = await v2("GET /api/v2/admin/tv/jobs/{job_id}", {
      path: { job_id: id },
      profileContext,
      signal,
    });
    requireAdminAuthority(profileContext);
    return job;
  } catch (error) {
    if (isNotFoundProblem(error)) return null;
    throw error;
  }
}

/** What is being ingested and who is watching it, now. */
export async function listAdminTvStreams(
  profileContext = captureAdminAuthority(),
  signal?: AbortSignal,
): Promise<AdminTvStreams> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/streams", { profileContext, signal });
  requireAdminAuthority(profileContext);
  return body;
}

/**
 * Stops a stream now: the channel's ingest ends, starting or running, and so
 * does every viewer's session on it. Each viewer is told an administrator
 * stopped it. Resolves once the stream's place is free.
 */
export async function stopAdminTvStream(
  ingestId: string,
  profileContext = captureAdminAuthority(),
): Promise<void> {
  requireAdminAuthority(profileContext);
  await v2("POST /api/v2/admin/tv/streams/{ingest_id}/stop", {
    path: { ingest_id: ingestId },
    profileContext,
    retryAuthentication: false,
  });
  requireAdminAuthority(profileContext);
}

export type AdminTvPerformance = Schemas["AdminTVPerformance"];
export type AdminTvChannelPerformance = Schemas["AdminTVChannelPerformance"];

/** How live channels have arrived and played in the last days, the worst first. */
export async function getAdminTvPerformance(
  profileContext = captureAdminAuthority(),
  signal?: AbortSignal,
): Promise<AdminTvPerformance> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/live/performance", { profileContext, signal });
  requireAdminAuthority(profileContext);
  return body;
}

/** Sets how far behind live a channel's viewers start; null leaves it to the server. */
export async function putAdminTvChannelDelay(
  channelId: string,
  seconds: number | null,
  profileContext = captureAdminAuthority(),
): Promise<void> {
  requireAdminAuthority(profileContext);
  await v2("PUT /api/v2/admin/tv/channels/{channel_id}/delay", {
    path: { channel_id: channelId },
    body: { fixed_delay_seconds: seconds },
    profileContext,
  });
  requireAdminAuthority(profileContext);
}

export type AdminTvLiveInsights = Schemas["AdminTVLiveInsights"];
export type AdminTvLiveHistoryEntry = Schemas["AdminTVLiveHistoryEntry"];

/**
 * The window the live history is read for: the one every Insights tab reads,
 * resolved by the server in `tz`.
 */
export interface AdminTvLiveWindow {
  range: "7d" | "30d" | "90d" | "1y" | "all" | "custom";
  from_date?: string;
  to_date?: string;
  tz: string;
  user_id?: number;
}

function windowQuery(window: AdminTvLiveWindow) {
  return {
    range: window.range,
    tz: window.tz,
    ...(window.range === "custom" ? { from_date: window.from_date, to_date: window.to_date } : {}),
    ...(window.user_id ? { user_id: String(window.user_id) } : {}),
  };
}

/** Live TV in a window: totals, the channels watched most, methods, reasons, failures. */
export async function getAdminTvLiveInsights(
  window: AdminTvLiveWindow,
  profileContext = captureAdminAuthority(),
  signal?: AbortSignal,
): Promise<AdminTvLiveInsights> {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/live/insights", {
    profileContext,
    signal,
    query: windowQuery(window),
  });
  requireAdminAuthority(profileContext);
  return body;
}

/** One page of ended live sessions, newest first. */
export async function listAdminTvLiveHistory(
  window: AdminTvLiveWindow & { cursor?: string; limit?: number },
  profileContext = captureAdminAuthority(),
  signal?: AbortSignal,
) {
  requireAdminAuthority(profileContext);
  const body = await v2("GET /api/v2/admin/tv/live/history", {
    profileContext,
    signal,
    query: {
      ...windowQuery(window),
      limit: window.limit ?? 50,
      ...(window.cursor ? { cursor: window.cursor } : {}),
    },
  });
  requireAdminAuthority(profileContext);
  return body;
}
