import type { components } from "@/api/v2/schema";
import { t } from "@/i18n";

// The permissions a request plugin declares, as an administrator or a
// household's main profile sets them. The server resolves them the same way
// (internal/requestsystem/permissions); nothing here decides what anyone may do.

type Schemas = components["schemas"];
export type RequestPermission = Schemas["RequestPermission"];
export type PermissionSetting = Schemas["RequestPermissionSetting"];
export type PermissionLevel = PermissionSetting["level"];
export type PermissionLimitMode = PermissionSetting["limit_mode"];

/**
 * Whom settings are for. Nothing is above the server to inherit from, and a
 * profile can only narrow what its account holds.
 */
export type PermissionScopeKind = "server" | "group" | "account" | "profile";

/** Silo's own permission to decide on requests. It is held or not: no approval, no limit. */
const APPROVE_PERMISSION = "request.approve";
/** The longest window the server takes. */
const MAX_WINDOW_DAYS = 3650;

/** One permission for one media type. */
export interface PermissionRow {
  key: string;
  permission: RequestPermission;
  mediaType: PermissionSetting["media_type"];
  /** Whether it can need approval and have a limit. */
  graded: boolean;
}

/** A row being edited; the numbers stay text while typed. */
export interface PermissionDraft {
  level: PermissionLevel;
  limit: PermissionLimitMode;
  maxRequests: string;
  windowDays: string;
}
export type PermissionDrafts = Record<string, PermissionDraft>;

function rowKey(permission: string, mediaType: string): string {
  return `${permission}|${mediaType}`;
}

export function permissionRows(permissions: readonly RequestPermission[]): PermissionRow[] {
  return permissions.flatMap((permission) =>
    permission.media_types.map((mediaType) => ({
      key: rowKey(permission.key, mediaType),
      permission,
      mediaType,
      graded: permission.key !== APPROVE_PERMISSION,
    })),
  );
}

function settingOf(
  settings: readonly PermissionSetting[],
  row: PermissionRow,
): PermissionSetting | undefined {
  return settings.find((one) => rowKey(one.permission, one.media_type) === row.key);
}

/** The rows a scope has said nothing about. */
export function rowsWithoutSetting(
  rows: readonly PermissionRow[],
  settings: readonly PermissionSetting[],
): PermissionRow[] {
  return rows.filter((row) => !settingOf(settings, row));
}

/** What a scope says about each row; one it leaves out inherits, or is off for the server. */
export function permissionDrafts(
  rows: readonly PermissionRow[],
  settings: readonly PermissionSetting[],
  scope: PermissionScopeKind,
): PermissionDrafts {
  return Object.fromEntries(
    rows.map((row) => {
      const saved = settingOf(settings, row);
      return [
        row.key,
        {
          level: saved?.level ?? (scope === "server" ? "off" : "inherit"),
          limit: saved?.limit_mode ?? (scope === "server" ? "unlimited" : "inherit"),
          maxRequests: saved?.max_requests == null ? "" : String(saved.max_requests),
          windowDays: saved?.window_days == null ? "" : String(saved.window_days),
        },
      ];
    }),
  );
}

function sameDraft(a: PermissionDraft, b: PermissionDraft): boolean {
  return (
    a.level === b.level &&
    a.limit === b.limit &&
    (a.limit !== "custom" || (a.maxRequests === b.maxRequests && a.windowDays === b.windowDays))
  );
}

/** The rows whose draft differs; the numbers count only for a custom limit. */
export function changedPermissions(drafts: PermissionDrafts, base: PermissionDrafts): string[] {
  return Object.keys(drafts).filter((key) => {
    const before = base[key];
    return !before || !sameDraft(drafts[key]!, before);
  });
}

function wholeNumber(value: string, min: number, max: number): number | null {
  const trimmed = value.trim();
  if (!/^\d+$/.test(trimmed)) return null;
  const n = Number(trimmed);
  return n >= min && n <= max ? n : null;
}

export interface PermissionErrors {
  maxRequests?: string;
  windowDays?: string;
}

/** What is wrong with each row's custom limit, for rows that have one wrong. */
export function permissionErrors(drafts: PermissionDrafts): Record<string, PermissionErrors> {
  const out: Record<string, PermissionErrors> = {};
  for (const [key, draft] of Object.entries(drafts)) {
    if (draft.limit !== "custom") continue;
    const errors: PermissionErrors = {};
    if (wholeNumber(draft.maxRequests, 0, Number.MAX_SAFE_INTEGER) === null) {
      errors.maxRequests = t("web.requests.permissions.errorMaxRequests");
    }
    if (wholeNumber(draft.windowDays, 1, MAX_WINDOW_DAYS) === null) {
      errors.windowDays = t("web.requests.permissions.errorWindowDays", { days: MAX_WINDOW_DAYS });
    }
    if (errors.maxRequests || errors.windowDays) out[key] = errors;
  }
  return out;
}

/**
 * The settings a save sends; call it only for drafts without errors. A save
 * replaces everything the scope says, so settings of permissions this screen
 * does not list go back as they were. A row that only inherits is left out.
 * The server's own say is sent in full: "off" is then a decision, and a
 * permission the plugin adds later stands out as the one without a setting.
 */
export function permissionSettings(
  rows: readonly PermissionRow[],
  drafts: PermissionDrafts,
  saved: readonly PermissionSetting[],
): PermissionSetting[] {
  const listed = new Set(rows.map((row) => row.key));
  const others = saved.filter((one) => !listed.has(rowKey(one.permission, one.media_type)));
  const own = rows.flatMap((row): PermissionSetting[] => {
    const draft = drafts[row.key];
    if (!draft) return [];
    const limit = row.graded ? draft.limit : "inherit";
    if (draft.level === "inherit" && limit === "inherit") return [];
    const custom = limit === "custom";
    return [
      {
        permission: row.permission.key,
        media_type: row.mediaType,
        level: draft.level,
        limit_mode: limit,
        max_requests: custom ? Number(draft.maxRequests.trim()) : null,
        window_days: custom ? Number(draft.windowDays.trim()) : null,
      },
    ];
  });
  return [...others, ...own];
}

export type PermissionQuota = { unlimited: true } | { unlimited: false; max: number; days: number };

export interface ResolvedPermission<Source> {
  level: Exclude<PermissionLevel, "inherit">;
  /** The layer that says so, or undefined when none does and it is off. */
  levelSource: Source | undefined;
  quota: PermissionQuota;
  quotaSource: Source | undefined;
}

/** Resolves a row over layers of settings, nearest first. Level and limit defer apart. */
export function resolvePermission<Source>(
  row: PermissionRow,
  layers: readonly (readonly [Source, readonly PermissionSetting[]])[],
): ResolvedPermission<Source> {
  const out: ResolvedPermission<Source> = {
    level: "off",
    levelSource: undefined,
    quota: { unlimited: true },
    quotaSource: undefined,
  };
  for (const [source, settings] of layers) {
    const setting = settingOf(settings, row);
    if (!setting) continue;
    if (out.levelSource === undefined && setting.level !== "inherit") {
      out.level = setting.level;
      out.levelSource = source;
    }
    if (out.quotaSource === undefined && setting.limit_mode !== "inherit") {
      out.quotaSource = source;
      if (setting.limit_mode === "custom") {
        out.quota = {
          unlimited: false,
          max: setting.max_requests ?? 0,
          days: setting.window_days ?? 1,
        };
      }
    }
  }
  return out;
}

export function formatPermissionLevel(level: Exclude<PermissionLevel, "inherit">): string {
  switch (level) {
    case "allowed":
      return t("web.requests.permissions.levelAllowed");
    case "approval":
      return t("web.requests.permissions.levelApproval");
    case "off":
      return t("web.requests.permissions.levelOff");
  }
}
