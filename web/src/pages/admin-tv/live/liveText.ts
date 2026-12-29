import type {
  AdminTvFailure,
  AdminTvGuideMapping,
  AdminTvGuideSource,
  AdminTvRejectReason,
  AdminTvSource,
} from "@/api/v2/adminTvLive";
import { V2ProblemError } from "@/api/v2/request";
import { numberText, type MessageKey, type Translate } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatCount } from "@/lib/numberFormat";

import type { LoadedRecordText } from "../LoadedRecord";
import { guideScopeOf, type SourceDetails } from "./liveLogic";

/** What the pages of a channel source and of a guide source say while they load. */
export const SOURCE_LOAD_TEXT: LoadedRecordText = {
  notFoundTitle: "web.admin.tv.live.detail.notFoundTitle",
  notFoundDescription: "web.admin.tv.live.detail.notFoundDescription",
  all: "web.admin.tv.live.detail.all",
  loadFailedTitle: "web.admin.tv.live.detail.loadFailedTitle",
  loading: "common.loading",
};

/** Why a test or a refresh failed. A failure is a code; the server never sends an error's text. */
export const FAILURE_TEXT: Record<AdminTvFailure, MessageKey> = {
  unreachable: "web.admin.tv.live.failure.unreachable",
  timed_out: "web.admin.tv.live.failure.timedOut",
  download_timed_out: "web.admin.tv.live.failure.downloadTimedOut",
  denied: "web.admin.tv.live.failure.denied",
  blocked_address: "web.admin.tv.live.failure.blockedAddress",
  unsupported_format: "web.admin.tv.live.failure.unsupportedFormat",
  too_large: "web.admin.tv.live.failure.tooLarge",
  no_channels: "web.admin.tv.live.failure.noChannels",
  file_not_found: "web.admin.tv.live.failure.fileNotFound",
  store_failed: "web.admin.tv.live.failure.storeFailed",
};

/** Why an entry of a source's document is not a channel. A reason without a text is not shown. */
export const REJECT_TEXT: Partial<Record<AdminTvRejectReason, MessageKey>> = {
  no_address: "web.admin.tv.live.rejected.noAddress",
  unsupported_scheme: "web.admin.tv.live.rejected.unsupportedScheme",
  not_a_transport_stream: "web.admin.tv.live.rejected.notTransportStream",
  stored_file: "web.admin.tv.live.rejected.storedFile",
  duplicate: "web.admin.tv.live.rejected.duplicate",
  no_name: "web.admin.tv.live.rejected.noName",
};

export const STATUS_TEXT: Record<AdminTvSource["status"], MessageKey> = {
  never_refreshed: "web.admin.tv.live.status.neverRefreshed",
  ok: "web.admin.tv.live.status.ok",
  failed: "web.admin.tv.live.status.failed",
  held: "web.admin.tv.live.status.held",
};

/** What each setting of a live source is called. */
export const SOURCE_DETAIL_LABEL: Record<keyof SourceDetails, MessageKey> = {
  name: "web.admin.tv.live.field.name",
  streamLimit: "web.admin.tv.live.field.streamLimit",
  refreshSeconds: "web.admin.tv.live.field.refreshEvery",
  numberMode: "web.admin.tv.live.field.numbers",
  numberStart: "web.admin.tv.live.field.numberStart",
  newChannels: "web.admin.tv.live.field.newChannels",
  followedGroups: "web.admin.tv.live.field.followedGroups",
  removeDays: "web.admin.tv.live.field.removeUnlisted",
  changesHeavily: "web.admin.tv.live.field.changesHeavily",
  inferKinds: "web.admin.tv.live.field.inferKinds",
};

export const KIND_TEXT: Record<AdminTvSource["kind"], MessageKey> = {
  tuner: "web.admin.tv.live.kind.tuner",
  playlist: "web.admin.tv.live.kind.playlist",
};

const MATCH_TEXT: Record<AdminTvGuideMapping["match"], MessageKey> = {
  override: "web.admin.tv.live.match.override",
  guide_id: "web.admin.tv.live.match.guideId",
  name: "web.admin.tv.live.match.name",
  none: "web.admin.tv.live.match.none",
  shared_guide_id: "web.admin.tv.live.match.sharedGuideId",
  off: "web.admin.tv.live.match.off",
};

/** Why a channel has the match it has, where the label alone does not say. */
const MATCH_REASON: Partial<Record<AdminTvGuideMapping["match"], MessageKey>> = {
  shared_guide_id: "web.admin.tv.live.match.sharedGuideIdReason",
};

/** A match's label; a value this build does not know is unmatched. */
export const matchText = (match: string): MessageKey =>
  (MATCH_TEXT as Partial<Record<string, MessageKey>>)[match] ?? MATCH_TEXT.none;

/** Why a channel has its match, when its label alone does not say. */
export const matchReason = (match: string): MessageKey | undefined =>
  (MATCH_REASON as Partial<Record<string, MessageKey>>)[match];

const REFRESH_TEXT: Record<number, MessageKey> = {
  0: "web.admin.tasks.row.noSchedule",
  900: "web.admin.tv.live.refreshEvery.15m",
  3600: "web.admin.tv.live.refreshEvery.1h",
  21600: "web.admin.tv.live.refreshEvery.6h",
  43200: "web.admin.tv.live.refreshEvery.12h",
  86400: "web.admin.tv.live.refreshEvery.1d",
  604800: "web.admin.tv.live.refreshEvery.7d",
};

/** How often something is read again, in words; a value the menu does not offer is said in minutes. */
export function refreshEveryText(t: Translate, seconds: number): string {
  const key = REFRESH_TEXT[seconds];
  if (key) return t(key);
  const minutes = Math.round(seconds / 60);
  return t("web.admin.tv.live.refreshEvery.minutes", {
    count: minutes,
    count_text: numberText(minutes),
  });
}

/** `{count, count_text}` for a counted message. */
export const counted = (count: number) => ({ count, count_text: formatCount(count) });

/**
 * How much of a paged list is on screen: which rows of how many, or their
 * number alone when the page holds them all.
 */
export function shownText(t: Translate, before: number, shown: number, total: number): string {
  if (shown === 0 || shown >= total)
    return t("web.admin.tv.live.channels.matching", counted(total));
  return t("web.admin.history.pagination.range", {
    from: formatCount(before + 1),
    to: formatCount(before + shown),
    total: formatCount(total),
  });
}

export const SOURCES_HREF = "/admin/live/sources";
export const sourceHref = (id: string) => `${SOURCES_HREF}/${encodeURIComponent(id)}`;
export const guideSourceHref = (id: string) =>
  `/admin/live/guide-sources/${encodeURIComponent(id)}`;

/** Whether a read failed because this server's build has no live channel part. */
export const isNotInBuild = (error: unknown) =>
  error instanceof V2ProblemError && error.status === 501;

/**
 * What a held refresh read, beside what the source has: a job's `held`, or a
 * source's held state. `code` is the source's status code; `absent` and
 * `new` are a lineup's, the programs a guide's.
 */
export interface HeldRead {
  code?: "shrank" | "rekeyed" | "expired";
  from: number;
  to: number;
  absent?: number;
  new?: number;
  from_programs?: number;
  to_programs?: number;
}

/** A source's held refresh, while its status is held. */
export function sourceHeld(source: AdminTvSource): (HeldRead & { since: string }) | undefined {
  if (source.status !== "held" || !source.held) return undefined;
  return {
    code: source.status_code === "rekeyed" ? "rekeyed" : "shrank",
    from: source.present_count,
    to: source.held.listed,
    absent: source.held.absent,
    new: source.held.new,
    since: source.held.since,
  };
}

/** A guide source's held refresh, while its status is held. */
export function guideHeld(source: AdminTvGuideSource): (HeldRead & { since: string }) | undefined {
  if (source.status !== "held" || !source.held) return undefined;
  return {
    code: source.status_code === "expired" ? "expired" : "shrank",
    from: source.channel_count,
    to: source.held.channels,
    from_programs: source.program_count,
    to_programs: source.held.programs,
    since: source.held.since,
  };
}

/** What a held refresh read, beside what the source has, in words. */
export function heldText(t: Translate, held: HeldRead, guide: boolean): string {
  const n = (value = 0) => counted(value).count_text;
  if (guide && held.code === "expired") return t("web.admin.tv.live.held.guideExpired");
  if (guide)
    return t("web.admin.tv.live.held.guide", {
      channels: n(held.to),
      from_channels: n(held.from),
      programs: n(held.to_programs),
      from_programs: n(held.from_programs),
    });
  if (held.code === "rekeyed")
    return t("web.admin.tv.live.held.sourceRekeyed", {
      absent: n(held.absent),
      added: n(held.new),
    });
  return t("web.admin.tv.live.held.source", {
    absent: n(held.absent),
    from: n(held.from),
    to: n(held.to),
  });
}

/** The most sources a guide's row names; it counts more than that. */
const NAMED_SOURCES = 2;

/** Keeps a name in its own direction inside a line of facts. */
const ownDirection = (name: string) => (/\P{ASCII}/u.test(name) ? `\u2068${name}\u2069` : name);

/** Which sources a guide serves, for its row: all of them, one or two by name, or how many. */
export function guideScopeText(
  t: Translate,
  guide: AdminTvGuideSource,
  sources: readonly AdminTvSource[] = [],
): string {
  const ids = guideScopeOf(guide);
  if (!ids) return t("web.admin.tv.live.guide.scope.all");
  if (ids.length === 0) return t("web.admin.tv.live.guide.scope.noneShort");
  const names = sources.filter((source) => ids.includes(source.id)).map((source) => source.name);
  return ids.length <= NAMED_SOURCES && names.length === ids.length
    ? joinList(names.map(ownDirection))
    : t("web.admin.tv.live.guide.scope.count", counted(ids.length));
}

/** The fields the server names when it refuses which sources a guide serves. */
export const SCOPE_FIELD = /^(scope|source_ids)([.[]|$)/;

/** The server's refusal of which sources a guide serves. */
export const scopeRefusal = (errors: Record<string, string>): string | undefined =>
  Object.entries(errors).find(([key]) => SCOPE_FIELD.test(key))?.[1];

/** The fields the server names when it refuses where a source is read from. */
export const ADDRESS_FIELD = /^(playlist|tuner)(\.|$)|^(url|file|headers|allow_private)$/;

/**
 * The server's refusal of where a source is read from, by the field it names,
 * in the page's words. Of an address that was sent, the server judges what it
 * can without looking the name up: an IP address it may not go to, or an
 * address it cannot use.
 */
export function addressRefusal(
  t: Translate,
  errors: Record<string, string>,
  sent: string,
  what: "playlist" | "guide" | "tuner",
): string | undefined {
  const [field, detail] = Object.entries(errors).find(([key]) => ADDRESS_FIELD.test(key)) ?? [];
  if (!field || !/(^|\.)(url|base_url)$/.test(field)) return detail;
  const host = URL.canParse(sent.trim()) ? new URL(sent.trim()).hostname : "";
  if (!/^(\[.*\]|\d+(\.\d+){3})$/.test(host)) return t("web.admin.tv.live.address.malformed");
  return t(
    what === "tuner"
      ? "web.admin.tv.live.address.notATuner"
      : "web.admin.tv.live.failure.blockedAddress",
  );
}
