import type { ItemDetail } from "@/api/types";
import {
  knownIssueCategory,
  type IssueCategory,
  type IssueStatus,
  type IssueTarget,
  type IssueTargetKind,
  type IssueVersion,
} from "@/api/v2/issues";
import { t, type MessageKey } from "@/i18n";
import { seasonDisplayName } from "@/lib/seasonLabels";
import { episodeOwnTitle, formatEpisodeCode } from "@/lib/episodeCardLabels";
import { formatTime } from "@/player/utils/formatTime";

/*
 * Labels for issues, shared by the viewer's pages and the admin
 * queue. Plain helpers: a component that shows them calls useT() or
 * useAppLanguage() so it re-renders on a language change.
 */

const CATEGORY_LABELS: Record<IssueCategory, MessageKey> = {
  video: "web.issues.category.video",
  audio: "web.issues.category.audio",
  subtitles: "web.issues.category.subtitles",
  metadata: "web.issues.category.metadata",
  version: "web.issues.category.version",
  other: "web.issues.category.otherProblem",
};

/** A category's name; one this client doesn't know reads as Other. */
export function issueCategoryLabel(category: string): string {
  return t(CATEGORY_LABELS[knownIssueCategory(category)]);
}

const STATUS_LABELS: Record<IssueStatus, MessageKey> = {
  open: "web.issues.status.open",
  resolved: "web.issues.status.resolved",
  dismissed: "web.issues.status.dismissed",
};

export function issueStatusLabel(status: IssueStatus): string {
  return t(STATUS_LABELS[status]);
}

/** A timeline status entry: "Resolved", "Reopened", or the status it moved to. */
export function issueStatusChangeText(statusTo: string | undefined): string {
  switch (statusTo) {
    case "resolved":
      return t("web.issues.activity.resolved");
    case "dismissed":
      return t("web.issues.activity.dismissed");
    case "open":
      return t("web.issues.activity.reopened");
    default:
      return statusTo
        ? t("web.issues.activity.statusChanged", { status: statusTo })
        : t("web.issues.activity.updated");
  }
}

/** "S01E03", as the episode cards show it; null without both numbers. */
export function issueEpisodeCode(target: Pick<IssueTarget, "season_number" | "episode_number">) {
  if (target.season_number == null || target.episode_number == null) return null;
  return formatEpisodeCode(target.season_number, target.episode_number);
}

/**
 * Where in the title the problem is: "Season 2" for a season, "S1E3 · Pilot"
 * for an episode, nothing for a movie or series.
 */
export function issueTargetDetail(target: IssueTarget): string | null {
  if (target.kind === "season" && target.season_number != null) {
    return seasonDisplayName(target.season_number);
  }
  if (target.kind === "episode") {
    const code = issueEpisodeCode(target);
    const title = episodeOwnTitle(target.episode_number, target.episode_title);
    if (code && title) return t("web.issues.target.episodeWithTitle", { code, title });
    return code ?? title ?? null;
  }
  return null;
}

/** The title's name, or a stand-in when the report kept none. */
export function issueTargetTitle(target: IssueTarget | undefined): string {
  return target?.title || t("web.issues.target.untitled");
}

/**
 * The title with the season or episode an issue is about, such as "1917" or
 * "1883 · S1E2 · Behind Us, a Cliff".
 */
export function issueTargetName(target: IssueTarget): string {
  const title = issueTargetTitle(target);
  const detail = issueTargetDetail(target);
  return detail ? t("web.issues.target.titleWithDetail", { title, detail }) : title;
}

/**
 * The version a report is about, or "All versions". The server's label names
 * the edition as the file does and the quality in technical terms.
 */
export function issueVersionLabel(version: IssueVersion | null | undefined): string {
  if (!version) return t("web.issues.version.all");
  return version.label || version.resolution || t("web.issues.version.unnamed");
}

/** "12:34" or "1:02:03" for a playback position, as the player shows it. */
export function formatIssuePosition(positionMs: number): string {
  return formatTime(Math.max(0, positionMs) / 1000);
}

/** Issue notification types. */
export const ISSUE_NOTIFICATION_TYPES = ["issue.resolved", "issue.dismissed", "issue.reply"];

export function isIssueNotification(type: string): boolean {
  return ISSUE_NOTIFICATION_TYPES.includes(type);
}

/**
 * The title an issue notice names, such as "Severance · S01E03", or
 * null when the recipient can no longer open it (the notice is then untitled).
 */
export function issueNoticeSubject(flags: {
  title?: string;
  season_number?: number;
  episode_number?: number;
}): string | null {
  if (!flags.title) return null;
  const code = issueEpisodeCode(flags);
  if (code) return t("web.issues.notice.subjectEpisode", { title: flags.title, code });
  if (flags.season_number != null) {
    return t("web.issues.target.titleWithDetail", {
      title: flags.title,
      detail: seasonDisplayName(flags.season_number),
    });
  }
  return flags.title;
}

/** The notice's second line: what happened, with the admin's words when shown. */
export function issueNoticeBody(type: string, note: string | undefined): string {
  if (type === "issue.resolved") {
    return note ? t("web.issues.notice.resolvedNote", { note }) : t("web.issues.notice.resolved");
  }
  if (type === "issue.dismissed") {
    return note ? t("web.issues.notice.dismissedNote", { note }) : t("web.issues.notice.dismissed");
  }
  return note ? t("web.issues.notice.replyNote", { note }) : t("web.issues.notice.reply");
}

/** The page of one of the viewer's reports. */
export function issueReportHref(reportId: string): string {
  return `/issues/${encodeURIComponent(reportId)}`;
}

/**
 * The issue target a catalog item names: the movie or series, and for a
 * season or episode the series with its season or episode.
 */
export function issueTargetOfItem(item: ItemDetail, kind: IssueTargetKind): IssueTarget {
  const target: IssueTarget = { kind, content_id: item.content_id, title: item.title };
  if (kind === "season" && !item.series_title && item.season_number != null) {
    return { ...target, title: seasonDisplayName(item.season_number) };
  }
  if ((kind !== "season" && kind !== "episode") || !item.series_title) return target;
  return {
    ...target,
    title: item.series_title,
    season_number: item.season_number ?? undefined,
    episode_number: item.episode_number ?? undefined,
    episode_title: kind === "episode" ? item.title : undefined,
  };
}
