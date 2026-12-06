import type {
  AdminIssueActivity,
  AdminIssueDetail,
  AdminIssueFile,
  AdminIssuePlayback,
  AdminIssueReport,
} from "@/api/v2/adminIssues";
import { numberText, type MessageKey, type TextValues } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatDateTime } from "@/lib/datetime";
import {
  formatIssuePosition,
  issueCategoryLabel,
  issueStatusLabel,
  issueTargetDetail,
  issueTargetTitle,
  issueVersionLabel,
} from "@/lib/issueText";
import { formatFileSize, formatSessionSubtitle } from "@/lib/mediaFormat";
import { safeExternalURL } from "@/lib/pluginPresentation";

type TextTranslate = (id: MessageKey, values?: TextValues) => string;

export interface ExternalProviderLink {
  provider: "TMDB" | "IMDb" | "TVDB";
  id: string;
  href: string;
}

const NUMERIC_ID = /^\d+$/;
const IMDB_ID = /^tt\d+$/i;

/** Direct in-app path to open one issue in the admin queue. */
export function adminIssueHref(issueId: string): string {
  return `/admin/issues?issue=${encodeURIComponent(issueId)}`;
}

/** Resolves an app path against the current browser origin (or an explicit one). */
export function absoluteAppUrl(path: string, origin?: string): string {
  const base = origin ?? (typeof window !== "undefined" ? window.location.origin : "");
  if (!base) return path;
  try {
    return new URL(path, base).toString();
  } catch {
    return path;
  }
}

/** Last path component for accessible button labels. */
export function pathBasename(path: string): string {
  const trimmed = path.trim().replace(/[\\/]+$/, "");
  const lastSlash = Math.max(trimmed.lastIndexOf("/"), trimmed.lastIndexOf("\\"));
  return lastSlash >= 0 ? trimmed.slice(lastSlash + 1) || trimmed : trimmed;
}

/** Validated external metadata links for an issue's target. */
export function externalProviderLinks(
  issue: Pick<AdminIssueDetail, "target" | "provider_ids" | "episode_provider_ids">,
): ExternalProviderLink[] {
  const links: ExternalProviderLink[] = [];
  const ids = issue.provider_ids ?? {};
  const epIds = issue.episode_provider_ids ?? {};
  const { kind, season_number: season, episode_number: episode } = issue.target;

  const tmdb = ids.tmdb?.trim();
  if (tmdb && NUMERIC_ID.test(tmdb)) {
    let href: string;
    if (kind === "movie") {
      href = `https://www.themoviedb.org/movie/${tmdb}`;
    } else if (kind === "episode" && season != null && episode != null) {
      href = `https://www.themoviedb.org/tv/${tmdb}/season/${season}/episode/${episode}`;
    } else if (kind === "season" && season != null) {
      href = `https://www.themoviedb.org/tv/${tmdb}/season/${season}`;
    } else {
      href = `https://www.themoviedb.org/tv/${tmdb}`;
    }
    links.push({ provider: "TMDB", id: tmdb, href });
  }

  const epImdb = kind === "episode" ? epIds.imdb?.trim() : undefined;
  const imdb = epImdb && IMDB_ID.test(epImdb) ? epImdb : ids.imdb?.trim();
  if (imdb && IMDB_ID.test(imdb)) {
    links.push({ provider: "IMDb", id: imdb, href: `https://www.imdb.com/title/${imdb}` });
  }

  const epTvdb = kind === "episode" ? epIds.tvdb?.trim() : undefined;
  const tvdb = epTvdb && NUMERIC_ID.test(epTvdb) ? epTvdb : ids.tvdb?.trim();
  if (tvdb && NUMERIC_ID.test(tvdb)) {
    const tvdbKind =
      epTvdb && NUMERIC_ID.test(epTvdb) ? "episode" : kind === "movie" ? "movie" : "series";
    links.push({
      provider: "TVDB",
      id: tvdb,
      href: `https://thetvdb.com/dereferrer/${tvdbKind}/${tvdb}`,
    });
  }

  return links;
}

/** Every file or folder path attached to an issue, one per line. */
export function formatAdminIssuePaths(
  issue: Pick<AdminIssueDetail, "files" | "folder_paths">,
): string {
  if (issue.files?.length) {
    return issue.files.map((file) => file.file_path).join("\n");
  }
  if (issue.folder_paths?.length) {
    return issue.folder_paths.join("\n");
  }
  return "";
}

function formatFileMeta(t: TextTranslate, file: AdminIssueFile, includeLabel: boolean): string {
  const parts: string[] = [];
  if (file.library_name) parts.push(file.library_name);
  if (includeLabel && file.label) parts.push(file.label);
  if (file.file_size) parts.push(formatFileSize(file.file_size));
  if (!file.present) parts.push(t("web.admin.issues.sheet.fileMissing"));
  return joinList(parts);
}

function compactPlayback(t: TextTranslate, playback: AdminIssuePlayback): string {
  const parts: string[] = [];
  if (playback.play_method) {
    const reasons = playback.adaptation_reasons?.length
      ? ` (${joinList(playback.adaptation_reasons)})`
      : "";
    parts.push(`${playback.play_method}${reasons}`);
  }
  const client = [playback.client_name, playback.client_version].filter(Boolean).join(" ");
  if (client) parts.push(client);
  if (playback.device_platform) parts.push(playback.device_platform);
  const target = [playback.target_resolution, playback.target_video_codec]
    .filter(Boolean)
    .join(" ");
  if (target) parts.push(target);
  if (playback.audio_track_index != null) {
    parts.push(
      `${t("web.admin.issues.playback.audioTrack")} ${numberText(playback.audio_track_index)}`,
    );
  }
  if (playback.subtitle) {
    const sub = formatSessionSubtitle(playback.subtitle);
    if (sub) parts.push(`${t("web.admin.history.detail.row.subtitles")} ${sub}`);
  }
  return joinList(parts);
}

function compactObservations(t: TextTranslate, report: AdminIssueReport): string {
  const obs = report.client_observations;
  if (!obs) return "";
  const parts: string[] = [];
  if (obs.subtitle_delay_ms != null) {
    parts.push(
      `${t("web.admin.issues.observations.subtitleDelay")} ${t("web.admin.issues.observations.ms", { ms: obs.subtitle_delay_ms })}`,
    );
  }
  if (obs.dropped_frames != null) {
    parts.push(
      `${t("web.admin.issues.observations.droppedFrames")} ${numberText(obs.dropped_frames)}`,
    );
  }
  if (obs.decode_engine) {
    parts.push(`${t("web.admin.issues.observations.decodeEngine")} ${obs.decode_engine}`);
  }
  return joinList(parts);
}

function commentAuthor(t: TextTranslate, entry: AdminIssueActivity): string {
  switch (entry.author) {
    case "reporter":
      return t("web.admin.issues.activity.reporter");
    case "admin":
      return t("web.issues.activity.author.admin");
    case "tracker":
      return t("web.admin.issues.activity.tracker");
    default:
      return t("web.issues.activity.author.system");
  }
}

function indentLines(text: string): string {
  return text
    .split("\n")
    .map((line) => `  ${line}`)
    .join("\n");
}

/**
 * Plain-text summary of an admin issue: target, metadata IDs, version,
 * file/folder paths, user reports (with playback/client details), and comments.
 * Ready to paste into chat, notes, issue trackers, or an assistant.
 */
export function formatAdminIssueSummary(
  issue: AdminIssueDetail,
  options: { t: TextTranslate },
): string {
  const { t } = options;
  const baseTitle = issueTargetTitle(issue.target);
  const titled =
    issue.target.year != null && issue.target.year > 0
      ? t("web.admin.issues.sheet.titleWithYear", {
          title: baseTitle,
          year: numberText(issue.target.year),
        })
      : baseTitle;
  const detail = issueTargetDetail(issue.target);
  const subject = detail
    ? t("web.issues.target.titleWithDetail", { title: titled, detail })
    : titled;

  const lines: string[] = [
    t("web.admin.issues.summary.heading", {
      subject,
      category: issueCategoryLabel(issue.category),
    }),
    t("web.admin.issues.summary.status", { status: issueStatusLabel(issue.status) }),
  ];

  const providerLinks = externalProviderLinks(issue);
  if (providerLinks.length > 0) {
    const ids = joinList(providerLinks.map((link) => `${link.provider} ${link.id}`));
    lines.push(t("web.admin.issues.summary.ids", { ids }));
  }

  const trackerUrl = safeExternalURL(issue.tracker.external_url);
  if (trackerUrl || issue.tracker.external_id) {
    lines.push(
      t("web.admin.issues.summary.tracker", {
        value: trackerUrl ?? issue.tracker.external_id ?? "",
      }),
    );
  }

  const hasVersions = issue.target.kind === "movie" || issue.target.kind === "episode";
  if (hasVersions) {
    lines.push(
      t("web.admin.issues.summary.version", { version: issueVersionLabel(issue.version) }),
    );
  }

  const files = issue.files ?? [];
  const onlyFile = files.length === 1 ? files[0] : undefined;
  if (onlyFile) {
    const includeLabel = Boolean(onlyFile.label && onlyFile.label !== issue.version?.label);
    const meta = formatFileMeta(t, onlyFile, includeLabel);
    lines.push(
      meta
        ? t("web.admin.issues.summary.fileWithMeta", { path: onlyFile.file_path, meta })
        : t("web.admin.issues.summary.file", { path: onlyFile.file_path }),
    );
  } else if (files.length > 1) {
    lines.push(t("web.admin.issues.summary.filesHeading"));
    for (const file of files) {
      const meta = formatFileMeta(t, file, true);
      lines.push(
        meta
          ? `- ${t("web.admin.issues.summary.fileListEntry", { meta, path: file.file_path })}`
          : `- ${file.file_path}`,
      );
    }
  }

  const folders = issue.folder_paths ?? [];
  const onlyFolder = folders.length === 1 ? folders[0] : undefined;
  if (onlyFolder) {
    lines.push(t("web.admin.issues.summary.folder", { path: onlyFolder }));
  } else if (folders.length > 1) {
    lines.push(t("web.admin.issues.summary.foldersHeading"));
    for (const folder of folders) {
      lines.push(`- ${folder}`);
    }
  }

  if (issue.resolution_note) {
    lines.push(t("web.admin.issues.summary.note", { note: issue.resolution_note }));
  }

  if (issue.reports.length > 0) {
    lines.push("");
    lines.push(t("web.admin.issues.summary.reportsHeading", { count: issue.reports.length }));
    for (const report of issue.reports) {
      const date = formatDateTime(report.created_at, { dateStyle: "medium", seconds: false });
      const header =
        report.position_ms != null
          ? t("web.admin.issues.sheet.reportedAtPosition", {
              date,
              position: formatIssuePosition(report.position_ms),
            })
          : date;
      lines.push(`- ${header}`);
      const description = report.description.trim();
      if (description) {
        lines.push(indentLines(description));
      }
      if (report.playback_context) {
        const details = compactPlayback(t, report.playback_context);
        if (details) {
          lines.push(`  ${t("web.admin.issues.summary.playback", { details })}`);
        }
      }
      const observations = compactObservations(t, report);
      if (observations) {
        lines.push(`  ${t("web.admin.issues.summary.observations", { details: observations })}`);
      }
    }
  }

  const comments = issue.activity.filter(
    (entry) => entry.kind === "comment" && entry.body.trim() !== "",
  );
  if (comments.length > 0) {
    lines.push("");
    lines.push(t("web.admin.issues.summary.commentsHeading"));
    for (const entry of comments) {
      const date = formatDateTime(entry.created_at, { dateStyle: "medium", seconds: false });
      lines.push(
        `- ${t("web.admin.issues.summary.commentEntry", {
          author: commentAuthor(t, entry),
          date,
          body: entry.body.trim(),
        })}`,
      );
    }
  }

  return lines.join("\n");
}
