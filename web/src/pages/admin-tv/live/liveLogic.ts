/**
 * The parts of the live source pages that are not drawing: what the server
 * is asked for a search and a filter, what a switch sends, what a form writes, and
 * how a refresh job is followed.
 */
import type {
  AdminTvGuideSource,
  AdminTvGuideSourceBody,
  AdminTvJob,
  AdminTvPlaylistConfig,
  AdminTvSource,
  AdminTvSourceChannel,
  AdminTvSourceChannelQuery,
  AdminTvSourceChannelSwitch,
  AdminTvSourcePatch,
} from "@/api/v2/adminTvLive";

// --- A source's channel list -------------------------------------------------

export type SourceChannelState =
  | "all"
  | "on"
  | "off"
  | "withGuide"
  | "noGuide"
  | "byName"
  | "sharedGuide"
  | "gone"
  | "unplayable";
export const SOURCE_CHANNEL_STATES: readonly SourceChannelState[] = [
  "all",
  "on",
  "off",
  "withGuide",
  "noGuide",
  "byName",
  "sharedGuide",
  "gone",
  "unplayable",
];

/** Whether a channel shows programs from a guide source, not only placeholders. */
export const hasGuide = (channel: AdminTvSourceChannel) =>
  channel.guide.match === "override" ||
  channel.guide.match === "guide_id" ||
  channel.guide.match === "name";

const STATE_QUERY: Record<SourceChannelState, AdminTvSourceChannelQuery> = {
  all: {},
  on: { enabled: true },
  off: { enabled: false },
  withGuide: { matched: true },
  noGuide: { matched: false },
  byName: { match: "name" },
  sharedGuide: { match: "shared_guide_id" },
  gone: { present: false },
  unplayable: { playable: false },
};

/** What the server is asked for: the channels of one state, search and group (null for all). */
export function sourceChannelQuery(
  state: SourceChannelState,
  search: string,
  group: string | null,
): AdminTvSourceChannelQuery {
  return {
    ...STATE_QUERY[state],
    ...(search ? { q: search } : {}),
    ...(group !== null ? { group } : {}),
  };
}

/** The most channel ids one switch names (switchAdminTVSourceChannels). */
const TV_SWITCH_ID_LIMIT = 10_000;

/** Turning the channels `ids` on or off, as the switches to send. */
export function switchEdits(
  ids: readonly string[],
  enabled: boolean,
): AdminTvSourceChannelSwitch[] {
  const edits: AdminTvSourceChannelSwitch[] = [];
  for (let from = 0; from < ids.length; from += TV_SWITCH_ID_LIMIT)
    edits.push({ enabled, channel_ids: ids.slice(from, from + TV_SWITCH_ID_LIMIT) });
  return edits;
}

// --- Addresses ---------------------------------------------------------------

/**
 * The address part of a form. An address is write-only: the form never has
 * the stored one. `keep` sends nothing, so the stored address, its headers
 * and its private-network switch stay; `url` and `file` replace all three.
 */
export interface AddressDraft {
  mode: "keep" | "url" | "file";
  value: string;
  allowPrivate: boolean;
  /** Request headers, one `Name: value` a line. */
  headers: string;
}

export const emptyAddress = (mode: AddressDraft["mode"]): AddressDraft => ({
  mode,
  value: "",
  allowPrivate: false,
  headers: "",
});

/** The headers of a draft, or the 1-based number of the first line that is not `Name: value`. */
export function parseHeaders(text: string): { headers: Record<string, string> } | { line: number } {
  const headers: Record<string, string> = {};
  const lines = text.split("\n");
  for (let index = 0; index < lines.length; index++) {
    const line = lines[index]!.trim();
    if (!line) continue;
    const colon = line.indexOf(":");
    const name = line.slice(0, colon).trim();
    const value = line.slice(colon + 1).trim();
    if (colon < 1 || !/^[!#$%&'*+.^_`|~0-9A-Za-z-]+$/.test(name) || !value)
      return { line: index + 1 };
    headers[name] = value;
  }
  return { headers };
}

export type AddressProblem =
  | "empty"
  | "notWeb"
  | "malformed"
  | "userInfo"
  | "filePath"
  | { headerLine: number };

/** What is wrong with an address draft before it is sent, if anything. */
export function addressProblem(draft: AddressDraft): AddressProblem | null {
  if (draft.mode === "keep") return null;
  const value = draft.value.trim();
  if (!value) return "empty";
  if (draft.mode === "file") {
    // A path inside the import directory: relative, and never climbing out.
    return value.startsWith("/") || value.split(/[\\/]/).includes("..") ? "filePath" : null;
  }
  if (!/^https?:\/\/[^\s/]+/i.test(value)) return "notWeb";
  // The server refuses a user name or password before the host.
  if (/^https?:\/\/[^/?#]*@/i.test(value)) return "userInfo";
  if (!URL.canParse(value)) return "malformed";
  const parsed = parseHeaders(draft.headers);
  return "line" in parsed ? { headerLine: parsed.line } : null;
}

/** What an address draft sends; nothing for `keep`. */
export function addressBody(draft: AddressDraft): AdminTvPlaylistConfig | undefined {
  if (draft.mode === "keep") return undefined;
  const value = draft.value.trim();
  // A file is not fetched, so it has no headers; the streams it lists may
  // still be on a private network.
  if (draft.mode === "file")
    return { file: value, ...(draft.allowPrivate ? { allow_private: true } : {}) };
  const parsed = parseHeaders(draft.headers);
  const headers = "headers" in parsed ? parsed.headers : {};
  return {
    url: value,
    ...(draft.allowPrivate ? { allow_private: true } : {}),
    ...(Object.keys(headers).length > 0 ? { headers } : {}),
  };
}

// --- Source and guide source forms ------------------------------------------

/** How often a lineup or a guide is read again; 0 is only when asked. */
export const REFRESH_CHOICES = [0, 900, 3600, 21600, 43200, 86400, 604800] as const;

export interface SourceDetails {
  name: string;
  streamLimit: string;
  refreshSeconds: number;
  numberMode: AdminTvSource["number_mode"];
  /** The first number list order gives, as typed. */
  numberStart: string;
  /** What a refresh does with a channel listed for the first time. */
  newChannels: AdminTvSource["new_channels"];
  /** The groups whose new channels arrive turned on, in code point order. */
  followedGroups: string[];
  /** The days a channel the source stopped listing is kept, as typed. */
  removeDays: string;
  /** Whether refreshes that shrink the source are applied, not held. */
  changesHeavily: boolean;
  /** Whether the server works out the kind of a program its guide does not state. */
  inferKinds: boolean;
}

/** Each text once, in code point order. */
const sortedOnce = (texts: readonly string[]) =>
  [...new Set(texts)].sort((a, b) => (a < b ? -1 : a > b ? 1 : 0));

/** Groups as the server keeps them: each once, in code point order. */
export const followedOf = sortedOnce;

export const sourceDetailsOf = (source: AdminTvSource): SourceDetails => ({
  name: source.name,
  streamLimit: String(source.stream_limit),
  refreshSeconds: source.refresh_interval_seconds,
  numberMode: source.number_mode,
  numberStart: String(source.number_start),
  newChannels: source.new_channels,
  followedGroups: followedOf(source.followed_groups),
  removeDays: String(source.remove_unlisted_after_days),
  changesHeavily: source.changes_heavily,
  inferKinds: source.infer_program_kinds,
});

/** The most days a source keeps a channel it stopped listing. */
const MAX_REMOVE_DAYS = 365;

/** Removal days as typed: a whole number from 0 to `MAX_REMOVE_DAYS`, or null. */
export function removeDaysOf(text: string): number | null {
  const trimmed = text.trim();
  if (!/^\d{1,3}$/.test(trimmed)) return null;
  const days = Number(trimmed);
  return days <= MAX_REMOVE_DAYS ? days : null;
}

/**
 * The days left before a channel the source no longer lists is removed, as
 * the server counts them (time the source is on and refreshing
 * successfully): whole days, rounded up; 0 when they are up; null for a
 * channel listed now.
 */
export function daysUntilRemoved(removalInSeconds: number | undefined): number | null {
  if (removalInSeconds === undefined) return null;
  return removalInSeconds <= 0 ? 0 : Math.ceil(removalInSeconds / 86_400);
}

/**
 * The groups a save turns on the channels of: those followed after it that
 * were not before, while new channels follow groups. Every followed group
 * is new when the save turns following groups on.
 */
export function newlyFollowed(details: SourceDetails, stored: AdminTvSource): string[] {
  if (details.newChannels !== "groups") return [];
  const had = stored.new_channels === "groups" ? stored.followed_groups : [];
  return details.followedGroups.filter((group) => !had.includes(group));
}

/** The largest first number a source in list order may have. */
const MAX_NUMBER_START = 1_000_000;

/** A first number as typed: a whole number from 1 to `MAX_NUMBER_START`, or null. */
export function numberStartOf(text: string): number | null {
  const trimmed = text.trim();
  if (!/^\d{1,7}$/.test(trimmed)) return null;
  const start = Number(trimmed);
  return start >= 1 && start <= MAX_NUMBER_START ? start : null;
}

/** The most streams a source may be given at once. */
const MAX_STREAM_LIMIT = 16;

/** A stream limit as typed: a whole number from 1 to `MAX_STREAM_LIMIT`, or null. */
export function streamLimitOf(text: string): number | null {
  const trimmed = text.trim();
  if (!/^\d{1,4}$/.test(trimmed)) return null;
  const limit = Number(trimmed);
  return limit >= 1 && limit <= MAX_STREAM_LIMIT ? limit : null;
}

/** How many groups a source may follow, as the server bounds them. */
export const MAX_FOLLOWED_GROUPS = 500;

/** What changed of a source's details, with a new address when one was typed. */
export function sourcePatch(
  details: SourceDetails,
  stored: AdminTvSource,
  address: AddressDraft,
): AdminTvSourcePatch {
  const patch: AdminTvSourcePatch = {};
  const name = details.name.trim();
  if (name !== stored.name) patch.name = name;
  if (details.refreshSeconds !== stored.refresh_interval_seconds)
    patch.refresh_interval_seconds = details.refreshSeconds;
  if (details.numberMode !== stored.number_mode) patch.number_mode = details.numberMode;
  if (details.newChannels !== stored.new_channels) patch.new_channels = details.newChannels;
  // Followed groups are shown, and sent, only while new channels follow groups.
  const followed = followedOf(details.followedGroups);
  if (
    details.newChannels === "groups" &&
    JSON.stringify(followed) !== JSON.stringify(followedOf(stored.followed_groups))
  )
    patch.followed_groups = followed;
  const days = removeDaysOf(details.removeDays);
  if (days !== null && days !== stored.remove_unlisted_after_days)
    patch.remove_unlisted_after_days = days;
  if (details.changesHeavily !== stored.changes_heavily)
    patch.changes_heavily = details.changesHeavily;
  if (details.inferKinds !== stored.infer_program_kinds)
    patch.infer_program_kinds = details.inferKinds;
  // The first number matters in list order alone; a new one numbers again.
  const start = numberStartOf(details.numberStart);
  if (details.numberMode === "list_order" && start !== null && start !== stored.number_start)
    patch.number_start = start;
  // A tuner's limit is its tuner count, read from the device.
  const limit = streamLimitOf(details.streamLimit);
  if (stored.kind === "playlist" && limit !== null && limit !== stored.stream_limit)
    patch.stream_limit = limit;
  const config = addressBody(address);
  if (config) {
    if (stored.kind === "playlist") patch.playlist = config;
    else if (config.url) patch.tuner = { base_url: config.url };
  }
  return patch;
}

/** The ids of the sources a guide is limited to, in one order: how they were ticked is no change. */
export const scopeIdsOf = sortedOnce;

/**
 * The sources a guide serves: the ids it is limited to, or null for all of
 * them. A server from before guides could be limited says neither.
 */
export const guideScopeOf = (
  guide: Partial<Pick<AdminTvGuideSource, "scope" | "source_ids">>,
): string[] | null => (guide.scope === "sources" ? scopeIdsOf(guide.source_ids ?? []) : null);

/** Whether every source a guide was limited to is gone. */
export const servesNoSource = (guide: AdminTvGuideSource) => guideScopeOf(guide)?.length === 0;

/** The guides that serve a source; all of them for a source that is not known. */
export const guidesServing = (
  guides: readonly AdminTvGuideSource[],
  sourceId: string | undefined,
) =>
  guides.filter(
    (guide) => sourceId === undefined || (guideScopeOf(guide)?.includes(sourceId) ?? true),
  );

/**
 * The guides a channel can be given a guide channel of: those that are on and
 * serve its source, and the one it was given by hand, wherever that serves.
 */
export const guidesForChannel = (
  guides: readonly AdminTvGuideSource[],
  sourceId: string | undefined,
  channel: AdminTvSourceChannel,
) => {
  const serving = new Set(guidesServing(guides, sourceId));
  return guides.filter(
    (guide) => guide.enabled && (serving.has(guide) || isOverrideGuide(channel, guide)),
  );
};

/** Whether an administrator mapped the channel to this guide by hand. */
export const isOverrideGuide = (channel: AdminTvSourceChannel, guide: AdminTvGuideSource) =>
  channel.guide.match === "override" && channel.guide.guide_source_id === guide.id;

export interface GuideSourceDetails {
  name: string;
  refreshSeconds: number;
  /** The ids of the sources it serves; null for all of them. */
  scope: string[] | null;
}

export const guideSourceDetailsOf = (source: AdminTvGuideSource): GuideSourceDetails => ({
  name: source.name,
  refreshSeconds: source.refresh_interval_seconds,
  scope: guideScopeOf(source),
});

/** What a guide's sources are sent as. */
export const guideScopeBody = (
  scope: readonly string[] | null,
): Pick<AdminTvGuideSourceBody, "scope" | "source_ids"> =>
  scope ? { scope: "sources", source_ids: scopeIdsOf(scope) } : { scope: "all" };

export function guideSourcePatch(
  details: GuideSourceDetails,
  stored: AdminTvGuideSource,
  address: AddressDraft,
): AdminTvGuideSourceBody {
  const patch: AdminTvGuideSourceBody = {};
  const name = details.name.trim();
  if (name !== stored.name) patch.name = name;
  if (details.refreshSeconds !== stored.refresh_interval_seconds)
    patch.refresh_interval_seconds = details.refreshSeconds;
  // Left out unless it changed: a guide whose sources are all gone can still be renamed.
  if (
    JSON.stringify(details.scope && scopeIdsOf(details.scope)) !==
    JSON.stringify(guideScopeOf(stored))
  )
    Object.assign(patch, guideScopeBody(details.scope));
  return { ...patch, ...addressBody(address) };
}

// --- Refresh jobs ------------------------------------------------------------

export const jobRunning = (job: AdminTvJob) => job.state === "queued" || job.state === "running";

/** How long between two reads of a running job. */
export const JOB_POLL_MS = 1500;
/** How long a job is followed before the page stops asking. */
export const JOB_GIVE_UP_MS = 10 * 60 * 1000;

/**
 * A job that was still queued or running when the page stopped following it.
 * Its result is not known; it is not a failure.
 */
export class JobStillRunning extends Error {
  readonly job: AdminTvJob;
  constructor(job: AdminTvJob) {
    super("The job is still running.");
    this.name = "JobStillRunning";
    this.job = job;
  }
}

/**
 * Follows a job until it ends. Resolves the finished job, or `null` when the
 * server stops knowing the job: that is "unknown", not "failed", and the
 * caller reads the source again to learn what happened. A read that fails for
 * another reason is tried again, a few times, before it is given up. A job
 * still running after `JOB_GIVE_UP_MS` throws `JobStillRunning`.
 */
export async function followJob(
  first: AdminTvJob,
  read: (id: string, signal: AbortSignal) => Promise<AdminTvJob | null>,
  options: {
    signal: AbortSignal;
    onUpdate?: (job: AdminTvJob) => void;
    wait?: (ms: number, signal: AbortSignal) => Promise<void>;
    now?: () => number;
  },
): Promise<AdminTvJob | null> {
  const { signal, onUpdate, wait = sleep, now = Date.now } = options;
  const started = now();
  let job = first;
  let failures = 0;
  while (jobRunning(job)) {
    if (now() - started >= JOB_GIVE_UP_MS) throw new JobStillRunning(job);
    await wait(JOB_POLL_MS, signal);
    signal.throwIfAborted();
    let next: AdminTvJob | null;
    try {
      next = await read(job.id, signal);
      failures = 0;
    } catch (error) {
      signal.throwIfAborted();
      if (++failures >= 4) throw error;
      continue;
    }
    if (next === null) return null;
    job = next;
    onUpdate?.(job);
  }
  return job;
}

function sleep(ms: number, signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    const timer = setTimeout(done, ms);
    function done() {
      signal.removeEventListener("abort", stop);
      resolve();
    }
    function stop() {
      clearTimeout(timer);
      reject(signal.reason instanceof Error ? signal.reason : new DOMException("", "AbortError"));
    }
    signal.addEventListener("abort", stop, { once: true });
  });
}

/** The source already read from the file a draft names. A web address is asked of the server. */
export function sourceOfFile<Added extends { address_file?: string }>(
  draft: Pick<AddressDraft, "mode" | "value">,
  added: readonly Added[],
): Added | undefined {
  const file = draft.value.trim().replace(/^\.\//, "");
  return draft.mode === "file" && file ? added.find((row) => row.address_file === file) : undefined;
}
