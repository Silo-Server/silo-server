import { useId, type MouseEvent } from "react";
import { Link } from "react-router";
import { ChevronDown, Maximize2 } from "lucide-react";
import type { MediaRequest } from "@/api/types";
import { RequestAppAttribution } from "@/components/RequestAppAttribution";
import { RequestedVersion } from "@/components/RequestVersion";
import { Button } from "@/components/ui/button";
import { Checkbox } from "@/components/ui/checkbox";
import { numberText, useServerText, useT } from "@/i18n";
import { formatRelativeTime } from "@/lib/date";
import { formatDateTime } from "@/lib/datetime";
import { formatMediaType, formatSeasonList, requestDetailHref } from "@/lib/mediaRequests";
import { requestOptionSummary } from "@/lib/requestOptions";
import { cn } from "@/lib/utils";
import { RequestActionButtons, type RequestQueueActionHandlers } from "./RequestActionButtons";
import { RequestCopies, VersionSummary } from "./RequestCopies";
import { RequestPoster, RequestStateSummary } from "./queueParts";
import { accountFallback, singleCopyAvailable, targetServerName } from "./requestQueueModel";

const SEPARATOR = " · ";

/** Clicks on the row's own controls do their own thing; the rest toggles copies or opens the dialog for requests without copies. */
function fromControl(event: MouseEvent) {
  return (event.target as HTMLElement).closest("a, button, input, label") !== null;
}

export function RequestQueueRow({
  request,
  requester,
  expandable,
  expanded,
  onToggle,
  selectable,
  selected,
  handlers,
  onSelect,
  onOpen,
  onFilterUser,
}: {
  request: MediaRequest;
  requester?: string;
  expandable: boolean;
  expanded: boolean;
  onToggle: () => void;
  selectable: boolean;
  selected: boolean;
  handlers: RequestQueueActionHandlers;
  onSelect: (checked: boolean) => void;
  onOpen: () => void;
  onFilterUser: (id: number) => void;
}) {
  const t = useT();
  const requestedAgo = formatRelativeTime(request.created_at, { absoluteAfterDays: 30 });
  const userId = request.requested_by_user_id;
  const text = useServerText();
  const panelId = useId();
  const targets = request.targets ?? [];
  const title = request.title;
  return (
    <li className={cn("border-border bg-card rounded-xl border", selected && "bg-accent/30")}>
      <div
        className="hover:bg-accent/40 flex cursor-pointer items-start gap-2 rounded-xl p-3 transition-colors sm:items-center sm:gap-3 sm:p-4"
        onClick={(event) => {
          if (!fromControl(event)) (expandable ? onToggle : onOpen)();
        }}
      >
        {selectable ? (
          <Checkbox
            aria-label={t("web.admin.requests.queue.selectRequest", { title })}
            checked={selected}
            onCheckedChange={(checked) => onSelect(checked === true)}
          />
        ) : null}
        <RequestPoster request={request} className="w-10" />
        <div className="flex min-w-0 flex-1 flex-col gap-1 sm:flex-row sm:items-center sm:gap-3">
          <div className="min-w-0 flex-1 space-y-1">
            <Link
              to={requestDetailHref(request.media_type, request.tmdb_id)}
              className="font-medium wrap-anywhere hover:underline"
            >
              {title}
            </Link>
            <p className="text-muted-foreground text-xs wrap-anywhere">
              {[
                request.year ? numberText(request.year) : null,
                formatMediaType(request.media_type),
                request.seasons?.length ? formatSeasonList(request.seasons) : null,
              ]
                .filter(Boolean)
                .join(SEPARATOR)}
              {SEPARATOR}
              {userId !== undefined ? (
                <button
                  type="button"
                  className="hover:text-foreground hover:underline"
                  title={t("web.admin.requests.queue.filterByUser")}
                  onClick={() => onFilterUser(userId)}
                >
                  {requester ?? accountFallback(t, userId)}
                </button>
              ) : (
                <span>{t("web.admin.requests.unknownAccount")}</span>
              )}
              {requestedAgo ? (
                <span title={formatDateTime(request.created_at)}>
                  {SEPARATOR}
                  {requestedAgo}
                </span>
              ) : null}
              {request.source === "watchlist" ? (
                <span>
                  {SEPARATOR}
                  {t("web.admin.requests.viaWatchlist")}
                </span>
              ) : null}
            </p>
            <RequestAppAttribution name={request.requested_by_app} />
            {!targets.length ? <RequestedVersion request={request} compact /> : null}
            {request.options?.length && !targets.length ? (
              <p className="text-muted-foreground text-xs wrap-anywhere">
                {requestOptionSummary(request.options)}
              </p>
            ) : null}
            {!expanded && targets.length ? <VersionSummary targets={targets} /> : null}
          </div>
          <div className="flex min-w-0 flex-wrap items-center gap-x-2 gap-y-1 text-xs sm:max-w-[42%] sm:flex-col sm:items-end sm:text-end">
            <RequestStateSummary request={request} />
            {targets.length === 1 && targets[0] && !expanded ? (
              <span className="text-muted-foreground wrap-anywhere">
                {targetServerName(targets[0])}
              </span>
            ) : null}
          </div>
          <RequestActionButtons request={request} handlers={handlers} />
        </div>
        <div className="flex flex-col-reverse items-center sm:flex-row">
          <Button
            type="button"
            variant="ghost"
            size="icon"
            className="text-muted-foreground size-8"
            aria-label={t("web.admin.requests.queue.details", { title })}
            onClick={onOpen}
          >
            <Maximize2 className="size-3.5" aria-hidden="true" />
          </Button>
          {expandable ? (
            <Button
              type="button"
              variant="ghost"
              size="icon"
              className="size-8"
              aria-label={
                expanded
                  ? text("web.admin.requests.queue.collapse", { title }, `Collapse ${title}`)
                  : text("web.admin.requests.queue.expand", { title }, `Expand ${title}`)
              }
              aria-expanded={expanded}
              aria-controls={panelId}
              onClick={onToggle}
            >
              <ChevronDown
                className={cn("transition-transform", expanded && "rotate-180")}
                aria-hidden="true"
              />
            </Button>
          ) : null}
        </div>
      </div>
      {expandable ? (
        <div id={panelId} hidden={!expanded}>
          {expanded ? (
            <RequestCopies targets={targets} singleAvailable={singleCopyAvailable(request)} />
          ) : null}
        </div>
      ) : null}
    </li>
  );
}
