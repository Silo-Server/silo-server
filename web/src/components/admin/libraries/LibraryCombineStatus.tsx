import { useEffect } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { Combine, Loader2, TriangleAlert } from "lucide-react";

import type { Library, LibraryCombining } from "@/api/types";
import { Button } from "@/components/ui/button";
import { Progress } from "@/components/ui/progress";
import { useLibraryCombineJobs } from "@/hooks/queries/admin/libraries";
import { adminKeys } from "@/hooks/queries/keys";
import { useT } from "@/i18n";
import { formatLocale } from "@/lib/appLocale";
import { cn } from "@/lib/utils";

import type { LibraryCombinePair } from "./libraryCombine";

/** Two libraries that are being combined: how far the job is, or that it stopped. */
export function LibraryCombineStatus({
  combining,
  libraries,
  onResume,
}: {
  combining: LibraryCombining;
  libraries: Library[];
  onResume: (pair: LibraryCombinePair) => void;
}) {
  const t = useT();
  const queryClient = useQueryClient();
  const { target_library_id: targetId, source_library_id: sourceId, interrupted } = combining;
  const jobs = useLibraryCombineJobs();
  const job = jobs.data?.find(
    (candidate) =>
      Number((candidate.request_payload as { library_id?: string }).library_id) === targetId,
  );
  const active = job?.status === "queued" || job?.status === "running";
  // The job ended and the list still says it runs: no event told this page.
  const listIsBehind = job !== undefined && !active && !interrupted;
  useEffect(() => {
    if (listIsBehind) void queryClient.invalidateQueries({ queryKey: adminKeys.libraries() });
  }, [listIsBehind, queryClient]);

  const nameOf = (id: number) => libraries.find((library) => library.id === id)?.name ?? "";
  const names = { source: nameOf(sourceId), target: nameOf(targetId) };
  const done = active ? job.progress_current : 0;
  const total = active ? job.progress_total : 0;
  const Icon = interrupted ? TriangleAlert : Combine;

  return (
    <section
      className={cn(
        "flex flex-wrap items-start gap-3 rounded-2xl border px-4 py-3.5",
        interrupted ? "border-warning/40 bg-warning/10" : "border-border bg-surface",
      )}
    >
      <Icon
        className={cn("mt-0.5 size-4 shrink-0", interrupted ? "text-warning" : "text-primary")}
        aria-hidden="true"
      />
      <div className="min-w-0 flex-1 basis-60 space-y-1.5">
        <h2 className="text-sm font-semibold wrap-anywhere">
          {t(
            interrupted
              ? "web.admin.libraries.combine.status.stopped"
              : "web.admin.libraries.combine.status.running",
            names,
          )}
        </h2>
        {interrupted ? (
          <p className="text-muted-foreground text-xs leading-relaxed">
            {t("web.admin.libraries.combine.status.stoppedHelp")}
          </p>
        ) : (
          <>
            {total > 0 ? (
              <Progress
                value={(done / total) * 100}
                className="h-1.5 max-w-md"
                aria-hidden="true"
              />
            ) : null}
            <p role="status" className="flex items-center gap-1.5 text-xs tabular-nums">
              {total > 0 ? null : (
                <Loader2 className="size-3 shrink-0 animate-spin" aria-hidden="true" />
              )}
              {total === 0
                ? t("web.admin.libraries.combine.status.starting")
                : done >= total
                  ? t("web.admin.libraries.combine.status.finishing")
                  : t("web.admin.libraries.combine.status.progress", {
                      done: done.toLocaleString(formatLocale()),
                      total: total.toLocaleString(formatLocale()),
                    })}
            </p>
            <p className="text-muted-foreground text-xs leading-relaxed">
              {t("web.admin.libraries.combine.status.locked")}
            </p>
          </>
        )}
      </div>
      {interrupted ? (
        <Button
          size="sm"
          className="max-lg:h-11 max-lg:basis-full"
          onClick={() => onResume({ targetId, sourceId })}
        >
          {t("web.admin.libraries.combine.continue")}
        </Button>
      ) : null}
    </section>
  );
}
