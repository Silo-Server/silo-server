import { useId, useState, type ReactNode } from "react";
import { Link } from "react-router";
import { ExternalLink, Send } from "lucide-react";

import type {
  AdminIssueActivity,
  AdminIssueDetail,
  AdminIssuePlayback,
  AdminIssueReport,
} from "@/api/v2/adminIssues";
import { ISSUE_DESCRIPTION_MAX, type IssueStatus } from "@/api/v2/issues";
import { isNotFoundProblem } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { IssueFact } from "@/components/issues/IssueFact";
import { IssueStatusBadge } from "@/components/issues/IssueStatusBadge";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import { Label } from "@/components/ui/label";
import {
  Select,
  SelectContent,
  SelectItem,
  SelectTrigger,
  SelectValue,
} from "@/components/ui/select";
import {
  Sheet,
  SheetContent,
  SheetDescription,
  SheetHeader,
  SheetTitle,
} from "@/components/ui/sheet";
import { Skeleton } from "@/components/ui/skeleton";
import { Textarea } from "@/components/ui/textarea";
import {
  useAdminIssue,
  useAdminIssueAction,
  useDeleteAdminIssue,
} from "@/hooks/queries/admin/issues";
import { numberText, useT, type MessageKey, type Translate } from "@/i18n";
import { formatDateTime } from "@/lib/datetime";
import { formatSessionSubtitle } from "@/lib/mediaFormat";
import {
  formatIssuePosition,
  issueCategoryLabel,
  issueStatusChangeText,
  issueTargetDetail,
  issueTargetTitle,
  issueVersionLabel,
} from "@/lib/issueText";
import { buildItemHref } from "@/lib/mediaNavigation";
import { safeExternalURL } from "@/lib/pluginPresentation";
import { canForwardTracker, TRACKER_STATE_LABELS } from "./issueModel";

const REPLY_ALL = "all";

/** One issue: its reports, timeline, tracker state and actions. */
export function IssueSheet({
  id,
  onOpenChange,
}: {
  id: string | null;
  onOpenChange: (open: boolean) => void;
}) {
  const t = useT();
  const issue = useAdminIssue(id ?? undefined);
  return (
    <Sheet open={id !== null} onOpenChange={onOpenChange}>
      <SheetContent
        side="right"
        className="flex w-full flex-col gap-0 overflow-hidden p-0 sm:max-w-xl"
      >
        {issue.data && issue.data.id === id ? (
          <IssueSheetBody issue={issue.data} onClose={() => onOpenChange(false)} />
        ) : (
          <>
            <SheetHeader className="border-border/70 border-b px-5 py-4">
              <SheetTitle className="text-base font-bold">
                {t("web.admin.issues.sheet.loadingTitle")}
              </SheetTitle>
              <SheetDescription className="sr-only">
                {t("web.admin.issues.sheet.loadingTitle")}
              </SheetDescription>
            </SheetHeader>
            <div className="space-y-3 p-5">
              {issue.isError ? (
                <p className="text-destructive text-sm">
                  {isNotFoundProblem(issue.error)
                    ? t("web.admin.issues.sheet.notFound")
                    : issue.error instanceof Error
                      ? issue.error.message
                      : t("web.admin.issues.sheet.loadFailed")}
                </p>
              ) : (
                <>
                  <Skeleton className="h-6 w-2/3" />
                  <Skeleton className="h-24 w-full" />
                  <Skeleton className="h-40 w-full" />
                </>
              )}
            </div>
          </>
        )}
      </SheetContent>
    </Sheet>
  );
}

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="space-y-2">
      <h3 className="text-muted-foreground text-xs font-semibold tracking-wide uppercase">
        {title}
      </h3>
      {children}
    </section>
  );
}

// A dialog acts on the issue as it was when it opened, by that version's
// ETag: a report that joins meanwhile makes the action answer with the edit
// conflict instead of going through unseen.
type StatusPrompt = { status: Exclude<IssueStatus, "open">; etag: string } | null;

function IssueSheetBody({ issue, onClose }: { issue: AdminIssueDetail; onClose: () => void }) {
  const t = useT();
  const action = useAdminIssueAction(issue.id);
  const remove = useDeleteAdminIssue();
  const [prompt, setPrompt] = useState<StatusPrompt>(null);
  const [deleteEtag, setDeleteEtag] = useState<string | null>(null);
  const [replyTo, setReplyTo] = useState<string>(REPLY_ALL);
  const detail = issueTargetDetail(issue.target);
  const hasVersions = issue.target.kind === "movie" || issue.target.kind === "episode";
  const reporterName = (reportId?: string) =>
    issue.reports.find((report) => report.id === reportId)?.reporter_name;
  const busy = action.isPending || remove.isPending;

  return (
    <>
      <SheetHeader className="border-border/70 border-b px-5 py-4">
        <div className="min-w-0 space-y-1 pe-8">
          <SheetTitle className="bidi-text truncate text-base font-bold" dir="auto">
            {issue.target.content_id ? (
              <Link
                to={buildItemHref({ contentId: issue.target.content_id })}
                className="hover:underline"
              >
                {issueTargetTitle(issue.target)}
              </Link>
            ) : (
              issueTargetTitle(issue.target)
            )}
          </SheetTitle>
          {/* The category badge below already names the category; without a
              season or episode the description is for screen readers only. */}
          <SheetDescription className={detail ? "truncate text-xs" : "sr-only"} dir="auto">
            {detail ?? issueCategoryLabel(issue.category)}
          </SheetDescription>
          <div className="flex flex-wrap items-center gap-2 pt-1">
            <IssueStatusBadge status={issue.status} />
            <Badge variant="secondary">{issueCategoryLabel(issue.category)}</Badge>
          </div>
        </div>
      </SheetHeader>

      <div className="flex-1 space-y-6 overflow-y-auto px-5 py-4">
        <dl className="grid grid-cols-2 gap-3">
          {hasVersions ? (
            <IssueFact label={t("web.admin.issues.sheet.version")}>
              {issueVersionLabel(issue.version)}
            </IssueFact>
          ) : null}
          <IssueFact label={t("web.admin.issues.sheet.reports")}>
            {numberText(issue.report_count)}
          </IssueFact>
          <IssueFact label={t("web.admin.issues.sheet.created")}>
            {formatDateTime(issue.created_at, { dateStyle: "medium", seconds: false })}
          </IssueFact>
          <IssueFact label={t("web.admin.issues.sheet.updated")}>
            {formatDateTime(issue.updated_at, { dateStyle: "medium", seconds: false })}
          </IssueFact>
        </dl>
        {issue.resolution_note ? (
          <div className="bg-muted/50 rounded-md p-3">
            <p className="text-muted-foreground text-xs">{t("web.admin.issues.sheet.note")}</p>
            <p className="text-sm whitespace-pre-wrap" dir="auto">
              {issue.resolution_note}
            </p>
          </div>
        ) : null}

        <div className="flex flex-wrap gap-2">
          {issue.status === "open" ? (
            <>
              <Button
                size="sm"
                disabled={busy}
                onClick={() => setPrompt({ status: "resolved", etag: issue.etag })}
              >
                {t("web.admin.issues.sheet.resolve")}
              </Button>
              <Button
                size="sm"
                variant="outline"
                disabled={busy}
                onClick={() => setPrompt({ status: "dismissed", etag: issue.etag })}
              >
                {t("web.admin.issues.sheet.dismiss")}
              </Button>
            </>
          ) : (
            <Button
              size="sm"
              variant="outline"
              disabled={busy}
              onClick={() => action.mutate({ action: "status", status: "open", etag: issue.etag })}
            >
              {t("web.admin.issues.sheet.reopen")}
            </Button>
          )}
          <Button
            size="sm"
            variant="ghost"
            className="text-destructive ms-auto"
            disabled={busy}
            onClick={() => setDeleteEtag(issue.etag)}
          >
            {t("web.admin.issues.sheet.delete")}
          </Button>
        </div>

        <TrackerSection
          issue={issue}
          busy={busy}
          onForward={() => action.mutate({ action: "forward" })}
        />

        <Section title={t("web.admin.issues.sheet.reportsHeading")}>
          <ul className="space-y-3">
            {issue.reports.map((report) => (
              <ReportCard key={report.id} report={report} onReply={() => setReplyTo(report.id)} />
            ))}
          </ul>
        </Section>

        <Section title={t("web.admin.issues.sheet.timeline")}>
          {issue.activity.length === 0 ? (
            <p className="text-muted-foreground text-sm">
              {t("web.admin.issues.sheet.noActivity")}
            </p>
          ) : (
            <ol className="border-border space-y-4 border-s ps-4">
              {issue.activity.map((entry) => (
                <ActivityItem key={entry.id} entry={entry} reporterName={reporterName} />
              ))}
            </ol>
          )}
        </Section>

        <ReplyForm
          reports={issue.reports}
          replyTo={replyTo}
          onReplyToChange={setReplyTo}
          pending={action.isPending}
          onSend={(body, done) =>
            action.mutate(
              {
                action: "reply",
                body,
                reportId: replyTo === REPLY_ALL ? undefined : replyTo,
              },
              { onSuccess: done },
            )
          }
        />
      </div>

      <StatusNoteDialog
        prompt={prompt}
        pending={action.isPending}
        onOpenChange={(open) => {
          if (!open) setPrompt(null);
        }}
        onConfirm={(note) => {
          if (!prompt) return;
          action.mutate(
            { action: "status", status: prompt.status, note: note || undefined, etag: prompt.etag },
            { onSuccess: () => setPrompt(null) },
          );
        }}
      />
      <ConfirmDialog
        open={deleteEtag !== null}
        onOpenChange={(open) => {
          if (!open) setDeleteEtag(null);
        }}
        title={t("web.admin.issues.sheet.deleteConfirm.title")}
        description={t("web.admin.issues.sheet.deleteConfirm.description")}
        confirmLabel={t("web.admin.issues.sheet.delete")}
        variant="destructive"
        irreversible
        isPending={remove.isPending}
        onConfirm={() => {
          if (deleteEtag === null) return;
          remove.mutate(
            { id: issue.id, etag: deleteEtag },
            {
              onSuccess: () => {
                setDeleteEtag(null);
                onClose();
              },
            },
          );
        }}
      />
    </>
  );
}

function TrackerSection({
  issue,
  busy,
  onForward,
}: {
  issue: AdminIssueDetail;
  busy: boolean;
  onForward: () => void;
}) {
  const t = useT();
  const tracker = issue.tracker;
  if (tracker.state === "none") return null;
  return (
    <Section title={t("web.admin.issues.sheet.tracker")}>
      <dl className="grid grid-cols-2 gap-3">
        <IssueFact label={t("web.admin.issues.sheet.trackerState")}>
          {t(TRACKER_STATE_LABELS[tracker.state])}
        </IssueFact>
        {tracker.synced_at ? (
          <IssueFact label={t("web.admin.issues.sheet.trackerSynced")}>
            {formatDateTime(tracker.synced_at, { dateStyle: "medium", seconds: false })}
          </IssueFact>
        ) : null}
        {tracker.external_id ? (
          <IssueFact label={t("web.admin.issues.sheet.trackerId")}>
            {safeExternalURL(tracker.external_url) ? (
              <a
                href={safeExternalURL(tracker.external_url)}
                target="_blank"
                rel="noreferrer noopener"
                className="inline-flex items-center gap-1 underline underline-offset-2"
              >
                {tracker.external_id}
                <ExternalLink className="size-3" aria-hidden="true" />
              </a>
            ) : (
              tracker.external_id
            )}
          </IssueFact>
        ) : null}
      </dl>
      {tracker.last_error ? (
        <p className="text-destructive text-sm break-words">
          {t("web.admin.issues.sheet.trackerError", { error: tracker.last_error })}
        </p>
      ) : null}
      {issue.status === "open" && canForwardTracker(tracker.state) ? (
        <Button size="sm" variant="outline" disabled={busy} onClick={onForward}>
          <Send aria-hidden="true" />
          {t("web.admin.issues.sheet.forward")}
        </Button>
      ) : null}
    </Section>
  );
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

function ReportCard({ report, onReply }: { report: AdminIssueReport; onReply: () => void }) {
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
  return (
    <li className="border-border space-y-2 rounded-md border p-3">
      <div className="flex items-start justify-between gap-2">
        <div className="min-w-0">
          <p className="truncate text-sm font-medium" dir="auto">
            {report.reporter_name}
          </p>
          <p className="text-muted-foreground text-xs">
            {report.position_ms != null
              ? t("web.admin.issues.sheet.reportedAtPosition", {
                  date: formatDateTime(report.created_at, { dateStyle: "medium", seconds: false }),
                  position: formatIssuePosition(report.position_ms),
                })
              : formatDateTime(report.created_at, { dateStyle: "medium", seconds: false })}
          </p>
        </div>
        <Button size="sm" variant="ghost" className="shrink-0" onClick={onReply}>
          {t("web.admin.issues.sheet.replyToReport")}
        </Button>
      </div>
      {report.description ? (
        <p className="text-sm whitespace-pre-wrap" dir="auto">
          {report.description}
        </p>
      ) : (
        <p className="text-muted-foreground text-sm italic">
          {t("web.admin.issues.sheet.noDescription")}
        </p>
      )}
      {playback.length > 0 ? (
        <details className="text-sm">
          <summary className="text-muted-foreground cursor-pointer text-xs font-medium">
            {report.playback_context?.ended
              ? t("web.admin.issues.sheet.playbackEnded")
              : t("web.admin.issues.sheet.playback")}
          </summary>
          <dl className="mt-2 grid grid-cols-2 gap-2">
            {playback.map(([label, value]) => (
              <IssueFact key={label} label={label}>
                <span dir="ltr">{value}</span>
              </IssueFact>
            ))}
          </dl>
        </details>
      ) : null}
      {observed.length > 0 ? (
        <details className="text-sm">
          <summary className="text-muted-foreground cursor-pointer text-xs font-medium">
            {t("web.admin.issues.sheet.observations")}
          </summary>
          <dl className="mt-2 grid grid-cols-2 gap-2">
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

/** Whether a comment shared with the tracker reached it. */
const RELAY_STATE_LABELS = {
  pending: "web.admin.issues.relay.pending",
  sent: "web.admin.issues.relay.sent",
  failed: "web.admin.issues.relay.failed",
  canceled: "web.admin.issues.relay.canceled",
} as const satisfies Record<NonNullable<AdminIssueActivity["relay_state"]>, MessageKey>;

function activityAuthor(
  t: Translate,
  entry: AdminIssueActivity,
  reporterName: (reportId?: string) => string | undefined,
): string {
  switch (entry.author) {
    case "reporter":
      return (
        entry.author_name ||
        reporterName(entry.report_id) ||
        t("web.admin.issues.activity.reporter")
      );
    case "admin":
      return entry.author_name || t("web.issues.activity.author.admin");
    case "tracker":
      return entry.author_name || t("web.admin.issues.activity.tracker");
    default:
      return t("web.issues.activity.author.system");
  }
}

function audienceLabel(
  t: Translate,
  entry: AdminIssueActivity,
  reporterName: (reportId?: string) => string | undefined,
): string {
  switch (entry.audience) {
    case "reporters":
      return t("web.admin.issues.audience.everyone");
    case "report":
      return t("web.admin.issues.audience.oneReporter", {
        name: reporterName(entry.report_id) ?? t("web.admin.issues.activity.reporter"),
      });
    default:
      return t("web.admin.issues.audience.admins");
  }
}

function ActivityItem({
  entry,
  reporterName,
}: {
  entry: AdminIssueActivity;
  reporterName: (reportId?: string) => string | undefined;
}) {
  const t = useT();
  return (
    <li className="space-y-1">
      <div className="flex flex-wrap items-center gap-2">
        <p className="text-muted-foreground text-xs">
          {t("web.issues.activity.byline", {
            author: (
              <span className="text-foreground font-medium" dir="auto">
                {activityAuthor(t, entry, reporterName)}
              </span>
            ),
            date: formatDateTime(entry.created_at, { dateStyle: "medium", seconds: false }),
          })}
        </p>
        <Badge variant="outline" className="text-[0.625rem]">
          {audienceLabel(t, entry, reporterName)}
        </Badge>
        {entry.relay_state ? (
          <Badge variant="secondary" className="text-[0.625rem]">
            {t(RELAY_STATE_LABELS[entry.relay_state])}
          </Badge>
        ) : null}
      </div>
      {entry.kind === "status" ? (
        <p className="text-sm font-medium">{issueStatusChangeText(entry.status_to)}</p>
      ) : null}
      {entry.body ? (
        <p className="text-sm whitespace-pre-wrap" dir="auto">
          {entry.body}
        </p>
      ) : null}
    </li>
  );
}

function ReplyForm({
  reports,
  replyTo,
  onReplyToChange,
  pending,
  onSend,
}: {
  reports: AdminIssueReport[];
  replyTo: string;
  onReplyToChange: (value: string) => void;
  pending: boolean;
  onSend: (body: string, done: () => void) => void;
}) {
  const t = useT();
  const id = useId();
  const toId = useId();
  const [body, setBody] = useState("");
  const trimmed = body.trim();
  const tooLong = body.length > ISSUE_DESCRIPTION_MAX;
  const target = reports.some((report) => report.id === replyTo) ? replyTo : REPLY_ALL;
  return (
    <form
      className="border-border space-y-2 border-t pt-4"
      onSubmit={(event) => {
        event.preventDefault();
        if (!trimmed || tooLong) return;
        onSend(trimmed, () => setBody(""));
      }}
    >
      <Label htmlFor={id}>{t("web.admin.issues.reply.label")}</Label>
      <div className="flex items-center gap-2">
        <Label htmlFor={toId} className="text-muted-foreground shrink-0 text-xs font-normal">
          {t("web.admin.issues.reply.to")}
        </Label>
        <Select value={target} onValueChange={onReplyToChange}>
          <SelectTrigger id={toId} size="sm" className="min-w-0 flex-1">
            <SelectValue />
          </SelectTrigger>
          <SelectContent>
            <SelectItem value={REPLY_ALL}>{t("web.admin.issues.reply.everyone")}</SelectItem>
            {reports.map((report) => (
              <SelectItem key={report.id} value={report.id}>
                {t("web.admin.issues.reply.onlyReporter", { name: report.reporter_name })}
              </SelectItem>
            ))}
          </SelectContent>
        </Select>
      </div>
      <Textarea
        id={id}
        value={body}
        disabled={pending}
        aria-invalid={tooLong || undefined}
        placeholder={t("web.admin.issues.reply.placeholder")}
        onChange={(event) => setBody(event.target.value)}
      />
      {tooLong ? (
        <p className="text-destructive text-xs">
          {t("web.admin.issues.reply.tooLong", { max: ISSUE_DESCRIPTION_MAX })}
        </p>
      ) : null}
      <Button type="submit" size="sm" disabled={pending || !trimmed || tooLong}>
        {t("web.admin.issues.reply.send")}
      </Button>
    </form>
  );
}

/** Asks for the optional note a resolve or dismiss shows the reporters. */
function StatusNoteDialog({
  prompt,
  pending,
  onOpenChange,
  onConfirm,
}: {
  prompt: StatusPrompt;
  pending: boolean;
  onOpenChange: (open: boolean) => void;
  onConfirm: (note: string) => void;
}) {
  return (
    <Dialog open={prompt !== null} onOpenChange={onOpenChange}>
      <DialogContent>
        {prompt ? (
          <StatusNoteForm
            status={prompt.status}
            pending={pending}
            onCancel={() => onOpenChange(false)}
            onConfirm={onConfirm}
          />
        ) : null}
      </DialogContent>
    </Dialog>
  );
}

function StatusNoteForm({
  status,
  pending,
  onCancel,
  onConfirm,
}: {
  status: Exclude<IssueStatus, "open">;
  pending: boolean;
  onCancel: () => void;
  onConfirm: (note: string) => void;
}) {
  const t = useT();
  const id = useId();
  const [note, setNote] = useState("");
  const tooLong = note.length > ISSUE_DESCRIPTION_MAX;
  const resolving = status === "resolved";
  return (
    <form
      className="grid gap-4"
      onSubmit={(event) => {
        event.preventDefault();
        if (!tooLong) onConfirm(note.trim());
      }}
    >
      <DialogHeader>
        <DialogTitle>
          {resolving
            ? t("web.admin.issues.statusDialog.resolveTitle")
            : t("web.admin.issues.statusDialog.dismissTitle")}
        </DialogTitle>
        <DialogDescription>{t("web.admin.issues.statusDialog.description")}</DialogDescription>
      </DialogHeader>
      <div className="grid gap-2">
        <Label htmlFor={id}>{t("web.admin.issues.statusDialog.noteLabel")}</Label>
        <Textarea
          id={id}
          value={note}
          aria-invalid={tooLong || undefined}
          onChange={(event) => setNote(event.target.value)}
        />
        {tooLong ? (
          <p className="text-destructive text-xs">
            {t("web.admin.issues.reply.tooLong", { max: ISSUE_DESCRIPTION_MAX })}
          </p>
        ) : null}
      </div>
      <DialogFooter>
        <Button type="button" variant="ghost" onClick={onCancel}>
          {t("common.cancel")}
        </Button>
        <Button type="submit" disabled={pending || tooLong}>
          {resolving ? t("web.admin.issues.sheet.resolve") : t("web.admin.issues.sheet.dismiss")}
        </Button>
      </DialogFooter>
    </form>
  );
}
