import { useState } from "react";
import { PageHeader } from "@/components/page/PageHeader";
import { RouteLoading } from "@/components/RouteLoading";
import { Badge } from "@/components/ui/badge";
import { Button } from "@/components/ui/button";
import {
  Select,
  SelectTrigger,
  SelectContent,
  SelectItem,
  SelectValue,
} from "@/components/ui/select";
import {
  useAdminSubtitleJobs,
  useSubtitleHistory,
  type SubtitlePeriod,
} from "@/hooks/queries/admin/subtitleJobs";
import { numberText, useT } from "@/i18n";
import { formatLanguage } from "@/lib/languageNames";
import { SubtitleJobRow } from "@/components/admin/SubtitleJobRow";

const periods = ["day", "week", "month"] as const;

export default function AdminSubtitleJobs() {
  const t = useT();
  const [cursors, setCursors] = useState<string[]>([]);
  const queue = useAdminSubtitleJobs(cursors.at(-1));
  const next = queue.data?.page.next_cursor;
  const [period, setPeriod] = useState<SubtitlePeriod>("day");
  const history = useSubtitleHistory(period, queue.available);
  if (queue.isLoading) return <RouteLoading />;
  const report = history.data;
  return (
    <div className="space-y-6 pb-4 sm:pb-6">
      <PageHeader title={t("web.admin.subtitleJobs.title")} />
      <div className="surface-panel divide-border divide-y overflow-hidden rounded-2xl text-sm">
        {(queue.isError || queue.capabilityError || !queue.available) && (
          <p role="alert" className="text-destructive p-4">
            {t("web.admin.subtitleJobs.loadError")}
          </p>
        )}
        {queue.available && (
          <h2 className="flex items-center gap-2 px-4 py-3 font-semibold">
            {t("web.admin.shell.nav.item.queue")}
            {queue.data?.total != null && (
              <Badge variant="secondary">{numberText(queue.data.total)}</Badge>
            )}
          </h2>
        )}
        {queue.data && queue.jobs.length === 0 && (
          <p className="text-muted-foreground px-4 py-3 text-xs">{t("web.ui.select.noResults")}</p>
        )}
        {queue.jobs.map((job) => (
          <SubtitleJobRow key={job.id} job={job} />
        ))}
        {queue.available && (cursors.length > 0 || next) && (
          <div className="flex flex-wrap gap-2 p-3">
            {cursors.length > 0 && (
              <Button variant="outline" size="sm" onClick={() => setCursors(cursors.slice(0, -1))}>
                {t("common.back")}
              </Button>
            )}
            {next && (
              <Button variant="outline" size="sm" onClick={() => setCursors([...cursors, next])}>
                {t("web.admin.subtitleJobs.more")}
              </Button>
            )}
          </div>
        )}
        {queue.available && (
          <div>
            <div className="flex flex-wrap items-center justify-between gap-2 px-4 py-3">
              <h2 className="font-semibold">{t("web.admin.subtitleJobs.recent")}</h2>
              <Select value={period} onValueChange={(value) => setPeriod(value as SubtitlePeriod)}>
                <SelectTrigger size="sm" aria-label={t("web.admin.subtitleJobs.period")}>
                  <SelectValue />
                </SelectTrigger>
                <SelectContent>
                  {periods.map((range) => (
                    <SelectItem key={range} value={range}>
                      {t(`web.admin.subtitleJobs.${range}`)}
                    </SelectItem>
                  ))}
                </SelectContent>
              </Select>
            </div>
            {history.isError && (
              <p role="alert" className="text-destructive px-4 pb-3">
                {t("web.admin.subtitleJobs.historyError")}
              </p>
            )}
            {report &&
              (report.recent.length === 0 ? (
                <p className="text-muted-foreground px-4 pb-3 text-xs">
                  {t("web.admin.subtitleJobs.empty")}
                </p>
              ) : (
                <>
                  <dl className="bg-muted/25 flex flex-wrap gap-x-6 gap-y-3 px-4 py-3 text-xs">
                    <div>
                      <dt className="text-muted-foreground">
                        {t("web.admin.subtitleJobs.completed")}
                      </dt>
                      <dd className="mt-1 text-base font-semibold tabular-nums">
                        {numberText(report.completed)}
                      </dd>
                    </div>
                    <div>
                      <dt className="text-muted-foreground">
                        {t("web.admin.subtitleJobs.failed")}
                      </dt>
                      <dd className="mt-1 text-base font-semibold tabular-nums">
                        {numberText(report.failed)}
                      </dd>
                    </div>
                    {report.languages.length > 0 && (
                      <div>
                        <dt className="text-muted-foreground">
                          {t("web.admin.subtitleJobs.languages")}
                        </dt>
                        <dd className="mt-1 flex flex-wrap gap-x-4 gap-y-1">
                          {report.languages.map((entry) => (
                            <span key={entry.language} className="inline-flex gap-1">
                              {formatLanguage(entry.language) || t("web.admin.subtitleJobs.auto")}
                              <strong className="tabular-nums">
                                {numberText(entry.completed)}
                              </strong>
                            </span>
                          ))}
                        </dd>
                      </div>
                    )}
                  </dl>
                  <div className="divide-border divide-y">
                    {report.recent.map((job) => (
                      <SubtitleJobRow key={job.id} job={job} />
                    ))}
                  </div>
                </>
              ))}
          </div>
        )}
      </div>
    </div>
  );
}
