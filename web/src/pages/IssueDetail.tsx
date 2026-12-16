import { useId, useState, type ReactNode } from "react";
import { Link, useNavigate, useParams } from "react-router";
import { ArrowLeft } from "lucide-react";
import { toast } from "sonner";

import {
  isIssueReopenConflict,
  ISSUE_DESCRIPTION_MAX,
  type IssueActivityEntry,
  type IssueReport,
} from "@/api/v2/issues";
import { isNotFoundProblem } from "@/api/v2/request";
import { ConfirmDialog } from "@/components/ConfirmDialog";
import { IssueFact } from "@/components/issues/IssueFact";
import { IssueStatusBadge } from "@/components/issues/IssueStatusBadge";
import { Button } from "@/components/ui/button";
import { Label } from "@/components/ui/label";
import { Skeleton } from "@/components/ui/skeleton";
import { Textarea } from "@/components/ui/textarea";
import { useIssueReport, useIssueReportAction, useIssueStatus } from "@/hooks/queries/issues";
import { useDocumentTitle } from "@/hooks/useDocumentTitle";
import { useT, type Translate } from "@/i18n";
import { formatDate, formatDateTime } from "@/lib/datetime";
import {
  formatIssuePosition,
  issueCategoryLabel,
  issueStatusChangeText,
  issueTargetDetail,
  issueTargetTitle,
  issueVersionLabel,
} from "@/lib/issueText";
import { buildItemHref } from "@/lib/mediaNavigation";

/** One of the viewer's issues, with its timeline and actions. */
export default function IssueDetail() {
  const t = useT();
  useDocumentTitle(t("web.issues.page.title"));
  const { id } = useParams<{ id: string }>();
  const report = useIssueReport(id);

  return (
    <div className="mx-auto w-full max-w-3xl px-4 py-8 sm:px-6">
      <Button variant="ghost" size="sm" asChild className="text-muted-foreground -ms-2 mb-4">
        <Link to="/issues">
          <ArrowLeft className="size-4" aria-hidden="true" />
          {t("web.issues.detail.back")}
        </Link>
      </Button>
      {report.isPending ? (
        <div className="space-y-3">
          <Skeleton className="h-8 w-2/3" />
          <Skeleton className="h-24 w-full" />
          <Skeleton className="h-40 w-full" />
        </div>
      ) : report.isError ? (
        <div className="border-border bg-card flex flex-col items-center gap-3 rounded-lg border px-4 py-10 text-center">
          <p className="text-sm">
            {isNotFoundProblem(report.error)
              ? t("web.issues.detail.notFound")
              : t("web.issues.detail.loadFailed")}
          </p>
          {!isNotFoundProblem(report.error) ? (
            <Button variant="outline" size="sm" onClick={() => void report.refetch()}>
              {t("common.tryAgain")}
            </Button>
          ) : null}
        </div>
      ) : (
        <IssueReportView report={report.data} />
      )}
    </div>
  );
}

function IssueReportView({ report }: { report: IssueReport }) {
  const t = useT();
  const navigate = useNavigate();
  const status = useIssueStatus();
  const action = useIssueReportAction(report.id);
  const [confirmWithdraw, setConfirmWithdraw] = useState(false);
  const target = report.target;
  const detail = report.receipt ? null : issueTargetDetail(target);
  const closed = report.status !== "open";
  const hasVersions = target.kind === "movie" || target.kind === "episode";

  function run(input: Parameters<typeof action.mutate>[0], onSuccess?: () => void) {
    action.mutate(input, {
      onSuccess,
      onError: (error) => {
        if (input.action === "reopen" && isIssueReopenConflict(error)) {
          toast.error(t("web.issues.detail.reopenConflict"));
        } else {
          toast.error(error instanceof Error ? error.message : t("web.issues.detail.actionFailed"));
        }
      },
    });
  }

  return (
    <div className="space-y-6">
      <header className="space-y-2">
        <div className="flex flex-wrap items-center gap-2">
          <IssueStatusBadge status={report.status} />
          <span className="text-muted-foreground text-sm">
            {issueCategoryLabel(report.category)}
          </span>
        </div>
        {report.receipt ? (
          <>
            <h1 className="text-2xl font-semibold">{t("web.issues.receipt.title")}</h1>
            <p className="text-muted-foreground text-sm">{t("web.issues.receipt.detail")}</p>
          </>
        ) : (
          <>
            <h1 className="bidi-text text-2xl font-semibold break-words">
              {target.content_id ? (
                <Link
                  to={buildItemHref({ contentId: target.content_id })}
                  className="hover:underline"
                >
                  {issueTargetTitle(target)}
                </Link>
              ) : (
                issueTargetTitle(target)
              )}
            </h1>
            {detail ? <p className="text-muted-foreground bidi-text text-sm">{detail}</p> : null}
          </>
        )}
      </header>

      <dl className="border-border bg-card grid grid-cols-2 gap-4 rounded-lg border p-4 sm:grid-cols-3">
        {!report.receipt && hasVersions ? (
          <IssueFact label={t("web.issues.detail.version")}>
            {issueVersionLabel(report.version)}
          </IssueFact>
        ) : null}
        {!report.receipt && report.position_ms != null ? (
          <IssueFact label={t("web.issues.detail.position")}>
            {formatIssuePosition(report.position_ms)}
          </IssueFact>
        ) : null}
        <IssueFact label={t("web.issues.detail.reported")}>
          {formatDate(report.created_at, "medium")}
        </IssueFact>
        <IssueFact label={t("web.issues.detail.updated")}>
          {formatDate(report.updated_at, "medium")}
        </IssueFact>
        {report.resolved_at ? (
          <IssueFact
            label={
              report.status === "dismissed"
                ? t("web.issues.detail.dismissedAt")
                : t("web.issues.detail.resolvedAt")
            }
          >
            {formatDate(report.resolved_at, "medium")}
          </IssueFact>
        ) : null}
      </dl>

      {!report.receipt && report.description ? (
        <section className="space-y-1">
          <h2 className="text-sm font-semibold">{t("web.issues.detail.yourDescription")}</h2>
          <p className="text-sm whitespace-pre-wrap" dir="auto">
            {report.description}
          </p>
          {report.playback_attached ? (
            <p className="text-muted-foreground text-xs">
              {t("web.issues.detail.playbackAttached")}
            </p>
          ) : null}
        </section>
      ) : !report.receipt && report.playback_attached ? (
        <p className="text-muted-foreground text-xs">{t("web.issues.detail.playbackAttached")}</p>
      ) : null}

      {!report.receipt && closed && report.resolution_note ? (
        <section className="bg-muted/50 space-y-1 rounded-lg p-4">
          <h2 className="text-sm font-semibold">{t("web.issues.detail.adminNote")}</h2>
          <p className="text-sm whitespace-pre-wrap" dir="auto">
            {report.resolution_note}
          </p>
        </section>
      ) : null}

      {!report.receipt && (report.activity?.length ?? 0) > 0 ? (
        <section className="space-y-3">
          <h2 className="text-sm font-semibold">{t("web.issues.detail.timeline")}</h2>
          <ol className="border-border space-y-4 border-s ps-4">
            {report.activity!.map((entry) => (
              <ActivityItem key={entry.id} entry={entry} />
            ))}
          </ol>
        </section>
      ) : null}

      {!report.receipt && closed ? (
        <div className="border-border bg-card flex flex-wrap items-center justify-between gap-3 rounded-lg border p-4">
          <p className="text-sm">{t("web.issues.detail.reopenHint")}</p>
          <Button
            variant="outline"
            size="sm"
            disabled={action.isPending}
            onClick={() =>
              run({ action: "reopen" }, () => toast.success(t("web.issues.detail.reopened")))
            }
          >
            {t("web.issues.detail.reopen")}
          </Button>
        </div>
      ) : null}

      {!report.receipt && status.data?.state === "available" && status.data.comments_supported ? (
        <CommentForm
          pending={action.isPending}
          sharedWithTracker={report.comments_shared_with_tracker}
          onSubmit={(body, done) =>
            run(
              { action: "comment", body, sharingShown: report.comments_shared_with_tracker },
              done,
            )
          }
        />
      ) : null}

      <div className="grid gap-4 sm:grid-cols-2">
        {!closed && !report.receipt ? (
          <ExitAction hint={t("web.issues.detail.fixedForMeHint")}>
            <Button
              variant="outline"
              disabled={action.isPending}
              onClick={() =>
                run({ action: "resolve" }, () => toast.success(t("web.issues.detail.fixedThanks")))
              }
            >
              {t("web.issues.detail.fixedForMe")}
            </Button>
          </ExitAction>
        ) : null}
        <ExitAction hint={t("web.issues.detail.withdrawHint")}>
          <Button
            variant="ghost"
            className="text-destructive -ms-3"
            disabled={action.isPending}
            onClick={() => setConfirmWithdraw(true)}
          >
            {t("web.issues.detail.withdraw")}
          </Button>
        </ExitAction>
      </div>

      <ConfirmDialog
        open={confirmWithdraw}
        onOpenChange={setConfirmWithdraw}
        title={t("web.issues.detail.withdrawConfirm.title")}
        description={t("web.issues.detail.withdrawConfirm.description")}
        confirmLabel={t("web.issues.detail.withdraw")}
        variant="destructive"
        isPending={action.isPending}
        onConfirm={() =>
          run({ action: "withdraw" }, () => {
            setConfirmWithdraw(false);
            toast.success(t("web.issues.detail.withdrawn"));
            navigate("/issues", { replace: true });
          })
        }
      />
    </div>
  );
}

/** A closing action with a line saying what it does, so the two read apart. */
function ExitAction({ hint, children }: { hint: string; children: ReactNode }) {
  return (
    <div className="flex flex-col items-start gap-1">
      {children}
      <p className="text-muted-foreground text-xs">{hint}</p>
    </div>
  );
}

function authorLabel(t: Translate, entry: IssueActivityEntry): string {
  switch (entry.author) {
    case "you":
      return t("web.issues.activity.author.you");
    // Viewers never see the admins' issue tracker: the server sends its
    // entries as the admin's.
    case "admin":
      return entry.author_name || t("web.issues.activity.author.admin");
    default:
      return t("web.issues.activity.author.system");
  }
}

function ActivityItem({ entry }: { entry: IssueActivityEntry }) {
  const t = useT();
  return (
    <li className="space-y-1">
      <p className="text-muted-foreground text-xs">
        {t("web.issues.activity.byline", {
          author: (
            <span className="text-foreground font-medium" dir="auto">
              {authorLabel(t, entry)}
            </span>
          ),
          date: formatDateTime(entry.created_at, { dateStyle: "medium", seconds: false }),
        })}
      </p>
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

function CommentForm({
  pending,
  sharedWithTracker,
  onSubmit,
}: {
  pending: boolean;
  sharedWithTracker: boolean;
  onSubmit: (body: string, done: () => void) => void;
}) {
  const t = useT();
  const id = useId();
  const [body, setBody] = useState("");
  const trimmed = body.trim();
  const tooLong = body.length > ISSUE_DESCRIPTION_MAX;
  return (
    <form
      className="space-y-2"
      onSubmit={(event) => {
        event.preventDefault();
        if (!trimmed || tooLong) return;
        onSubmit(trimmed, () => setBody(""));
      }}
    >
      <Label htmlFor={id}>{t("web.issues.detail.commentLabel")}</Label>
      <Textarea
        id={id}
        value={body}
        disabled={pending}
        aria-invalid={tooLong || undefined}
        // "Only you and the admins see comments" isn't true once they also
        // go to the tracker; the notice below says where they go instead.
        placeholder={sharedWithTracker ? undefined : t("web.issues.detail.commentPlaceholder")}
        onChange={(event) => setBody(event.target.value)}
      />
      {tooLong ? (
        <p className="text-destructive text-xs">
          {t("web.issues.report.noteTooLong", { max: ISSUE_DESCRIPTION_MAX })}
        </p>
      ) : null}
      {sharedWithTracker ? (
        <p className="text-muted-foreground text-xs">
          {t("web.issues.detail.commentSharedWithTracker")}
        </p>
      ) : null}
      <Button type="submit" size="sm" disabled={pending || !trimmed || tooLong}>
        {t("web.issues.detail.commentSend")}
      </Button>
    </form>
  );
}
