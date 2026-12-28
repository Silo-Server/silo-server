import { useEffect, useRef } from "react";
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
} from "lucide-react";
import type { RequestMediaDetail } from "@/api/types";
import { TitleRequests } from "@/components/requests/TitleRequests";
import {
  invalidateRequestSurfaces,
  useRequestFeatureStatus,
  useRequestFollow,
} from "@/hooks/queries/useRequests";
import {
  useMoreToRequest,
  usePluginTitle,
  useRequestSystemStatus,
} from "@/hooks/queries/useRequestSystem";
import { useToggleWatchlistTitle } from "@/hooks/queries/watchlistTitles";
import { useRequestAction } from "@/hooks/useRequestAction";
import { useViewTransitionNavigate } from "@/hooks/useViewTransition";
import ViewTransitionLink from "@/components/ViewTransitionLink";
import { formatRequestReason } from "@/lib/mediaRequests";
import { isOpenRecord, knownPhase, recordText, type RequestPhase } from "@/lib/requestSystem";
import { watchlistTitlesAvailable } from "@/lib/watchlistTitles";
import { useT } from "@/i18n";
import ActionBar, {
  type ActionBarLink,
  type ActionBarPrimaryAction,
  type ActionBarSecondaryAction,
} from "./ActionBar";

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

/** Requests, actions and progress for a title outside the library. */
export default function RequestActionBar({ item, libraryHref }: RequestActionBarProps) {
  const t = useT();
  const navigate = useViewTransitionNavigate();
  const toggleWatchlist = useToggleWatchlistTitle();
  const featureStatus = useRequestFeatureStatus();
  const systemStatus = useRequestSystemStatus();
  const controls = useRequestAction();
  const plugin = usePluginTitle(item, { poll: true });
  const inLibrary = item.availability === "available" || Boolean(item.library_content_id);
  const openRecord = plugin?.record && isOpenRecord(plugin.record) ? plugin.record : undefined;
  const requestable = plugin?.requestable === true;
  const follow = useRequestFollow(
    requestable && openRecord?.mine === false ? item : undefined,
    plugin?.following,
  );
  useReadAgainWhenOver(openRecord !== undefined);
  const moreToRequest = useMoreToRequest(
    item,
    requestable && (openRecord !== undefined || inLibrary),
  );
  const target = {
    type: "create",
    mediaType: item.media_type,
    tmdbID: item.tmdb_id,
    title: item.title,
  } as const;
  const request = () => controls.start(target);

  let primaryAction: ActionBarPrimaryAction;
  if (openRecord) {
    primaryAction = {
      label: recordText(t, openRecord),
      icon: PHASE_ICONS[knownPhase(openRecord.phase) ?? "waiting"],
      disabled: true,
    };
  } else if (requestable && !inLibrary) {
    primaryAction = {
      label:
        item.media_type === "series"
          ? t("web.detail.request.requestSeries")
          : t("web.detail.request.requestMovie"),
      icon: Plus,
      pending: controls.isPending(target),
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
  } else if (systemStatus.data?.ready === false) {
    primaryAction = { label: t("web.requests.system.notReady"), icon: Ban, disabled: true };
  } else if (plugin?.record) {
    primaryAction = {
      label: recordText(t, plugin.record),
      icon: PHASE_ICONS[knownPhase(plugin.record.phase) ?? "ended"],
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
  if (follow) {
    secondaryActions.push({
      id: "follow",
      label: t(
        follow.following
          ? "web.detail.request.stopNotifying"
          : "web.detail.request.notifyWhenAvailable",
      ),
      icon: follow.following ? BellOff : Bell,
      pressed: follow.following,
      pending: follow.pending,
      onClick: follow.onToggle,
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
