import { useEffect, useRef, useState } from "react";
import { useQueryClient } from "@tanstack/react-query";
import {
  Ban,
  Bell,
  BellOff,
  Bookmark,
  BookmarkCheck,
  CircleAlert,
  CircleCheck,
  Clock,
  Hourglass,
  Library,
  type LucideIcon,
  Plus,
  X,
} from "lucide-react";
import type { MediaRequest, RequestMediaDetail } from "@/api/types";
import { CancelRequestDialog } from "@/components/CancelRequestDialog";
import { RequestDownloadProgress } from "@/components/RequestDownloadProgress";
import { RequestSeasonsDialog } from "@/components/RequestSeasonsDialog";
import { TitleRequests } from "@/components/requests/TitleRequests";
import {
  invalidateRequestSurfaces,
  useCancelMediaRequest,
  useCreateMediaRequest,
  useMediaRequest,
  useMyMediaRequests,
  useRequestFeatureStatus,
  useToggleRequestFollow,
} from "@/hooks/queries/useRequests";
import {
  useMoreToRequest,
  usePluginTitle,
  useRequestSystemStatus,
} from "@/hooks/queries/useRequestSystem";
import { useToggleWatchlistTitle } from "@/hooks/queries/watchlistTitles";
import { useAuth } from "@/hooks/useAuth";
import { useRequestAction } from "@/hooks/useRequestAction";
import { useViewTransitionNavigate } from "@/hooks/useViewTransition";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import {
  canCancelOwnRequest,
  formatRequestDisplayState,
  formatRequestReason,
  requestDisplayState,
  requestInputFromMediaResult,
  type RequestDisplayState,
} from "@/lib/mediaRequests";
import { isOpenRecord, knownPhase, recordText, type RequestPhase } from "@/lib/requestSystem";
import { watchlistTitlesAvailable } from "@/lib/watchlistTitles";
import { useT } from "@/i18n";
import ActionBar, {
  type ActionBarLink,
  type ActionBarPrimaryAction,
  type ActionBarSecondaryAction,
} from "./ActionBar";

const STATE_ICONS: Record<RequestDisplayState, LucideIcon> = {
  pending: Clock,
  approved: CircleCheck,
  processing: Hourglass,
  partially_available: Library,
  available: Library,
  declined: Ban,
  cancelled: Ban,
  failed: Ban,
};

const PHASE_ICONS: Record<RequestPhase, LucideIcon> = {
  waiting: Clock,
  working: Hourglass,
  done: CircleCheck,
  attention: CircleAlert,
  ended: Ban,
  removed: Ban,
};

interface RequestActionBarProps {
  item: RequestMediaDetail;
  /**
   * Opens the library's copy of the title. Set only when the page could not
   * confirm whether the viewer may open it; a copy they cannot open reads as
   * a disabled "In the library", with no link.
   */
  libraryHref?: string;
}

/**
 * The action row for a title outside the library: Request in the Play pill's
 * place, the request's state once there is one, cancelling or following that
 * request, and how far its download is. Owns the request mutations so their
 * pending state re-renders only this row, as MediaUserActionBar does for
 * library items.
 */
export default function RequestActionBar({ item, libraryHref }: RequestActionBarProps) {
  const t = useT();
  const navigate = useViewTransitionNavigate();
  const createRequest = useCreateMediaRequest();
  const cancelRequest = useCancelMediaRequest();
  const toggleFollow = useToggleRequestFollow();
  const toggleWatchlist = useToggleWatchlistTitle();
  const featureStatus = useRequestFeatureStatus();
  const systemStatus = useRequestSystemStatus();
  const controls = useRequestAction();
  // While a plugin runs requests it says where the title stands, except for a
  // request the built-in system still has open.
  const title = usePluginTitle(item, { poll: true });
  const plugin = title?.builtInOpen ? undefined : title;
  const ownRequest = useOwnCancellableRequest(
    item,
    systemStatus.data?.active !== true || title?.builtInOpen === true,
  );
  const [confirmCancel, setConfirmCancel] = useState(false);
  const [pickSeasons, setPickSeasons] = useState(false);
  // A series TMDB lists seasons for is requested season by season.
  const seasonPicker = item.media_type === "series" && (item.seasons?.length ?? 0) > 0;

  const state = requestDisplayState(item.request.status, undefined, item.request.state);
  const inLibrary =
    item.availability === "available" || state === "available" || Boolean(item.library_content_id);
  const following = item.request.following === true;
  const openRecord = plugin?.record && isOpenRecord(plugin.record) ? plugin.record : undefined;
  const requestable = plugin ? plugin.requestable : item.request.requestable;
  useReadAgainWhenOver(openRecord !== undefined);
  const moreToRequest = useMoreToRequest(
    item,
    plugin !== undefined && requestable && (openRecord !== undefined || inLibrary),
  );
  const target = {
    type: "create",
    mediaType: item.media_type,
    tmdbID: item.tmdb_id,
    title: item.title,
  } as const;
  const request = () =>
    controls.request(target, () =>
      seasonPicker ? setPickSeasons(true) : createRequest.mutate(requestInputFromMediaResult(item)),
    );
  // Someone else's open request: the viewer can ask to hear when it lands
  // instead of requesting the title again.
  const canFollow =
    !plugin &&
    state !== undefined &&
    state !== "available" &&
    item.request.reason === "already_requested" &&
    !item.request.requested_by_viewer;

  let primaryAction: ActionBarPrimaryAction;
  if (openRecord) {
    primaryAction = {
      label: recordText(t, openRecord),
      icon: PHASE_ICONS[knownPhase(openRecord.phase) ?? "waiting"],
      disabled: true,
    };
  } else if (requestable && !(plugin && inLibrary)) {
    primaryAction = {
      label:
        item.media_type === "series"
          ? t("web.detail.request.requestSeries")
          : t("web.detail.request.requestMovie"),
      icon: Plus,
      pending: createRequest.isPending || controls.isPending(target),
      onClick: request,
    };
  } else if (inLibrary) {
    primaryAction = libraryHref
      ? {
          label: t("web.detail.request.openInLibrary"),
          icon: Library,
          onClick: () => navigate(libraryHref),
        }
      : { label: t("web.detail.request.inLibrary"), icon: Library, disabled: true };
  } else if (plugin && systemStatus.data?.ready === false) {
    primaryAction = { label: t("web.requests.system.notReady"), icon: Ban, disabled: true };
  } else if (plugin?.record) {
    primaryAction = {
      label: recordText(t, plugin.record),
      icon: PHASE_ICONS[knownPhase(plugin.record.phase) ?? "ended"],
      disabled: true,
    };
  } else if (state) {
    primaryAction = {
      // The viewer's side of a pending request: they asked, nobody has answered.
      label:
        state === "pending" ? t("web.detail.request.requested") : formatRequestDisplayState(state),
      icon: STATE_ICONS[state],
      disabled: true,
    };
  } else {
    primaryAction = { label: formatRequestReason(item.request.reason), icon: Ban, disabled: true };
  }

  const watchlistSupported = watchlistTitlesAvailable(featureStatus.data);
  const inWatchlist = item.in_watchlist === true;
  // The server requests a title added to the watchlist only while it has no
  // request and the viewer may make one; say so before the add, not after.
  const addAlsoRequests =
    watchlistSupported &&
    featureStatus.data?.watchlist_requests === true &&
    !inWatchlist &&
    !inLibrary &&
    !openRecord &&
    requestable;

  const secondaryActions: ActionBarSecondaryAction[] = [];
  if (watchlistSupported) {
    secondaryActions.push({
      id: "watchlist",
      label: inWatchlist
        ? t("web.detail.request.onWatchlist")
        : t("web.detail.actions.addToWatchlist"),
      icon: inWatchlist ? BookmarkCheck : Bookmark,
      pressed: inWatchlist,
      pending: toggleWatchlist.isPending,
      onClick: () =>
        toggleWatchlist.mutate({
          mediaType: item.media_type,
          tmdbID: item.tmdb_id,
          title: item.title,
          inWatchlist,
          request: item.request,
        }),
    });
  }
  if (moreToRequest) {
    secondaryActions.push({
      id: "request-more",
      label: openRecord ? t("web.requests.system.another") : t("web.requests.request"),
      icon: Plus,
      pending: controls.isPending(target),
      onClick: request,
    });
  }
  if (ownRequest) {
    secondaryActions.push({
      id: "cancel",
      label: t("web.detail.request.cancelRequest"),
      icon: X,
      pending: cancelRequest.isPending,
      onClick: () => setConfirmCancel(true),
    });
  }
  if (canFollow) {
    secondaryActions.push({
      id: "follow",
      label: following
        ? t("web.detail.request.stopNotifying")
        : t("web.detail.request.notifyWhenAvailable"),
      icon: following ? BellOff : Bell,
      pressed: following,
      pending: toggleFollow.isPending,
      onClick: () =>
        toggleFollow.mutate({
          mediaType: item.media_type,
          tmdbID: item.tmdb_id,
          follow: !following,
        }),
    });
  }

  const links: ActionBarLink[] = [];
  if (item.imdb_id) {
    links.push({ label: "IMDb", href: `https://www.imdb.com/title/${item.imdb_id}` });
  }
  links.push({
    label: "TMDB",
    href: `https://www.themoviedb.org/${item.media_type === "series" ? "tv" : "movie"}/${item.tmdb_id}`,
  });

  return (
    <>
      <ActionBar primaryAction={primaryAction} secondaryActions={secondaryActions} links={links} />
      {addAlsoRequests ? (
        <p className="text-muted-foreground mt-2.5 text-xs">
          {t("web.detail.request.watchlistAlsoRequests", {
            link: (chunks) => (
              <ViewTransitionLink
                to="/settings/requests"
                className="hover:text-foreground underline underline-offset-2"
              >
                {chunks}
              </ViewTransitionLink>
            ),
          })}
        </p>
      ) : null}
      {plugin ? <TitleRequests records={plugin.records} controls={controls} /> : null}
      {controls.dialog}
      {item.request.download ? (
        <RequestDownloadProgress download={item.request.download} className="mt-3 max-w-xs" />
      ) : null}
      {ownRequest ? (
        <CancelRequestDialog
          title={item.title}
          open={confirmCancel}
          onOpenChange={setConfirmCancel}
          onConfirm={() => cancelRequest.mutate(ownRequest.id)}
          isPending={cancelRequest.isPending}
        />
      ) : null}
      {seasonPicker ? (
        <RequestSeasonsDialog
          open={pickSeasons}
          onOpenChange={setPickSeasons}
          tmdbID={item.tmdb_id}
          title={item.title}
          detail={item}
        />
      ) : null}
    </>
  );
}

/**
 * Reads the page's details again once the title's last open request is over:
 * they say whether the library has it now, and only the plugin's side polls.
 */
function useReadAgainWhenOver(open: boolean) {
  const queryClient = useQueryClient();
  const wasOpen = useRef(open);
  useEffect(() => {
    if (wasOpen.current && !open) invalidateRequestSurfaces(queryClient);
    wasOpen.current = open;
  }, [open, queryClient]);
}

/**
 * The viewer's own request for this title, while they can still cancel it.
 * The detail names the request when it is the account's own (or the viewer is
 * an admin), so that request is read directly and kept only if the account
 * made it; an account's active requests can run past one list page. A detail
 * without the ID falls back to the account's active requests. The title's
 * download progress comes from the detail, so another request downloading is
 * no reason to read the list again. `builtIn` is false when a plugin has the
 * title's requests, which carry their own cancel action.
 */
function useOwnCancellableRequest(
  item: RequestMediaDetail,
  builtIn: boolean,
): MediaRequest | undefined {
  const { user } = useAuth();
  const mayCancel =
    builtIn && (item.request.status === "pending" || item.request.status === "approved");
  const requestID = item.request.request_id;
  const named = useMediaRequest(requestID, { enabled: mayCancel });
  const mine = useMyMediaRequests(
    { outcome: "active" },
    { enabled: mayCancel && !requestID, pollDownloads: false },
  );
  if (!mayCancel) return undefined;
  if (requestID) {
    const request = named.data;
    return request && request.requested_by_user_id === user?.id && canCancelOwnRequest(request)
      ? request
      : undefined;
  }
  return mine.data?.find(
    (request) =>
      request.media_type === item.media_type &&
      request.tmdb_id === item.tmdb_id &&
      canCancelOwnRequest(request),
  );
}
