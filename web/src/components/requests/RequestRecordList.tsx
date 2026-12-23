import { useEffect, useRef, type ReactNode } from "react";
import { Film, Package, RefreshCw, Tv } from "lucide-react";
import type { RequestSystemRecord, RequestSystemView } from "@/api/requestSystem";
import { LoadMoreOnScroll } from "@/components/LoadMoreOnScroll";
import { Button } from "@/components/ui/button";
import { Skeleton } from "@/components/ui/skeleton";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { useRequestSystemRecords } from "@/hooks/queries/useRequestSystem";
import { useRequestAction, type RequestActionControls } from "@/hooks/useRequestAction";
import { numberText, useT } from "@/i18n";
import { formatDate } from "@/lib/datetime";
import {
  formatMediaType,
  formatSeasonList,
  parseRequestMediaType,
  requestDetailHref,
  tmdbImageURL,
} from "@/lib/mediaRequests";
import { useMediaTypeText } from "./permissionText";
import { RequestPhaseBadge } from "./RequestPhaseBadge";
import { RequestRecordActions, RequestRecordDetails } from "./RequestRecordDetails";

/**
 * A view of the requests a plugin runs, newest first, loading as the viewer
 * scrolls. Each row offers what the viewer may do with it.
 */
export function RequestRecordList({
  view,
  linkTitles = true,
  loadFailed,
  empty,
}: {
  view: RequestSystemView;
  /** Links each title to its page, which a blocked profile can't open. */
  linkTitles?: boolean;
  loadFailed: string;
  empty: ReactNode;
}) {
  const t = useT();
  const list = useRequestSystemRecords(view);
  // The list, or what stands in its place once the last row is gone.
  const listRef = useRef<HTMLUListElement & HTMLDivElement>(null);
  const controls = useRequestAction({ focusFallback: listRef });
  useKeepFocus(listRef, list.records);

  if (list.isPending) return <RecordsLoading />;
  if (list.isError && list.records.length === 0) {
    return (
      <div role="alert" className="flex flex-col items-center gap-4 py-16 text-center">
        <p className="text-muted-foreground text-sm">{loadFailed}</p>
        <Button variant="outline" size="sm" onClick={() => void list.refetch()}>
          <RefreshCw className="size-4" aria-hidden="true" />
          {t("common.retry")}
        </Button>
      </div>
    );
  }
  return (
    <>
      {list.records.length === 0 && !list.hasNextPage ? (
        <div ref={listRef} tabIndex={-1} className="outline-none">
          {empty}
        </div>
      ) : (
        <ul ref={listRef} tabIndex={-1} className="divide-border/60 divide-y outline-none">
          {list.records.map((record) => (
            <RecordRow
              key={record.id}
              record={record}
              linkTitle={linkTitles}
              showRequester={view !== "mine" || !record.mine}
              controls={controls}
            />
          ))}
        </ul>
      )}
      <LoadMoreOnScroll
        hasNextPage={list.hasNextPage}
        isFetchingNextPage={list.isFetchingNextPage}
        isError={list.isFetchNextPageError}
        onLoadMore={() => void list.fetchNextPage()}
        errorMessage={t("web.requests.system.loadMoreFailed")}
        showSpinner
      />
      {/* Outside the rows: the request a dialog is about can leave the list
          while the dialog is open. */}
      {controls.dialog}
    </>
  );
}

/**
 * An action can take away the button that had focus, or its whole row (an
 * approved request leaves the queue). Focus then moves to the row, or to the
 * list, instead of being lost.
 */
function useKeepFocus(
  listRef: React.RefObject<HTMLElement | null>,
  records: readonly RequestSystemRecord[],
) {
  const focusedRow = useRef<string | null>(null);
  useEffect(() => {
    const remember = (event: FocusEvent) => {
      const target = event.target instanceof Element ? event.target : null;
      const inList = target && listRef.current?.contains(target);
      focusedRow.current = inList
        ? (target.closest("[data-request-id]")?.getAttribute("data-request-id") ?? null)
        : null;
    };
    document.addEventListener("focusin", remember);
    return () => document.removeEventListener("focusin", remember);
  }, [listRef]);
  useEffect(() => {
    if (!focusedRow.current || document.activeElement !== document.body) return;
    const row = [...(listRef.current?.children ?? [])].find(
      (one) => one.getAttribute("data-request-id") === focusedRow.current,
    );
    ((row as HTMLElement | undefined) ?? listRef.current)?.focus({ preventScroll: true });
  }, [listRef, records]);
}

function RecordRow({
  record,
  linkTitle,
  showRequester,
  controls,
}: {
  record: RequestSystemRecord;
  linkTitle: boolean;
  showRequester: boolean;
  controls: RequestActionControls;
}) {
  const t = useT();
  const mediaType = parseRequestMediaType(record.media_type);
  const href =
    linkTitle && mediaType && record.tmdb_id
      ? requestDetailHref(mediaType, record.tmdb_id)
      : undefined;
  const poster = record.image_url || tmdbImageURL(record.poster_path, "w154");
  const MediaIcon = record.media_type === "series" ? Tv : mediaType ? Film : Package;
  const mediaText = useMediaTypeText();
  const details = [
    mediaType ? formatMediaType(mediaType) : mediaText(record.media_type),
    record.creator ?? "",
    record.year ? numberText(record.year) : "",
    record.seasons?.length ? formatSeasonList(record.seasons) : "",
  ].filter(Boolean);
  const posterClass = "bg-muted relative h-[72px] w-12 shrink-0 overflow-hidden rounded-md";
  const posterContent = poster ? (
    <img
      src={poster}
      alt=""
      loading="lazy"
      referrerPolicy="no-referrer"
      className="h-full w-full object-cover"
    />
  ) : (
    <span className="text-muted-foreground flex h-full items-center justify-center">
      <MediaIcon className="h-4 w-4" />
    </span>
  );
  const titleClass = "bidi-text text-foreground min-w-0 truncate text-sm font-semibold";

  return (
    <li
      data-request-id={record.id}
      tabIndex={-1}
      className="focus-visible:ring-ring/50 flex gap-3 rounded-md py-3 outline-none focus-visible:ring-[3px] sm:gap-4"
    >
      {href ? (
        <ViewTransitionLink to={href} tabIndex={-1} aria-hidden className={posterClass}>
          {posterContent}
        </ViewTransitionLink>
      ) : (
        <div aria-hidden className={posterClass}>
          {posterContent}
        </div>
      )}
      <div className="flex min-w-0 flex-1 flex-col gap-3 sm:flex-row sm:items-center sm:justify-between sm:gap-6">
        <div className="min-w-0 flex-1 space-y-1">
          <div className="flex flex-wrap items-center gap-x-2 gap-y-1">
            {href ? (
              <ViewTransitionLink to={href} dir="auto" className={`${titleClass} hover:underline`}>
                {record.title}
              </ViewTransitionLink>
            ) : (
              <span dir="auto" className={titleClass}>
                {record.title}
              </span>
            )}
            <RequestPhaseBadge record={record} />
          </div>
          <p dir="auto" className="text-muted-foreground text-xs wrap-anywhere">
            {details.join(" · ")}
          </p>
          {showRequester && record.requester ? (
            <p className="text-muted-foreground text-xs">
              {t("web.requests.system.requestedBy", {
                name: (
                  <span key="name" dir="auto" className="text-foreground wrap-anywhere">
                    {record.requester}
                  </span>
                ),
              })}
            </p>
          ) : null}
          {record.created_at ? (
            <p className="text-muted-foreground text-xs">
              {t("web.requests.hub.requested", {
                created: formatDate(record.created_at, "medium"),
                createdTime: (chunks) => <time dateTime={record.created_at}>{chunks}</time>,
              })}
            </p>
          ) : null}
          <RequestRecordDetails record={record} />
        </div>
        <RequestRecordActions
          record={record}
          controls={controls}
          className="shrink-0 sm:max-w-[45%] sm:justify-end"
        />
      </div>
    </li>
  );
}

export function RecordsLoading() {
  const t = useT();
  return (
    <div role="status" aria-label={t("web.requests.system.loading")}>
      <RecordsSkeleton />
    </div>
  );
}

function RecordsSkeleton() {
  return (
    <div className="space-y-3" aria-hidden>
      {Array.from({ length: 4 }).map((_, index) => (
        <div key={index} className="flex gap-4 py-3">
          <Skeleton className="h-[72px] w-12 rounded-md" />
          <div className="flex-1 space-y-2 pt-1">
            <Skeleton className="h-4 w-48 rounded" />
            <Skeleton className="h-3 w-32 rounded" />
            <Skeleton className="h-3 w-40 rounded" />
          </div>
        </div>
      ))}
    </div>
  );
}
