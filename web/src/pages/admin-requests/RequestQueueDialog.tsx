import { RequestedVersion } from "@/components/RequestVersion";
import { RequestAppAttribution } from "@/components/RequestAppAttribution";
import { useMemo } from "react";
import type { ReactNode } from "react";
import { Link } from "react-router";
import { Library, X } from "lucide-react";
import type { MediaRequest } from "@/api/types";
import { SavedRequestOptions } from "@/components/RequestOptionFields";
import LibraryItemLink from "@/components/LibraryItemLink";
import { Button } from "@/components/ui/button";
import {
  Dialog,
  DialogClose,
  DialogContent,
  DialogDescription,
  DialogFooter,
  DialogHeader,
  DialogTitle,
} from "@/components/ui/dialog";
import {
  Table,
  TableBody,
  TableCell,
  TableHead,
  TableHeader,
  TableRow,
} from "@/components/ui/table";
import { useAdminPluginInstallations } from "@/hooks/queries/admin/plugins";
import { useAdminUsers } from "@/hooks/queries/admin/users";
import { useT } from "@/i18n";
import {
  useAdminRequestCapabilities,
  useAdminRequestEvents,
  useAdminRequestRoutePreview,
  useRequestIntegrations,
  useRequestRoutes,
} from "@/hooks/queries/admin/requests";
import { formatRelativeTime } from "@/lib/date";
import { formatDateTime } from "@/lib/datetime";
import { cn } from "@/lib/utils";
import {
  formatMediaType,
  formatSeasonList,
  requestDetailHref,
  tmdbImageURL,
} from "@/lib/mediaRequests";
import { RoutePreviewResult } from "@/pages/admin-settings/RequestRoutePreview";
import { requestRouterInstallations } from "@/pages/admin-settings/requestServerModel";
import { CloseQueuedButton } from "./CloseQueuedButton";
import { RequestOrderRecovery } from "./RequestOrderRecovery";
import { RequestActionButtons, type RequestQueueActionHandlers } from "./RequestActionButtons";
import {
  RequestPoster,
  RequestStateSummary,
  TargetStatusBadge,
  TargetVersion,
  TargetWarning,
} from "./queueParts";
import {
  formatRequestEventType,
  requestQueueView,
  targetServerName,
  singleCopyAvailable,
} from "./requestQueueModel";

const SEPARATOR = " · ";
const SPACE = " ";
/** Shown for a target no routing rule sent. */
const NO_ROUTE = "—";

/** Everything about one request: its servers, where it would go, and its history. */
export function RequestQueueDialog({
  request,
  requesterName,
  handlers,
  onOpenChange,
}: {
  request: MediaRequest | null;
  requesterName?: string;
  handlers: RequestQueueActionHandlers;
  onOpenChange: (open: boolean) => void;
}) {
  return (
    <Dialog open={request !== null} onOpenChange={onOpenChange}>
      <DialogContent
        className="flex max-h-[min(46rem,calc(100dvh-4rem))] flex-col gap-0 overflow-hidden p-0 sm:max-w-2xl"
        showCloseButton={false}
      >
        {request ? (
          <RequestDetail request={request} requesterName={requesterName} handlers={handlers} />
        ) : null}
      </DialogContent>
    </Dialog>
  );
}

function RequestDetail({
  request,
  requesterName,
  handlers,
}: {
  request: MediaRequest;
  requesterName?: string;
  handlers: RequestQueueActionHandlers;
}) {
  const t = useT();
  const capabilities = useAdminRequestCapabilities();
  const canClose = capabilities.data?.close_queued === true;
  const backdrop = tmdbImageURL(request.backdrop_path, "w780");
  const view = requestQueueView(request);
  const requester =
    requesterName ??
    (request.requested_by_user_id
      ? t("web.admin.requests.userFallback", { id: request.requested_by_user_id })
      : t("web.admin.requests.unknownAccount"));
  const requestedAgo = formatRelativeTime(request.created_at, { absoluteAfterDays: 30 });
  return (
    <>
      <div className="min-h-0 flex-1 overflow-y-auto">
        {/* Pin the control inside the scrollport so it clears the native scrollbar. */}
        <div className="sticky top-0 z-10 h-0">
          <DialogClose className="bg-background/75 hover:bg-background focus-visible:ring-ring absolute end-3 top-3 rounded-md p-1.5 backdrop-blur transition-colors focus-visible:ring-2 focus-visible:outline-none">
            <X className="size-4" aria-hidden="true" />
            <span className="sr-only">{t("web.admin.requests.detail.close")}</span>
          </DialogClose>
        </div>
        <div className="relative">
          {backdrop ? (
            <img
              src={backdrop}
              alt=""
              className="h-36 w-full [mask-image:linear-gradient(to_bottom,black,transparent_98%)] object-cover sm:h-44"
            />
          ) : (
            <div className="h-10" />
          )}
          <DialogHeader
            className={
              backdrop
                ? "-mt-16 flex-row items-end gap-4 px-6 text-start"
                : "flex-row gap-4 px-6 pt-6 text-start"
            }
          >
            <RequestPoster request={request} size="w185" className="relative w-20 shadow-md" />
            <div className="min-w-0 space-y-1 pe-6">
              <DialogTitle className="text-lg leading-tight text-balance">
                <Link
                  to={requestDetailHref(request.media_type, request.tmdb_id)}
                  className="hover:underline"
                >
                  {request.title}
                </Link>
              </DialogTitle>
              <DialogDescription>
                {[request.year, formatMediaType(request.media_type)].filter(Boolean).join(" · ")}
              </DialogDescription>
            </div>
          </DialogHeader>
        </div>

        <div className="space-y-6 px-6 pt-5 pb-6 wrap-anywhere">
          <Section title={t("web.admin.requests.detail.section.request")}>
            <dl className="grid grid-cols-[min(8rem,36%)_minmax(0,1fr)] gap-x-3 gap-y-2 text-sm">
              <Term label={t("web.admin.requests.detail.requestedBy")}>
                {request.requested_by_user_id ? (
                  <Link
                    to={`/admin/users/${request.requested_by_user_id}`}
                    className="hover:underline"
                  >
                    {requester}
                  </Link>
                ) : (
                  requester
                )}
                <RequestAppAttribution name={request.requested_by_app} />
              </Term>
              <Term label={t("web.admin.requests.detail.requested")}>
                {formatDateTime(request.created_at)}
                {requestedAgo ? (
                  <span className="text-muted-foreground">
                    {SEPARATOR}
                    {requestedAgo}
                  </span>
                ) : null}
                {request.source === "watchlist" ? (
                  <span className="text-muted-foreground">
                    {SEPARATOR}
                    {t("web.admin.requests.viaWatchlist")}
                  </span>
                ) : null}
              </Term>
              {request.approved_at ? (
                <Term label={t("web.admin.requests.detail.approved")}>
                  {formatDateTime(request.approved_at)}
                </Term>
              ) : null}
              {request.completed_at ? (
                <Term label={t("web.admin.requests.detail.completed")}>
                  {formatDateTime(request.completed_at)}
                </Term>
              ) : null}
              {request.media_type === "series" ? (
                <Term label={t("web.admin.requests.detail.seasons")}>
                  {request.seasons?.length
                    ? formatSeasonList(request.seasons)
                    : t("web.admin.requests.detail.wholeSeries")}
                  {request.season_progress?.length ? (
                    <ul className="text-muted-foreground mt-1 space-y-0.5 text-xs">
                      {request.season_progress.map((season) => (
                        <li key={season.season_number}>
                          {season.episodes_aired > 0
                            ? t("web.admin.requests.detail.seasonProgressOfAired", {
                                season: season.season_number,
                                available: season.episodes_available,
                                count: season.episodes_aired,
                                count_text: season.episodes_aired,
                              })
                            : t("web.admin.requests.detail.seasonProgress", {
                                season: season.season_number,
                                count: season.episodes_available,
                                count_text: season.episodes_available,
                              })}
                        </li>
                      ))}
                    </ul>
                  ) : null}
                </Term>
              ) : null}
              <Term label={t("web.admin.requests.detail.state")}>
                <div className="flex flex-col items-start gap-1">
                  <RequestStateSummary request={request} />
                </div>
              </Term>
              <Term label={t("web.admin.requests.detail.tmdbId")}>{request.tmdb_id}</Term>
              {request.library_content_id ? (
                <Term label={t("web.admin.requests.detail.library")}>
                  <Button
                    asChild
                    variant="outline"
                    size="sm"
                    className="h-auto min-h-8 max-w-full whitespace-normal"
                  >
                    <LibraryItemLink contentId={request.library_content_id}>
                      <Library aria-hidden="true" />
                      {t("web.admin.requests.detail.openInLibrary")}
                    </LibraryItemLink>
                  </Button>
                </Term>
              ) : null}
              <RequestedVersion request={request} asTerm />
            </dl>
            <SavedRequestOptions choices={request.options} />
          </Section>

          {request.targets?.length ? (
            <Section title={t("web.admin.requests.detail.section.servers")}>
              <TargetsTable
                request={request}
                handlers={handlers}
                recovery={capabilities.data?.order_recovery === true}
                allowClose={canClose}
              />
            </Section>
          ) : null}

          {view === "needs_approval" || view === "failed" ? (
            <Section title={t("web.admin.requests.detail.section.routing")}>
              <RoutePreviewSection request={request} />
            </Section>
          ) : null}

          <Section title={t("web.admin.requests.detail.section.history")}>
            <RequestHistory requestId={request.id} />
          </Section>
        </div>
      </div>

      <DialogFooter className="border-border shrink-0 flex-row flex-wrap items-center gap-2 border-t px-6 py-3 empty:hidden sm:justify-start">
        <RequestActionButtons request={request} handlers={handlers} />
        {canClose && request.can_close ? (
          <CloseQueuedButton request={request} handlers={handlers} />
        ) : null}
      </DialogFooter>
    </>
  );
}

function Section({ title, children }: { title: string; children: ReactNode }) {
  return (
    <section className="space-y-2">
      <h3 className="text-muted-foreground text-xs font-semibold tracking-wide uppercase">
        {title}
      </h3>
      {children}
    </section>
  );
}

function Term({ label, children }: { label: string; children: ReactNode }) {
  return (
    <>
      <dt className="text-muted-foreground">{label}</dt>
      <dd className="min-w-0">{children}</dd>
    </>
  );
}

function TargetsTable({
  request,
  handlers,
  recovery,
  allowClose,
}: {
  request: MediaRequest;
  handlers: RequestQueueActionHandlers;
  recovery: boolean;
  allowClose: boolean;
}) {
  const t = useT();
  return (
    <div className="border-border rounded-lg border">
      <Table className="w-full max-sm:block">
        <TableHeader className="max-sm:sr-only">
          <TableRow>
            <TableHead>
              {request.targets?.some((target) => target.variant)
                ? t("web.player.quality.version")
                : t("web.admin.requests.detail.column.quality")}
            </TableHead>
            <TableHead>{t("web.admin.requests.detail.column.server")}</TableHead>
            <TableHead>{t("web.admin.requests.detail.column.route")}</TableHead>
            <TableHead>{t("web.admin.requests.detail.column.status")}</TableHead>
          </TableRow>
        </TableHeader>
        <TableBody className="max-sm:block">
          {request.targets?.map((target, _, targets) => (
            <TargetRows
              key={target.id}
              target={target}
              singleAvailable={singleCopyAvailable(request)}
              closeButton={
                allowClose && targets.length > 1 && target.can_close ? (
                  <CloseQueuedButton request={request} handlers={handlers} target={target} />
                ) : null
              }
              recoverable={
                request.outcome === "active" &&
                !target.closed &&
                recovery &&
                ["sending", "uncertain", "accepted"].includes(target.dispatch ?? "")
              }
            />
          ))}
        </TableBody>
      </Table>
    </div>
  );
}

function TargetRows({
  singleAvailable,
  target,
  recoverable,
  closeButton,
}: {
  target: NonNullable<MediaRequest["targets"]>[number];
  singleAvailable: boolean;
  recoverable: boolean;
  closeButton: ReactNode;
}) {
  const t = useT();
  const warning = !target.closed && (target.dispatch === "uncertain" || target.last_error);
  const controls = recoverable || closeButton;
  return (
    <>
      <TableRow
        className={cn(
          "max-sm:grid max-sm:grid-cols-[minmax(0,1fr)_auto] max-sm:items-baseline max-sm:gap-x-2 max-sm:gap-y-1 max-sm:p-2 max-sm:[&>td]:p-0",
          (warning || controls) && "border-b-0",
        )}
      >
        <TableCell className="whitespace-normal sm:max-w-48 sm:min-w-24">
          <TargetVersion target={target} />
        </TableCell>
        <TableCell className="whitespace-normal max-sm:col-span-full max-sm:text-xs">
          <span
            aria-hidden="true"
            className="text-muted-foreground inline-block min-w-14 pe-2 sm:hidden"
          >
            {t("web.admin.requests.detail.column.server")}
          </span>
          {targetServerName(target)}
        </TableCell>
        <TableCell className="text-muted-foreground whitespace-normal max-sm:col-span-full max-sm:text-xs">
          <span aria-hidden="true" className="inline-block min-w-14 pe-2 sm:hidden">
            {t("web.admin.requests.detail.column.route")}
          </span>
          {target.route_name || NO_ROUTE}
        </TableCell>
        <TableCell className="whitespace-normal max-sm:col-start-2 max-sm:row-start-1 max-sm:text-end">
          <TargetStatusBadge target={target} singleAvailable={singleAvailable} />
        </TableCell>
      </TableRow>
      {warning ? (
        <TableRow className={cn("max-sm:block", controls && "border-b-0")}>
          <TableCell colSpan={4} className="pt-0 whitespace-normal max-sm:block">
            <TargetWarning target={target} />
          </TableCell>
        </TableRow>
      ) : null}
      {controls ? (
        <TableRow className="max-sm:block">
          <TableCell colSpan={4} className="pt-0 whitespace-normal max-sm:block">
            {recoverable ? (
              <RequestOrderRecovery
                // Keep an open confirmation through progress updates on this attempt.
                key={target.dispatch === "accepted" ? target.attempt : target.updated_at}
                target={target}
                closeButton={closeButton}
              />
            ) : (
              closeButton
            )}
          </TableCell>
        </TableRow>
      ) : null}
    </>
  );
}

function RoutePreviewSection({ request }: { request: MediaRequest }) {
  const preview = useAdminRequestRoutePreview({
    mediaType: request.media_type,
    tmdbId: request.tmdb_id,
    requesterUserId: request.requested_by_user_id,
  });
  // Server and plugin names turn override IDs into the names the settings use.
  const servers = useRequestIntegrations();
  // The routes and accounts turn the explanation's rule and account IDs into names.
  const routes = useRequestRoutes();
  const users = useAdminUsers();
  const names = useMemo(
    () => ({ users: new Map((users.data ?? []).map((user) => [user.id, user.username])) }),
    [users.data],
  );
  const installationsQuery = useAdminPluginInstallations();
  const installations = useMemo(
    () => requestRouterInstallations(installationsQuery.data ?? []),
    [installationsQuery.data],
  );
  const t = useT();
  return (
    <div
      aria-live="polite"
      className="border-border/70 bg-foreground/[0.02] space-y-2 rounded-xl border p-3 text-sm"
    >
      {preview.isPending ? (
        <p className="text-muted-foreground text-xs">
          {t("web.admin.requests.detail.routePreview.checking")}
        </p>
      ) : preview.isError ? (
        <p className="text-destructive text-xs">
          {preview.error instanceof Error
            ? preview.error.message
            : t("web.admin.requests.detail.routePreview.failed")}
        </p>
      ) : (
        <RoutePreviewResult
          preview={preview.data}
          mediaType={request.media_type}
          servers={servers.data ?? []}
          installations={installations}
          routes={routes.data ?? []}
          names={names}
          requesterUserId={request.requested_by_user_id}
          traceOpen={false}
        />
      )}
      <p className="text-muted-foreground text-xs">
        {t("web.admin.requests.detail.routePreview.asSaved", {
          link: (chunks) => (
            <Link to="/admin/settings/requests" className="hover:text-foreground underline">
              {chunks}
            </Link>
          ),
        })}
      </p>
    </div>
  );
}

function RequestHistory({ requestId }: { requestId: string }) {
  const t = useT();
  const events = useAdminRequestEvents(requestId);
  if (events.isPending) {
    return (
      <p className="text-muted-foreground text-sm">{t("web.admin.requests.history.loading")}</p>
    );
  }
  if (events.isError) {
    return (
      <p className="text-destructive text-sm">
        {events.error instanceof Error
          ? events.error.message
          : t("web.admin.requests.history.loadFailed")}
      </p>
    );
  }
  if (events.data.length === 0) {
    return <p className="text-muted-foreground text-sm">{t("web.admin.requests.history.empty")}</p>;
  }
  return (
    <ol
      aria-label={t("web.admin.requests.history.label")}
      className="border-border space-y-3 border-s ps-4"
    >
      {events.data.map((event) => (
        <li key={event.id} className="relative text-sm">
          <span
            aria-hidden="true"
            className="bg-muted-foreground/60 absolute -start-[1.3rem] top-1.5 h-2 w-2 rounded-full"
          />
          <div className="flex flex-wrap items-baseline gap-x-2">
            <span className="font-medium">{formatRequestEventType(event.type)}</span>
            {SPACE}
            {event.actor_username || event.actor_user_id ? (
              <span className="text-muted-foreground text-xs">
                {t("web.admin.requests.history.byActor", {
                  actor:
                    event.actor_username ||
                    t("web.admin.requests.userFallback", { id: String(event.actor_user_id) }),
                })}
              </span>
            ) : null}
            {SPACE}
            <time
              dateTime={event.created_at}
              title={formatDateTime(event.created_at)}
              className="text-muted-foreground text-xs"
            >
              {formatRelativeTime(event.created_at, { absoluteAfterDays: 30 }) ??
                formatDateTime(event.created_at)}
            </time>
          </div>
          {event.message ? (
            <p className="text-muted-foreground mt-0.5 text-xs break-words">{event.message}</p>
          ) : null}
        </li>
      ))}
    </ol>
  );
}
