import { useState } from "react";
import {
  Ban,
  Bell,
  BellOff,
  Bookmark,
  BookmarkCheck,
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
import { RequestVersionDropdown } from "@/components/RequestVersionDropdown";
import { RequestOptionsDialog } from "@/components/RequestOptionsDialog";
import { useSubmitMediaRequest } from "@/hooks/useSubmitMediaRequest";
import { RequestSeasonsDialog } from "@/components/RequestSeasonsDialog";
import {
  useCancelMediaRequest,
  useMediaRequest,
  useMyMediaRequests,
  useRequestFeatureStatus,
  useTitleRequestOptions,
  useToggleRequestFollow,
} from "@/hooks/queries/useRequests";
import { useToggleWatchlistTitle } from "@/hooks/queries/watchlistTitles";
import { useCurrentProfile } from "@/hooks/useCurrentProfile";
import { useAuth } from "@/hooks/useAuth";
import { useViewTransitionNavigate } from "@/hooks/useViewTransition";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import {
  canCancelOwnRequest,
  formatRequestDisplayState,
  formatRequestReason,
  requestDisplayState,
  type RequestDisplayState,
} from "@/lib/mediaRequests";
import { watchlistTitlesAvailable } from "@/lib/watchlistTitles";
import {
  canChooseRequestVersion,
  requestActionTitle,
  requestChoices,
  type RequestChoiceKey,
} from "@/lib/requestOptions";
import { useT } from "@/i18n";
import { useRequestSelections } from "./useRequestSelections";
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
  const createRequest = useSubmitMediaRequest();
  const cancelRequest = useCancelMediaRequest();
  const toggleFollow = useToggleRequestFollow();
  const toggleWatchlist = useToggleWatchlistTitle();
  const featureStatus = useRequestFeatureStatus();
  const ownRequest = useOwnCancellableRequest(item);
  const [confirmCancel, setConfirmCancel] = useState(false);
  const [pickSeasons, setPickSeasons] = useState<"default" | RequestChoiceKey | null>(null);
  const [dropdown, setDropdown] = useState(false);
  // A series TMDB lists seasons for is requested season by season.
  const seasonPicker = item.media_type === "series" && (item.seasons?.length ?? 0) > 0;

  const state = requestDisplayState(item.request.status, undefined, item.request.state);
  const inLibrary =
    item.availability === "available" || state === "available" || Boolean(item.library_content_id);
  const selections = useRequestSelections(
    { media_type: item.media_type, tmdb_id: item.tmdb_id, title: item.title, year: item.year },
    inLibrary || state !== undefined || item.request.reason === "already_requested",
  );
  const following = item.request.following === true;
  // Someone else's open request: the viewer can ask to hear when it lands
  // instead of requesting the title again.
  const canFollow =
    state !== undefined &&
    state !== "available" &&
    item.request.reason === "already_requested" &&
    !item.request.requested_by_viewer;

  const movie = item.media_type === "movie";
  const discovery = useTitleRequestOptions(
    item.media_type,
    item.tmdb_id,
    undefined,
    item.request.requestable &&
      !selections.action &&
      !inLibrary &&
      (featureStatus.data?.request_versions_supported === true ||
        featureStatus.data?.request_results_supported === true ||
        (movie && featureStatus.data?.request_options_supported === true)),
  );
  const versions = canChooseRequestVersion(requestChoices(discovery.offer));
  const settings = movie && discovery.offer?.options.some((option) => !option.single_profile);
  const canCustomize = !discovery.failed && (versions || settings);
  const { options } = createRequest;
  // Title discovery can refresh or fail while the viewer is editing a
  // separately loaded offer. Keep that offer anchored until dismissal.
  const dropdownOpen = dropdown && (options.busy || !!options.prompt);
  function changeDropdown(open: boolean) {
    if (!open && options.prompt && options.busy) return;
    setDropdown(open);
    if (open) void createRequest.submit(item, versions ? "version" : "settings");
    else options.close();
  }
  function chooseSeasons(version: RequestChoiceKey) {
    changeDropdown(false);
    setPickSeasons(version);
  }
  function request() {
    if (dropdown) changeDropdown(false);
    if (seasonPicker) return setPickSeasons("default");
    // If discovery failed or newly editable settings appeared, the viewer
    // had no arrow. Let them review those settings before sending.
    void createRequest.submit(item, movie && canCustomize ? "defaults" : undefined);
  }
  let primaryAction: ActionBarPrimaryAction;
  if (item.request.requestable && !selections.action) {
    primaryAction = {
      label:
        item.media_type === "series"
          ? t("web.detail.request.requestSeries")
          : t("web.detail.request.requestMovie"),
      icon: Plus,
      pending: createRequest.isSubmitting(item) || (movie && discovery.loading && !discovery.offer),
      onClick: request,
      alternative:
        dropdownOpen || canCustomize
          ? {
              label: versions ? t("web.requests.versions.choose") : t("web.requests.options.edit"),
              open: dropdownOpen,
              // Allow for the expanded profile controls on movie requests.
              preferredHeight: seasonPicker ? 340 : 500,
              onOpenChange: changeDropdown,
              content: (
                <RequestVersionDropdown
                  prompt={options.prompt}
                  busy={options.busy}
                  onSeasons={seasonPicker ? chooseSeasons : undefined}
                />
              ),
            }
          : undefined,
    };
  } else if (inLibrary) {
    primaryAction = libraryHref
      ? {
          label: t("web.detail.request.openInLibrary"),
          icon: Library,
          onClick: () => navigate(libraryHref),
        }
      : { label: t("web.detail.request.inLibrary"), icon: Library, disabled: true };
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
    item.request.requestable &&
    !selections.action;

  const secondaryActions: ActionBarSecondaryAction[] = [];
  if (selections.action) secondaryActions.push(selections.action);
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
  if (ownRequest && !selections.action) {
    secondaryActions.push({
      id: "cancel",
      label: t("web.detail.request.cancelRequest"),
      icon: X,
      pending: cancelRequest.isPending,
      onClick: () => setConfirmCancel(true),
    });
  }
  if (canFollow && !selections.action) {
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
      {selections.dialogs}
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
      {item.request.download ? (
        <RequestDownloadProgress download={item.request.download} className="mt-3 max-w-xs" />
      ) : null}
      {ownRequest ? (
        <CancelRequestDialog
          title={requestActionTitle(ownRequest)}
          open={confirmCancel}
          onOpenChange={setConfirmCancel}
          onConfirm={() => cancelRequest.mutate(ownRequest.id)}
          isPending={cancelRequest.isPending}
        />
      ) : null}
      {!dropdown && <RequestOptionsDialog {...options} />}
      {seasonPicker ? (
        <RequestSeasonsDialog
          open={pickSeasons !== null}
          initialVersion={pickSeasons && pickSeasons !== "default" ? pickSeasons : undefined}
          onOpenChange={(open) => {
            if (!open) setPickSeasons(null);
          }}
          tmdbID={item.tmdb_id}
          title={item.title}
          detail={item}
        />
      ) : null}
    </>
  );
}

/**
 * The viewer's own request for this title, while they can still cancel it.
 * The detail names the request when it is the account's own (or the viewer is
 * an admin), so that request is read directly and kept only if the account
 * made it; an account's active requests can run past one list page. A detail
 * without the ID falls back to the account's active requests. The title's
 * download progress comes from the detail, so another request downloading is
 * no reason to read the list again.
 */
function useOwnCancellableRequest(item: RequestMediaDetail): MediaRequest | undefined {
  const { user } = useAuth();
  const { profile } = useCurrentProfile();
  const requestID = item.request.request_id;
  const mayCancel =
    item.request.status === "pending" ||
    item.request.status === "approved" ||
    (item.request.status === "queued" && Boolean(requestID));
  const named = useMediaRequest(requestID, { enabled: mayCancel });
  const mine = useMyMediaRequests(
    { outcome: "active" },
    { enabled: mayCancel && !requestID, pollDownloads: false },
  );
  if (!mayCancel) return undefined;
  if (requestID) {
    const request = named.data;
    return request &&
      request.requested_by_user_id === user?.id &&
      canCancelOwnRequest(request, profile?.id)
      ? request
      : undefined;
  }
  return mine.data?.find(
    (request) =>
      request.media_type === item.media_type &&
      request.tmdb_id === item.tmdb_id &&
      canCancelOwnRequest(request, profile?.id),
  );
}
