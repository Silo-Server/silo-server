import { useEffect, useRef, useState, type ReactNode } from "react";
import {
  Check,
  ChevronDown,
  Clock,
  Copy,
  ExternalLink,
  FileText,
  FolderOpen,
  Link2,
} from "lucide-react";
import { toast } from "sonner";

import type {
  AdminIssueDetail,
  AdminIssueFile,
  AdminIssuePlayback,
  AdminIssueReport,
} from "@/api/v2/adminIssues";
import { IssueFact } from "@/components/issues/IssueFact";
import { PathText } from "@/components/PathText";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  DropdownMenu,
  DropdownMenuContent,
  DropdownMenuItem,
  DropdownMenuTrigger,
} from "@/components/ui/dropdown-menu";
import { numberText, useT, type Translate } from "@/i18n";
import { copyTextToClipboard } from "@/lib/clipboard";
import { formatDateTime } from "@/lib/datetime";
import { formatIssuePosition } from "@/lib/issueText";
import { formatFileSize, formatSessionSubtitle } from "@/lib/mediaFormat";
import { buildItemHref } from "@/lib/mediaNavigation";
import { FilePathDisplay } from "./issueParts";
import {
  absoluteAppUrl,
  adminIssueHref,
  formatAdminIssuePaths,
  formatAdminIssueSummary,
  pathBasename,
} from "./issueSummary";

export function IssueSheetSection({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="space-y-2">
      <h3 className="text-muted-foreground text-xs font-semibold tracking-wide uppercase">
        {title}
      </h3>
      {children}
    </section>
  );
}

function useCopyFeedback() {
  const [copied, setCopied] = useState(false);
  const timer = useRef<ReturnType<typeof setTimeout> | null>(null);
  useEffect(() => {
    return () => {
      if (timer.current !== null) clearTimeout(timer.current);
    };
  }, []);
  function markCopied() {
    setCopied(true);
    if (timer.current !== null) clearTimeout(timer.current);
    timer.current = setTimeout(() => setCopied(false), 1500);
  }
  return { copied, markCopied };
}

export function CopyActions({ issue }: { issue: AdminIssueDetail }) {
  const t = useT();
  const { copied, markCopied } = useCopyFeedback();
  const files = issue.files ?? [];
  const folders = issue.folder_paths ?? [];
  const allPaths = formatAdminIssuePaths(issue);

  async function copy(text: string, successMessage: string, showCheck = false) {
    try {
      await copyTextToClipboard(text);
      if (showCheck) markCopied();
      toast.success(successMessage);
    } catch {
      toast.error(t("web.admin.issues.sheet.copyFailed"));
    }
  }

  function copySummary() {
    void copy(
      formatAdminIssueSummary(issue, { t }),
      t("web.admin.issues.sheet.copiedSummary"),
      true,
    );
  }

  function copyIssueLink() {
    void copy(
      absoluteAppUrl(adminIssueHref(issue.id)),
      t("web.admin.issues.sheet.copiedIssueLink"),
    );
  }

  function copyItemLink() {
    if (!issue.target.content_id) return;
    void copy(
      absoluteAppUrl(buildItemHref({ contentId: issue.target.content_id })),
      t("web.admin.issues.sheet.copiedItemLink"),
    );
  }

  function copyPaths() {
    if (!allPaths) return;
    const count = files.length || folders.length;
    void copy(
      allPaths,
      count > 1 ? t("web.admin.issues.sheet.copiedPaths") : t("web.admin.issues.sheet.copiedPath"),
    );
  }

  return (
    <div className="inline-flex items-center">
      <Button
        type="button"
        size="sm"
        variant="outline"
        className="rounded-e-none"
        onClick={copySummary}
      >
        {copied ? (
          <Check className="text-emerald-500" aria-hidden="true" />
        ) : (
          <Copy aria-hidden="true" />
        )}
        {t("web.admin.issues.sheet.copySummary")}
      </Button>
      <DropdownMenu>
        <DropdownMenuTrigger asChild>
          <Button
            type="button"
            size="sm"
            variant="outline"
            className="rounded-s-none border-s-0 px-2"
            aria-label={t("web.admin.issues.sheet.copyMore")}
          >
            <ChevronDown className="size-3.5" aria-hidden="true" />
          </Button>
        </DropdownMenuTrigger>
        <DropdownMenuContent align="start">
          <DropdownMenuItem onSelect={copySummary}>
            <Copy aria-hidden="true" />
            {t("web.admin.issues.sheet.copySummary")}
          </DropdownMenuItem>
          <DropdownMenuItem onSelect={copyIssueLink}>
            <Link2 aria-hidden="true" />
            {t("web.admin.issues.sheet.copyIssueLink")}
          </DropdownMenuItem>
          {issue.target.content_id ? (
            <DropdownMenuItem onSelect={copyItemLink}>
              <ExternalLink aria-hidden="true" />
              {t("web.admin.issues.sheet.copyItemLink")}
            </DropdownMenuItem>
          ) : null}
          {files.length > 0 ? (
            <DropdownMenuItem onSelect={copyPaths}>
              <FileText aria-hidden="true" />
              {t("web.admin.issues.sheet.copyFilePaths", { count: files.length })}
            </DropdownMenuItem>
          ) : folders.length > 0 ? (
            <DropdownMenuItem onSelect={copyPaths}>
              <FileText aria-hidden="true" />
              {t("web.admin.issues.sheet.copyFolderPaths", { count: folders.length })}
            </DropdownMenuItem>
          ) : null}
        </DropdownMenuContent>
      </DropdownMenu>
    </div>
  );
}

function CopyPathButton({ path }: { path: string }) {
  const t = useT();
  const { copied, markCopied } = useCopyFeedback();
  const name = pathBasename(path);

  async function onCopy() {
    try {
      await copyTextToClipboard(path);
      markCopied();
      toast.success(t("web.admin.issues.sheet.copiedPath"));
    } catch {
      toast.error(t("web.admin.issues.sheet.copyFailed"));
    }
  }

  return (
    <Button
      type="button"
      size="icon"
      variant="ghost"
      className="text-muted-foreground hover:text-foreground h-6 w-6 shrink-0"
      title={t("web.admin.issues.sheet.copyPath")}
      aria-label={t("web.admin.issues.sheet.copyPathFor", { name })}
      onClick={() => void onCopy()}
    >
      {copied ? (
        <Check className="size-3.5 text-emerald-500" aria-hidden="true" />
      ) : (
        <Copy className="size-3.5" aria-hidden="true" />
      )}
    </Button>
  );
}

function FileRow({ file }: { file: AdminIssueFile }) {
  const t = useT();
  const hasMeta =
    Boolean(file.label) || Boolean(file.library_name) || Boolean(file.file_size) || !file.present;
  return (
    <li className="border-border/80 bg-card space-y-1.5 rounded-lg border p-3">
      {hasMeta ? (
        <div className="flex flex-wrap items-center gap-1.5 text-xs">
          {file.label ? <span className="font-medium">{file.label}</span> : null}
          {file.library_name ? (
            <Badge
              variant="outline"
              className="text-muted-foreground px-1.5 py-0 text-[0.6875rem] font-normal"
            >
              <span dir="auto">{file.library_name}</span>
            </Badge>
          ) : null}
          {file.file_size ? (
            <span className="text-muted-foreground tabular-nums">
              {formatFileSize(file.file_size)}
            </span>
          ) : null}
          {!file.present ? (
            <Badge
              variant="outline"
              className="text-destructive border-destructive/40 px-1.5 py-0 text-[0.6875rem]"
            >
              {t("web.admin.issues.sheet.fileMissing")}
            </Badge>
          ) : null}
        </div>
      ) : null}
      <div className="flex items-start justify-between gap-2">
        <FilePathDisplay path={file.file_path} />
        <CopyPathButton path={file.file_path} />
      </div>
    </li>
  );
}

export function FilesSection({ issue }: { issue: AdminIssueDetail }) {
  const t = useT();
  const files = issue.files ?? [];
  const folders = issue.folder_paths ?? [];

  if (files.length > 0) {
    return (
      <IssueSheetSection title={t("web.admin.issues.sheet.filesHeading", { count: files.length })}>
        {issue.version == null ? (
          <p className="text-muted-foreground text-xs">
            {t("web.admin.issues.sheet.allCurrentVersions")}
          </p>
        ) : null}
        <ul className="space-y-2">
          {files.map((file) => (
            <FileRow key={`${file.file_id}-${file.file_path}`} file={file} />
          ))}
        </ul>
      </IssueSheetSection>
    );
  }

  if (folders.length > 0) {
    return (
      <IssueSheetSection
        title={t("web.admin.issues.sheet.foldersHeading", { count: folders.length })}
      >
        <ul className="space-y-2">
          {folders.map((folder) => (
            <li
              key={folder}
              className="border-border/80 bg-card flex items-start justify-between gap-2 rounded-lg border p-3"
            >
              <FolderOpen
                className="text-muted-foreground mt-0.5 size-3.5 shrink-0"
                aria-hidden="true"
              />
              <code
                dir="ltr"
                className="align-with-page min-w-0 flex-1 font-mono text-xs leading-relaxed break-all"
              >
                <PathText path={folder} />
              </code>
              <CopyPathButton path={folder} />
            </li>
          ))}
        </ul>
      </IssueSheetSection>
    );
  }

  return null;
}

function playbackFacts(t: Translate, playback: AdminIssuePlayback): [string, string][] {
  const facts: [string, string | undefined][] = [
    [t("web.admin.issues.playback.playMethod"), playback.play_method],
    [
      t("web.admin.issues.playback.client"),
      [playback.client_name, playback.client_version].filter(Boolean).join(" ") || undefined,
    ],
    [t("web.admin.issues.playback.platform"), playback.device_platform],
    [t("web.admin.issues.playback.videoDecision"), playback.video_decision],
    [t("web.admin.issues.playback.audioDecision"), playback.audio_decision],
    [t("web.admin.issues.playback.targetVideo"), playback.target_video_codec],
    [t("web.admin.issues.playback.targetAudio"), playback.target_audio_codec],
    [t("web.admin.issues.playback.targetResolution"), playback.target_resolution],
    [
      t("web.admin.issues.playback.targetBitrate"),
      playback.target_bitrate_kbps
        ? t("web.admin.issues.playback.kbps", { kbps: playback.target_bitrate_kbps })
        : undefined,
    ],
    [t("web.admin.issues.playback.container"), playback.output_container],
    [t("web.admin.issues.playback.protocol"), playback.output_protocol],
    [t("web.admin.issues.playback.hardwareAccel"), playback.hardware_accel],
    [t("web.admin.issues.playback.toneMap"), playback.tone_map_mode],
    [
      t("web.admin.history.detail.row.subtitles"),
      playback.subtitle ? formatSessionSubtitle(playback.subtitle) || undefined : undefined,
    ],
    [
      t("web.admin.issues.playback.audioTrack"),
      playback.audio_track_index != null ? numberText(playback.audio_track_index) : undefined,
    ],
    [
      t("web.admin.issues.playback.adaptation"),
      playback.adaptation_reasons?.length ? playback.adaptation_reasons.join(", ") : undefined,
    ],
    [t("web.admin.issues.playback.endReason"), playback.end_reason],
    [t("web.admin.issues.playback.planId"), playback.plan_id],
    [t("web.admin.issues.playback.session"), playback.session_id],
  ];
  return facts.filter((fact): fact is [string, string] => Boolean(fact[1]));
}

export function ReportCard({ report, onReply }: { report: AdminIssueReport; onReply: () => void }) {
  const t = useT();
  const observations = report.client_observations;
  const observed: [string, string][] = observations
    ? (
        [
          [
            t("web.admin.issues.observations.subtitleDelay"),
            observations.subtitle_delay_ms != null
              ? t("web.admin.issues.observations.ms", { ms: observations.subtitle_delay_ms })
              : undefined,
          ],
          [
            t("web.admin.issues.observations.droppedFrames"),
            observations.dropped_frames != null
              ? numberText(observations.dropped_frames)
              : undefined,
          ],
          [t("web.admin.issues.observations.decodeEngine"), observations.decode_engine],
        ] as [string, string | undefined][]
      ).filter((fact): fact is [string, string] => Boolean(fact[1]))
    : [];
  const playback = report.playback_context ? playbackFacts(t, report.playback_context) : [];
  const initial = Array.from(report.reporter_name.trim())[0]?.toUpperCase() ?? "?";
  return (
    <li className="border-border/80 bg-card space-y-2.5 rounded-lg border p-3.5">
      <div className="flex items-start justify-between gap-2">
        <div className="flex min-w-0 items-center gap-2.5">
          <span
            aria-hidden="true"
            className="bg-muted text-muted-foreground flex size-7 shrink-0 items-center justify-center rounded-full text-xs font-semibold"
          >
            {initial}
          </span>
          <div className="min-w-0">
            <p className="truncate text-sm font-medium" dir="auto">
              {report.reporter_name}
            </p>
            <div className="text-muted-foreground flex flex-wrap items-center gap-1.5 text-xs">
              <span>
                {formatDateTime(report.created_at, { dateStyle: "medium", seconds: false })}
              </span>
              {report.position_ms != null ? (
                <span
                  dir="ltr"
                  className="bg-muted text-foreground inline-flex items-center gap-1 rounded px-1.5 py-0.5 font-mono text-[0.6875rem] tabular-nums"
                >
                  <Clock className="size-2.5 opacity-70" aria-hidden="true" />
                  {formatIssuePosition(report.position_ms)}
                </span>
              ) : null}
            </div>
          </div>
        </div>
        <Button size="sm" variant="ghost" className="h-7 shrink-0 px-2 text-xs" onClick={onReply}>
          {t("web.admin.issues.sheet.replyToReport")}
        </Button>
      </div>
      {report.description ? (
        <p className="text-sm leading-relaxed whitespace-pre-wrap" dir="auto">
          {report.description}
        </p>
      ) : (
        <p className="text-muted-foreground text-sm italic">
          {t("web.admin.issues.sheet.noDescription")}
        </p>
      )}
      {playback.length > 0 ? (
        <details className="border-border/60 bg-muted/25 group rounded-md border px-3 py-2 text-sm">
          <summary className="text-muted-foreground hover:text-foreground flex cursor-pointer list-none items-center justify-between text-xs font-medium select-none">
            <span>
              {report.playback_context?.ended
                ? t("web.admin.issues.sheet.playbackEnded")
                : t("web.admin.issues.sheet.playback")}
            </span>
            <ChevronDown
              className="size-3.5 transition-transform group-open:rotate-180"
              aria-hidden="true"
            />
          </summary>
          <dl className="mt-2.5 grid grid-cols-2 gap-2.5">
            {playback.map(([label, value]) => (
              <IssueFact key={label} label={label}>
                <span dir="ltr">{value}</span>
              </IssueFact>
            ))}
          </dl>
        </details>
      ) : null}
      {observed.length > 0 ? (
        <details className="border-border/60 bg-muted/25 group rounded-md border px-3 py-2 text-sm">
          <summary className="text-muted-foreground hover:text-foreground flex cursor-pointer list-none items-center justify-between text-xs font-medium select-none">
            <span>{t("web.admin.issues.sheet.observations")}</span>
            <ChevronDown
              className="size-3.5 transition-transform group-open:rotate-180"
              aria-hidden="true"
            />
          </summary>
          <dl className="mt-2.5 grid grid-cols-2 gap-2.5">
            {observed.map(([label, value]) => (
              <IssueFact key={label} label={label}>
                {value}
              </IssueFact>
            ))}
          </dl>
        </details>
      ) : null}
    </li>
  );
}
