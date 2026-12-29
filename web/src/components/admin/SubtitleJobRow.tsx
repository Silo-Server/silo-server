import { Square } from "lucide-react";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import { Progress } from "@/components/ui/progress";
import { type SubtitleJob, useCancelSubtitleJob } from "@/hooks/queries/admin/subtitleJobs";
import { type MessageKey, useT } from "@/i18n";
import { formatDateTime } from "@/lib/datetime";
import { formatEpisodeCode } from "@/lib/episodeCardLabels";
import { formatLanguage } from "@/lib/languageNames";
import { formatTaskProgress } from "@/lib/taskProgress";
import { cn } from "@/lib/utils";

const kindKeys: Record<SubtitleJob["kind"], MessageKey> = {
  transcribe: "web.admin.subtitleJobs.transcribe",
  translate: "web.admin.subtitleJobs.translate",
  transcribe_translate: "web.admin.subtitleJobs.both",
};

export function SubtitleJobRow({ job, compact = false }: { job: SubtitleJob; compact?: boolean }) {
  const t = useT();
  const cancel = useCancelSubtitleJob();
  const active = job.status === "pending" || job.status === "running";
  const name = job.title || t("web.admin.subtitleJobs.file", { id: job.media_file_id });
  const title =
    job.season != null && job.episode != null
      ? [name, formatEpisodeCode(job.season, job.episode)].join(" · ")
      : name;
  const percent = job.progress * 100;
  return (
    <div className={cn("flex min-w-0 items-center gap-3", compact ? "py-1.5" : "px-4 py-3")}>
      <div className="min-w-0 flex-1 space-y-1">
        <div className={cn("font-medium wrap-anywhere", compact ? "text-xs" : "text-sm")}>
          {title}
        </div>
        <div className="text-muted-foreground flex flex-wrap gap-x-3 gap-y-0.5 text-xs wrap-anywhere">
          <span>
            {[
              Object.hasOwn(kindKeys, job.kind) ? t(kindKeys[job.kind]) : job.kind,
              formatLanguage(job.language) || t("web.admin.subtitleJobs.auto"),
            ].join(" · ")}
          </span>
          <span>
            {job.requester
              ? t("web.admin.subtitleJobs.requester", { name: job.requester })
              : t("web.admin.subtitleJobs.unknownRequester")}
          </span>
          {!active && <time dateTime={job.updated_at}>{formatDateTime(job.updated_at)}</time>}
        </div>
        {active && (
          <div className="flex max-w-lg items-center gap-2 pt-1 text-xs tabular-nums">
            {job.status === "pending"
              ? t("web.admin.common.taskStatus.queued")
              : t("web.admin.common.taskStatus.running")}
            <Progress aria-label={title} value={percent} className="h-1 flex-1" />
            {formatTaskProgress(percent)}
          </div>
        )}
      </div>
      {active ? (
        <Button
          type="button"
          size={compact ? "icon" : "sm"}
          variant="outline"
          disabled={cancel.isPending}
          onClick={() => cancel.mutate(job.id)}
          aria-label={t("web.admin.subtitleJobs.cancel", { title })}
        >
          <Square className="size-3 fill-current" />
          {!compact && t("common.cancel")}
        </Button>
      ) : job.status === "failed" || job.status === "completed" ? (
        <Badge variant={job.status === "failed" ? "destructive" : "secondary"}>
          {job.status === "failed"
            ? t("web.admin.common.taskStatus.failed")
            : t("web.admin.common.taskStatus.completed")}
        </Badge>
      ) : (
        <Badge variant="outline" className="max-w-[45%] wrap-anywhere whitespace-normal">
          {job.status}
        </Badge>
      )}
    </div>
  );
}
