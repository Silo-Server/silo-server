import { useState, type ReactNode } from "react";

import type { LiveAccessSubjectRow } from "@/api/v2/adminTvLiveAccess";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import { useLiveAccessSubjects, type LiveAccessAsked } from "@/hooks/queries/admin/liveAccess";
import { numberText, useT } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { TOUCH_TARGETS } from "@/lib/touchTargets";
import { cn } from "@/lib/utils";

import { PanelSummary } from "../PanelSummary";
import { SubjectLink, useSubjectKind } from "./SubjectLink";
import { useTargetNames } from "./targetText";

const SEP = " · ";

/** Who has a source or a collection. Nothing is set here: a name opens the page where it is. */
export function WhoHasAccess({ asked, help }: { asked: LiveAccessAsked; help: ReactNode }) {
  const t = useT();
  const has = useLiveAccessSubjects({ ...asked, access: "has" });
  const first = has.data?.pages[0];
  const [openRest, setOpenRest] = useState(false);
  const count = (n: number) => ({ count_text: numberText(n) });
  return (
    <details className={cn("surface-panel group rounded-2xl p-4 sm:p-5", TOUCH_TARGETS)} open>
      <PanelSummary
        large
        title={t("web.admin.tv.liveAccess.who.title")}
        facts={[
          first
            ? first.has > 0
              ? numberText(first.has)
              : t("web.admin.tv.liveAccess.who.nobody")
            : undefined,
        ]}
      />
      <div className="mt-4 space-y-3">
        <p className="text-muted-foreground text-sm">{help}</p>
        <Rows asked={asked} access="has" />
        {"sourceId" in asked && first && first.none > 0 ? (
          <details className="text-sm" onToggle={(event) => setOpenRest(event.currentTarget.open)}>
            <summary className="text-muted-foreground cursor-pointer">
              {t("web.admin.tv.liveAccess.sees.hasNot", count(first.none))}
            </summary>
            <div className="mt-2">{openRest ? <Rows asked={asked} access="none" /> : null}</div>
          </details>
        ) : null}
      </div>
    </details>
  );
}

function Rows({ asked, access }: { asked: LiveAccessAsked; access: "has" | "none" }) {
  const t = useT();
  const read = useLiveAccessSubjects({ ...asked, access });
  const kindOf = useSubjectKind();
  const pages = read.data?.pages ?? [];
  const rows = pages.flatMap((page) => page.items);
  const total = pages[0]?.channels ?? 0;
  if (read.isLoading) return <Skeleton className="h-12 w-full" />;
  if (read.isError && !read.data)
    return (
      <div role="alert" className="space-y-2 text-sm">
        <p>{t("web.admin.tv.liveAccess.sees.failed")}</p>
        <Button type="button" size="sm" variant="outline" onClick={() => void read.refetch()}>
          {t("common.tryAgain")}
        </Button>
      </div>
    );
  return (
    <>
      {rows.length === 0 ? (
        <p className="text-sm">{t("web.admin.tv.liveAccess.who.empty")}</p>
      ) : (
        <ul className="divide-border/60 divide-y rounded-lg border">
          {rows.map((row) => (
            <li
              key={`${row.kind}/${row.group_id ?? ""}/${row.user_id ?? ""}/${row.profile_id ?? ""}`}
              className="flex min-h-11 flex-wrap items-center gap-x-3 px-3 py-1.5 text-sm"
            >
              <div className="min-w-32 flex-1 wrap-anywhere">
                <SubjectLink subject={row} />
                <span className="text-muted-foreground">
                  {SEP}
                  {kindOf(row)}
                </span>
                {row.used_by_count > 0 ? <UsedBy row={row} /> : null}
              </div>
              {access === "has" ? (
                <span className="text-muted-foreground text-xs wrap-anywhere">
                  <What row={row} total={total} source={"sourceId" in asked} />
                </span>
              ) : null}
            </li>
          ))}
        </ul>
      )}
      {read.isFetchNextPageError ? (
        <p role="alert" className="text-destructive text-sm">
          {t("web.admin.tv.liveAccess.sees.failed")}
        </p>
      ) : null}
      {read.hasNextPage ? (
        <Button
          type="button"
          variant="outline"
          size="sm"
          disabled={read.isFetchingNextPage}
          onClick={() => void read.fetchNextPage()}
        >
          {t("web.admin.tv.liveAccess.sees.more")}
        </Button>
      ) : null}
    </>
  );
}

function UsedBy({ row }: { row: LiveAccessSubjectRow }) {
  const t = useT();
  const rest = row.used_by_count - row.used_by.length;
  const shown = joinList(row.used_by);
  return (
    <span className="text-muted-foreground block text-xs">
      {t("web.admin.tv.liveAccess.who.usedBy", {
        names:
          rest > 0
            ? t("web.admin.tv.liveAccess.review.more", {
                names: shown,
                count_text: numberText(rest),
              })
            : shown,
      })}
    </span>
  );
}

/** “3 of 14 channels, through Match night”, and for a limited profile why not all. */
function What({
  row,
  total,
  source,
}: {
  row: LiveAccessSubjectRow;
  total: number;
  source: boolean;
}): ReactNode {
  const t = useT();
  const { shortList } = useTargetNames();
  const count = (n: number) => ({ count_text: numberText(n) });
  const channels =
    row.channels === total || row.channels === 0
      ? t("web.admin.tv.liveAccess.count.channels", {
          count: row.channels,
          ...count(row.channels),
        })
      : t("web.admin.tv.liveAccess.who.part", {
          count: total,
          some_text: numberText(row.channels),
          total_text: numberText(total),
        });
  const parts = [
    row.channels > 0 && source && row.via.length > 0
      ? t("web.admin.tv.liveAccess.who.through", { channels, names: shortList(row.via) })
      : channels,
  ];
  if (row.waiting > 0) parts.push(t("web.admin.tv.liveAccess.editor.waiting", count(row.waiting)));
  // Only for a collection: a limited profile has no access to most of a source.
  if (!source && row.not_in_account > 0)
    parts.push(
      t("web.admin.tv.liveAccess.editor.userMissing", {
        user: row.user_name ?? "",
        ...count(row.not_in_account),
      }),
    );
  if (!source && row.above_limit > 0)
    parts.push(t("web.admin.tv.liveAccess.who.aboveLimit", count(row.above_limit)));
  return parts.join(SEP);
}
