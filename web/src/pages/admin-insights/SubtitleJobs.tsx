import { useEffect, useId, useRef, useState } from "react";
import { useLocation, useSearchParams } from "react-router";
import { Captions, ChevronDown } from "lucide-react";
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

export function SubtitleJobs() {
  const t = useT();
  const [search, setSearch] = useSearchParams();
  const expanded = search.get("view") === "subtitle-jobs";
  const panelId = useId();
  const toggle = useRef<HTMLButtonElement>(null);
  const { key } = useLocation();
  const [cursors, setCursors] = useState<string[]>([]);
  const queue = useAdminSubtitleJobs(expanded ? cursors.at(-1) : undefined);
  const next = queue.data?.page.next_cursor;
  const [period, setPeriod] = useState<SubtitlePeriod>("day");

  // The Server Activity shortcut can land on an already scrolled Insights page.
  useEffect(() => {
    if (expanded) toggle.current?.scrollIntoView?.({ block: "nearest" });
  }, [expanded, key]);

  function toggleJobs() {
    const nextSearch = new URLSearchParams(search);
    if (expanded) {
      nextSearch.delete("view");
      setCursors([]);
    } else {
      nextSearch.set("view", "subtitle-jobs");
    }
    setSearch(nextSearch, { replace: true });
  }

  if (!expanded && !queue.available) return null;
  return (
    <section className="surface-panel overflow-hidden rounded-2xl text-sm">
      <h2>
        <button
          ref={toggle}
          type="button"
          aria-expanded={expanded}
          aria-controls={panelId}
          onClick={toggleJobs}
          className="hover:bg-surface-hover focus-visible:ring-ring flex w-full scroll-mt-24 items-center gap-2.5 px-4 py-3 text-start font-semibold transition-colors focus-visible:ring-2 focus-visible:ring-inset"
        >
          <Captions aria-hidden className="text-muted-foreground size-4 shrink-0" />
          {t("web.admin.subtitleJobs.title")}
          {queue.data?.total != null && (
            <Badge variant="secondary">{numberText(queue.data.total)}</Badge>
          )}
          <ChevronDown
            aria-hidden
            className={`ms-auto size-4 shrink-0 transition-transform ${expanded ? "rotate-180" : ""}`}
          />
        </button>
      </h2>
      <div
        id={panelId}
        hidden={!expanded}
        className="border-border divide-border divide-y border-t"
      >
        {expanded &&
          (queue.isLoading ? (
            <RouteLoading />
          ) : (
            <>
              {(queue.isError || queue.capabilityError || !queue.available) && (
                <p role="alert" className="text-destructive p-4">
                  {t("web.admin.subtitleJobs.loadError")}
                </p>
              )}
              {queue.data && queue.jobs.length === 0 && (
                <p className="text-muted-foreground px-4 py-3 text-xs">
                  {t("web.ui.select.noResults")}
                </p>
              )}
              {queue.jobs.map((job) => (
                <SubtitleJobRow key={job.id} job={job} />
              ))}
              {queue.available && (cursors.length > 0 || next) && (
                <div className="flex flex-wrap gap-2 p-3">
                  {cursors.length > 0 && (
                    <Button
                      variant="outline"
                      size="sm"
                      onClick={() => setCursors(cursors.slice(0, -1))}
                    >
                      {t("common.back")}
                    </Button>
                  )}
                  {next && (
                    <Button
                      variant="outline"
                      size="sm"
                      onClick={() => setCursors([...cursors, next])}
                    >
                      {t("web.admin.subtitleJobs.more")}
                    </Button>
                  )}
                </div>
              )}
              {queue.available && <SubtitleJobHistory period={period} onPeriodChange={setPeriod} />}
            </>
          ))}
      </div>
    </section>
  );
}

function SubtitleJobHistory({
  period,
  onPeriodChange,
}: {
  period: SubtitlePeriod;
  onPeriodChange: (period: SubtitlePeriod) => void;
}) {
  const t = useT();
  const { data: report, isError } = useSubtitleHistory(period);
  return (
    <div>
      <div className="flex flex-wrap items-center justify-between gap-2 px-4 py-3">
        <h3 className="font-semibold">{t("web.admin.subtitleJobs.recent")}</h3>
        <Select value={period} onValueChange={(value) => onPeriodChange(value as SubtitlePeriod)}>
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
      {isError && (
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
                <dt className="text-muted-foreground">{t("web.admin.subtitleJobs.completed")}</dt>
                <dd className="mt-1 text-base font-semibold tabular-nums">
                  {numberText(report.completed)}
                </dd>
              </div>
              <div>
                <dt className="text-muted-foreground">{t("web.admin.subtitleJobs.failed")}</dt>
                <dd className="mt-1 text-base font-semibold tabular-nums">
                  {numberText(report.failed)}
                </dd>
              </div>
              {report.languages.length > 0 && (
                <div>
                  <dt className="text-muted-foreground">{t("web.admin.subtitleJobs.languages")}</dt>
                  <dd className="mt-1 flex flex-wrap gap-x-4 gap-y-1">
                    {report.languages.map((entry) => (
                      <span key={entry.language} className="inline-flex gap-1">
                        {formatLanguage(entry.language) || t("web.admin.subtitleJobs.auto")}
                        <strong className="tabular-nums">{numberText(entry.completed)}</strong>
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
  );
}
