import { useId } from "react";

import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useAdminTvAccessReach } from "@/hooks/queries/admin/tvAccess";
import { useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";
import { formatCount } from "@/lib/numberFormat";

import { PanelSummary } from "../PanelSummary";
import { useSubjectText, useTargetNames, useTargetText } from "./accessText";
import { EveryoneNotice } from "./EveryoneNotice";

/** Configured allowances, before profile and rating rules are applied. */
export function TvWhoCanWatch({
  target,
  headingLevel = 2,
  collapsed = false,
}: {
  target: { sourceId: string } | { collectionId: string };
  headingLevel?: 2 | 3;
  /** Starts as one line that opens, where the page is about something else. */
  collapsed?: boolean;
}) {
  const t = useT();
  const headingId = useId();
  const read = useAdminTvAccessReach(target);
  const subjectText = useSubjectText();
  const targetText = useTargetText();
  const pages = read.data?.pages ?? [];
  const first = pages[0];
  const items = pages.flatMap((page) => page.items);
  const { names, ready } = useTargetNames(items.flatMap((item) => item.via));
  const Heading = headingLevel === 2 ? "h2" : "h3";

  const title = (
    <Heading
      id={headingId}
      className={cn("font-semibold", collapsed ? "inline text-sm" : "text-base")}
    >
      {t("web.admin.tv.access.reach.title")}
    </Heading>
  );
  const body = (
    <>
      {read.isLoading ? (
        <Skeleton className="h-12 w-full" />
      ) : !first || read.isRefetchError ? (
        <div role="alert" className="space-y-2 text-sm">
          <p>{t("web.admin.tv.access.reach.loadFailed")}</p>
          <Button type="button" size="sm" variant="outline" onClick={() => void read.refetch()}>
            {t("common.tryAgain")}
          </Button>
        </div>
      ) : (
        <>
          {first.mode === "everyone" ? <EveryoneNotice messageKey="reach" /> : null}
          <p className="text-muted-foreground text-sm">{t("web.admin.tv.access.reach.limits")}</p>
          {first.channels === 0 ? (
            <p className="text-muted-foreground text-sm">{t("web.admin.tv.access.reach.empty")}</p>
          ) : items.length === 0 ? (
            <p className="text-muted-foreground text-sm">
              {t("web.admin.tv.access.reach.none", { label: t("web.tv.title") })}
            </p>
          ) : null}
          {items.length > 0 ? (
            <ul className="divide-y rounded-lg border">
              {items.map((item) => (
                <li
                  key={`${item.subject.kind}/${item.subject.group_id ?? ""}/${item.subject.user_id ?? ""}/${item.subject.profile_id ?? ""}`}
                  className="space-y-0.5 px-3 py-2"
                >
                  <div className="flex items-center gap-2">
                    <span dir="auto" className="min-w-0 flex-1 text-sm font-medium wrap-anywhere">
                      {subjectText(item.subject)}
                    </span>
                    {first.channels > 0 ? (
                      <span className="text-muted-foreground shrink-0 text-xs">
                        {item.whole
                          ? t("web.admin.tv.access.reach.whole")
                          : t("web.admin.tv.access.reach.part")}
                      </span>
                    ) : null}
                  </div>
                  {ready ? (
                    <p dir="auto" className="text-muted-foreground text-xs wrap-anywhere">
                      {joinList(item.via.map((via) => targetText(via, names(via))))}
                    </p>
                  ) : (
                    <Skeleton className="h-3 w-40" />
                  )}
                </li>
              ))}
            </ul>
          ) : null}
          {first.channels > 0 ? (
            <p className="text-muted-foreground text-xs">
              {t("web.admin.tv.access.reach.channels", {
                count: first.channels,
                count_text: formatCount(first.channels),
              })}
            </p>
          ) : null}
          {read.isFetchNextPageError ? (
            <p role="alert" className="text-destructive text-sm">
              {t("web.admin.tv.access.reach.moreFailed")}
            </p>
          ) : null}
          {read.hasNextPage || read.isFetchNextPageError ? (
            <Button
              type="button"
              variant="outline"
              disabled={read.isFetchingNextPage}
              onClick={() => void read.fetchNextPage()}
            >
              {read.isFetchNextPageError
                ? t("common.tryAgain")
                : t("web.admin.tv.access.reach.more")}
            </Button>
          ) : null}
        </>
      )}
    </>
  );
  if (collapsed)
    return (
      <details className={cn("surface-panel group rounded-2xl p-4", TOUCH_TARGETS)}>
        <PanelSummary
          title={title}
          facts={
            first
              ? [
                  t(
                    first.mode === "everyone"
                      ? "web.admin.tv.access.reach.summary.everyone"
                      : items.length === 0
                        ? "web.admin.tv.access.reach.summary.admins"
                        : "web.admin.tv.access.reach.summary.selected",
                  ),
                  first.channels > 0
                    ? t("web.admin.tv.access.reach.channels", {
                        count: first.channels,
                        count_text: formatCount(first.channels),
                      })
                    : undefined,
                ]
              : []
          }
        />
        <div className="mt-4 space-y-3 px-1">{body}</div>
      </details>
    );
  return (
    <section
      aria-labelledby={headingId}
      className={cn("surface-panel space-y-3 rounded-2xl border-0 p-5", TOUCH_TARGETS)}
    >
      {title}
      {body}
    </section>
  );
}
