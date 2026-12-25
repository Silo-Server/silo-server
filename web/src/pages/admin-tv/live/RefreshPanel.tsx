import { CircleAlert, CircleCheck, Loader2, PauseCircle, RefreshCw } from "lucide-react";

import type { AdminTvJob, AdminTvSourceTestResult } from "@/api/v2/adminTvLive";
import { readableErrorText } from "@/api/v2/request";
import { Button } from "@/components/ui/button";
import { useAdminTvSettings } from "@/hooks/queries/admin/tv";
import { numberText, useT, type Translate } from "@/i18n";
import { pathInText } from "@/lib/pathInText";
import { cn } from "@/lib/utils";
import { DetailCard } from "@/pages/admin-users/detail/ui";

import { JOB_GIVE_UP_MS } from "./liveLogic";
import type { RefreshState } from "./liveQueries";
import { NO_NUMBER } from "../tvText";
import { SourceAddress } from "./StoredAddress";
import { failureReason, sourceDate, sourceStateText, type AnySource } from "./sourceHealth";
import { counted, FAILURE_TEXT, heldText, REJECT_TEXT, refreshEveryText } from "./liveText";

/** What a test found, in words: the count and what was left out, or why it failed. */
export function TestResult({
  result,
  file,
}: {
  result: AdminTvSourceTestResult;
  /** The file the test was of, to name when it is not there. */
  file?: string;
}) {
  const t = useT();
  if (!result.ok) {
    // The list itself was read, and one of the channels on it is refused.
    const channelsBlocked = result.failure === "blocked_address" && result.channel_count > 0;
    return (
      <div role="alert" className="space-y-1 text-sm">
        <p className="text-destructive flex items-start gap-2">
          <CircleAlert className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
          {result.failure === "file_not_found" && file
            ? t("web.admin.tv.live.failure.fileNotFoundTest", { file: pathInText(file) })
            : t(
                channelsBlocked
                  ? "web.admin.tv.live.failure.blockedChannels"
                  : FAILURE_TEXT[result.failure ?? "unreachable"],
              )}
        </p>
        <Rejected rejected={result.rejected} />
      </div>
    );
  }
  return (
    <div role="status" className="space-y-1 text-sm">
      <p className="flex items-start gap-2">
        <CircleCheck className="text-success mt-0.5 size-4 shrink-0" aria-hidden="true" />
        <span className="flex flex-wrap gap-x-1.5">
          <span>{t("web.admin.tv.live.test.ok", counted(result.channel_count))}</span>
          {result.model ? (
            <span>{t("web.admin.tv.live.test.model", { model: result.model })}</span>
          ) : null}
          {result.capacity > 0 ? (
            <span>{t("web.admin.tv.live.test.capacity", counted(result.capacity))}</span>
          ) : null}
        </span>
      </p>
      <Rejected rejected={result.rejected} />
    </div>
  );
}

function Rejected({ rejected }: { rejected: AdminTvSourceTestResult["rejected"] }) {
  const t = useT();
  // A reason this build has no text for is left out.
  const known = rejected.flatMap(({ reason, count }) => {
    const text = REJECT_TEXT[reason];
    return text ? [{ reason, count, text }] : [];
  });
  if (known.length === 0) return null;
  return (
    <ul className="text-muted-foreground list-disc space-y-0.5 ps-9 text-xs">
      {known.map(({ reason, count, text }) => (
        <li key={reason}>{t(text, counted(count))}</li>
      ))}
    </ul>
  );
}

function JobOutcome({ job }: { job: AdminTvJob }) {
  const t = useT();
  if (job.held)
    return (
      <p role="status" className="text-warning-label text-sm">
        {heldText(t, job.held, job.kind === "guide_refresh")}
      </p>
    );
  if (job.state === "failed")
    return (
      <div role="alert" className="text-destructive space-y-1 text-sm">
        <p>
          {t("web.admin.tv.live.refresh.failed", {
            reason: t(FAILURE_TEXT[job.failure ?? "unreachable"]),
          })}
        </p>
        {job.forced ? <p>{t("web.admin.tv.live.held.forcedFailed")}</p> : null}
      </div>
    );
  if (job.refresh)
    return (
      <div role="status" className="space-y-1 text-sm">
        <p>
          {t("web.admin.tv.live.refresh.sourceDone", {
            added: counted(job.refresh.added).count_text,
            updated: counted(job.refresh.updated).count_text,
            unchanged: counted(job.refresh.unchanged).count_text,
            absent: counted(job.refresh.absent).count_text,
          })}
        </p>
        {job.refresh.removed > 0 ? (
          <p>{t("web.admin.tv.live.refresh.removed", counted(job.refresh.removed))}</p>
        ) : null}
        <Rejected rejected={job.refresh.rejected} />
      </div>
    );
  if (job.publish)
    return (
      <div role="status" className="space-y-1 text-sm">
        <p>
          {t("web.admin.tv.live.refresh.guideDone", {
            channels: counted(job.publish.channels).count_text,
            programs: counted(job.publish.programs).count_text,
          })}
        </p>
        {job.publish.capped > 0 ? (
          <p className="text-muted-foreground text-xs">
            {t("web.admin.tv.live.refresh.guideCapped", counted(job.publish.capped))}
          </p>
        ) : null}
      </div>
    );
  return (
    <p role="status" className="text-sm">
      {t("web.admin.tv.live.refresh.done")}
    </p>
  );
}

function nextTryText(t: Translate, source: AnySource): string {
  // Without a planned time, only a source nothing reads by itself waits for the administrator.
  if (!source.next_retry_at)
    return !source.enabled || source.refresh_interval_seconds === 0
      ? t("web.admin.tv.live.failing.nextTryNone")
      : NO_NUMBER;
  return Date.parse(source.next_retry_at) > Date.now()
    ? sourceDate(source.next_retry_at)
    : t("web.admin.tv.live.failing.nextTryNow");
}

/**
 * The state of a source or a guide source and the button that reads it again.
 * A refresh is a job: the panel follows it and says what it did. When the
 * server no longer knows the job, that is said as such, not as a failure, and
 * the status above is what was read again.
 */
export function RefreshPanel({
  review = false,
  headingId,
  source,
  facts,
  refresh,
  onRefresh,
  refreshing,
  canRefresh,
  held,
  notice,
}: {
  review?: boolean;
  headingId: string;
  source: AnySource;
  /** Counts shown beside the status: channels, programs. */
  facts: string[];
  refresh: RefreshState;
  onRefresh: () => void;
  refreshing: boolean;
  /** False while there is nothing to read: no address is stored. */
  canRefresh: boolean;
  /**
   * While the status is held: what the held refresh read, since when, and
   * the action that applies it anyway (after its own confirmation).
   */
  held?: { text: string; again: string; onApply: () => void };
  /** A warning that stands while the source is as it is, such as a stalled removal. */
  notice?: string;
}) {
  const t = useT();
  const importDir = useAdminTvSettings().data?.value.import_dir;
  const { status, last_refresh_at: lastAt, last_success_at: workedAt } = source;
  const failing = status === "failed";
  const reason = failureReason(t, source, importDir);
  const never = t("web.admin.tv.live.refresh.never");
  const result = refresh.phase === "readFailed" ? refresh.result : refresh;
  return (
    <DetailCard
      title={t("web.admin.tv.live.refresh.title")}
      headingId={headingId}
      actions={
        <Button
          type="button"
          variant={review ? "default" : "outline"}
          disabled={refreshing || !canRefresh}
          onClick={onRefresh}
        >
          {refreshing ? (
            <Loader2 className="size-4 animate-spin" aria-hidden="true" />
          ) : (
            <RefreshCw className="size-4" aria-hidden="true" />
          )}
          {refreshing
            ? t("web.admin.tv.live.refresh.running")
            : t(review ? "web.admin.tv.setup.review" : "web.admin.tv.live.refresh.now")}
        </Button>
      }
    >
      <div className="space-y-3 p-4 sm:p-5">
        <dl className="grid grid-cols-[auto_minmax(0,1fr)] gap-x-4 gap-y-2 text-xs sm:text-sm lg:grid-cols-[auto_minmax(0,1fr)_auto_minmax(0,1fr)]">
          <dt className="text-muted-foreground">{t("web.admin.tv.live.refresh.status")}</dt>
          <dd
            className={cn(
              "grid gap-0.5",
              // Why it fails takes the panel's width: it is a sentence, not a value.
              reason && "lg:col-span-3",
              failing && "text-destructive",
              status === "held" && "text-warning-label",
            )}
          >
            <span>{sourceStateText(t, source)}</span>
            {reason ? <span>{reason}</span> : null}
          </dd>
          {failing ? (
            <>
              {/* A failed try is no news of the source: what matters is when it last worked. */}
              <dt className="text-muted-foreground">{t("web.admin.tv.live.failing.lastWorked")}</dt>
              <dd>
                {workedAt ? sourceDate(workedAt) : source.channel_count > 0 ? NO_NUMBER : never}
              </dd>
              <dt className="text-muted-foreground">{t("web.admin.tv.live.failing.lastTried")}</dt>
              <dd>{lastAt ? sourceDate(lastAt) : never}</dd>
              <dt className="text-muted-foreground">{t("web.admin.tv.live.failing.nextTry")}</dt>
              <dd>{nextTryText(t, source)}</dd>
            </>
          ) : (
            <>
              <dt className="text-muted-foreground">{t("web.admin.tv.live.refresh.last")}</dt>
              <dd>{lastAt ? sourceDate(lastAt) : never}</dd>
            </>
          )}
          <dt className="text-muted-foreground">{t("web.admin.tv.live.refresh.schedule")}</dt>
          <dd>{refreshEveryText(t, source.refresh_interval_seconds)}</dd>
          {facts.length > 0 ? (
            <>
              <dt className="text-muted-foreground">{t("web.admin.tv.live.refresh.holds")}</dt>
              <dd>{facts.join(" · ")}</dd>
            </>
          ) : null}
          {source.address_file || source.address_origin ? (
            <>
              <dt className="text-muted-foreground">{t("web.admin.tv.live.address.label")}</dt>
              {/* A line of its own: a path in the import folder can be long. */}
              <dd className="lg:col-span-3">
                <SourceAddress source={source} />
              </dd>
            </>
          ) : null}
        </dl>
        {status === "held" && held ? (
          <div
            role="status"
            className="border-warning/40 bg-warning/10 space-y-2 rounded-md border p-3 text-sm"
          >
            <p className="flex items-start gap-2">
              <PauseCircle
                className="text-warning-label mt-0.5 size-4 shrink-0"
                aria-hidden="true"
              />
              <span>{held.text}</span>
            </p>
            <p className="text-muted-foreground ps-6 text-xs">{held.again}</p>
            <div className="ps-6">
              <Button
                type="button"
                variant="outline"
                size="sm"
                disabled={refreshing || !canRefresh}
                onClick={held.onApply}
              >
                {t("web.admin.tv.live.held.apply")}
              </Button>
            </div>
          </div>
        ) : null}
        {notice ? (
          <p role="status" className="text-warning-label flex items-start gap-2 text-sm">
            <CircleAlert className="mt-0.5 size-4 shrink-0" aria-hidden="true" />
            <span>{notice}</span>
          </p>
        ) : null}
        {!canRefresh ? (
          <p className="text-muted-foreground text-sm">
            {t("web.admin.tv.live.refresh.noAddress")}
          </p>
        ) : null}
        {refresh.phase === "starting" || refresh.phase === "running" ? (
          <p role="status" className="text-muted-foreground text-sm">
            {refresh.phase === "running" && refresh.job.state === "running"
              ? t("web.admin.tv.live.refresh.jobRunning")
              : t("web.admin.tv.live.refresh.jobQueued")}
          </p>
        ) : refresh.phase === "reading" ? (
          <p role="status" className="text-muted-foreground text-sm">
            {t("common.loading")}
          </p>
        ) : result.phase === "done" ? (
          // A failure the state above now tells is not told again.
          result.job.state === "failed" && failing && !result.job.forced ? null : (
            <JobOutcome job={result.job} />
          )
        ) : refresh.phase === "unknown" ? (
          <p role="status" className="text-sm">
            {t("web.admin.tv.live.refresh.unknown")}
          </p>
        ) : refresh.phase === "stillRunning" ? (
          <p role="status" className="text-sm">
            {t("web.admin.tv.live.refresh.stillRunning", {
              minutes: numberText(JOB_GIVE_UP_MS / 60_000),
            })}
          </p>
        ) : result.phase === "error" ? (
          <p role="alert" className="text-destructive text-sm">
            {readableErrorText(result.error, t("web.admin.tv.common.actionFailed"))}
          </p>
        ) : null}
        {refresh.phase === "readFailed" ? (
          <div role="alert" className="flex flex-wrap items-center gap-2 text-sm">
            {t("web.admin.tv.live.refresh.readFailed")}
            <Button type="button" variant="outline" size="sm" onClick={refresh.retry}>
              {t("common.retry")}
            </Button>
          </div>
        ) : null}
      </div>
    </DetailCard>
  );
}
