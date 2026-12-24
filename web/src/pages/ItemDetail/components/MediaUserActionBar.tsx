import { lazy, Suspense, useCallback, useState } from "react";
import { useLocation } from "react-router";
import { joinList } from "@/lib/appLocale";
import type { ItemDetail } from "@/api/types";
import { useToggleFavorite } from "@/hooks/queries/favorites";
import { useDeleteRating, useSetRating } from "@/hooks/queries/ratings";
import { useToggleWatchlist } from "@/hooks/queries/watchlist";
import { canMarkNotInterested, useToggleNotInterested } from "@/hooks/queries/notInterested";
import AllowTitleDialog from "@/components/profiles/AllowTitleDialog";
import {
  hasAllowableProfile,
  useCanManageTitleAllowances,
  useTitleAllowanceProfiles,
} from "@/hooks/queries/titleAllowances";
import { useOpenedOnce } from "@/hooks/useOpenedOnce";
import { useT } from "@/i18n";
import { useWatchPlaybackController } from "@/playback/watchPlaybackContext";

import ActionBar, { type ActionBarProps } from "./ActionBar";
import { issueTargetOfItem } from "@/lib/issueText";
import { buildPrePlayStartInput } from "./prePlayStart";
import { useCatchMeUp } from "./useCatchMeUp";
import { useDetailWatchedActions } from "./useDetailWatchedActions";

// The dialog and the recap rows it draws load on the first tap.
const CatchMeUpDialog = lazy(() => import("./CatchMeUpDialog"));

type UserActionProps =
  | "isWatched"
  | "watchedLabel"
  | "onToggleWatched"
  | "isUpdatingWatched"
  | "onMarkUnwatched"
  | "onToggleFavorite"
  | "isFavorite"
  | "onToggleWatchlist"
  | "inWatchlist"
  | "onToggleNotInterested"
  | "notInterested"
  | "onAllowForProfiles"
  | "allowForLabel"
  | "rating"
  | "onRatingChange";

interface MediaUserActionBarProps extends Omit<ActionBarProps, UserActionProps> {
  item: ItemDetail;
}

/**
 * Owns the frequently changing mutation state for the detail-page user actions.
 * Keeping these hooks below the page content boundary prevents a mutation's
 * pending/settled notifications from re-rendering the hero and below-fold page.
 */
export default function MediaUserActionBar({ item, ...props }: MediaUserActionBarProps) {
  const t = useT();
  const isFavorite = item.user_state?.is_favorite ?? false;
  const inWatchlist = item.user_state?.in_watchlist ?? false;
  const notInterested = item.user_state?.not_interested ?? false;
  const watchedActions = useDetailWatchedActions(item);
  const { mutate: toggleFavorite } = useToggleFavorite(item.content_id);
  const { mutate: toggleWatchlist } = useToggleWatchlist(item.content_id);
  const { mutate: toggleNotInterested } = useToggleNotInterested(item.content_id);
  const { mutate: setRating } = useSetRating(item.content_id);
  const { mutate: deleteRating } = useDeleteRating(item.content_id);
  const handleToggleFavorite = useCallback(
    () => toggleFavorite(isFavorite),
    [isFavorite, toggleFavorite],
  );
  const handleToggleWatchlist = useCallback(
    () => toggleWatchlist(inWatchlist),
    [inWatchlist, toggleWatchlist],
  );
  const handleToggleNotInterested = useCallback(
    () => toggleNotInterested(notInterested),
    [notInterested, toggleNotInterested],
  );
  const canManageAllowances = useCanManageTitleAllowances() && canMarkNotInterested(item.type);
  const { data: allowanceProfiles } = useTitleAllowanceProfiles(
    item.content_id,
    canManageAllowances,
  );
  const [allowDialogOpen, setAllowDialogOpen] = useState(false);
  const showAllowFor = canManageAllowances && hasAllowableProfile(allowanceProfiles);
  const allowedNames = (allowanceProfiles ?? [])
    .filter((p) => p.state === "allowed" || p.state === "allowed_by_collection")
    .map((p) => p.name);
  // Series and movie pages only: the hook reads nothing for any other type. It recaps the version
  // the page will play, which the dialog's Play starts too.
  const catchMeUp = useCatchMeUp(item, props.selectedVersion?.file_id);
  const catchMeUpMounted = useOpenedOnce(catchMeUp.open);
  const playbackController = useWatchPlaybackController();
  const location = useLocation();
  // The dialog's Play starts what the page's Play would: the selected version and the picks.
  const playFromCatchMeUp = (target: { content_id: string; file_id: string }) => {
    playbackController.startPlayback(
      buildPrePlayStartInput(props, {
        contentId: target.content_id,
        fileId: props.selectedVersion?.file_id ?? Number(target.file_id),
        returnHref: `${location.pathname}${location.search}`,
      }),
      "viewer",
    );
  };
  const handleRatingChange = useCallback(
    (rating: number | null) => {
      if (rating === null) {
        deleteRating();
      } else {
        setRating(rating);
      }
    },
    [deleteRating, setRating],
  );

  return (
    <>
      <ActionBar
        {...props}
        {...watchedActions}
        itemTitle={item.title}
        reportSubject={props.reportKind ? issueTargetOfItem(item, props.reportKind) : undefined}
        onToggleFavorite={handleToggleFavorite}
        isFavorite={isFavorite}
        onToggleWatchlist={handleToggleWatchlist}
        inWatchlist={inWatchlist}
        onToggleNotInterested={
          canMarkNotInterested(item.type) && item.user_state ? handleToggleNotInterested : undefined
        }
        notInterested={notInterested}
        onAllowForProfiles={showAllowFor ? () => setAllowDialogOpen(true) : undefined}
        allowForLabel={
          allowedNames.length > 0
            ? t("web.detail.actions.allowedFor", { profiles: joinList(allowedNames) })
            : t("web.detail.actions.allowFor")
        }
        rating={item.user_rating ?? null}
        onRatingChange={handleRatingChange}
        secondaryActions={
          catchMeUp.available
            ? [
                ...(props.secondaryActions ?? []),
                {
                  id: "catch-me-up",
                  label: t("web.detail.actions.catchMeUp"),
                  onClick: catchMeUp.tap,
                },
              ]
            : props.secondaryActions
        }
      />
      {catchMeUpMounted && (
        <Suspense fallback={null}>
          <CatchMeUpDialog
            catchMeUp={catchMeUp}
            splitFilm={(props.selectedVersion?.presentation_part_total ?? 0) > 1}
            onPlay={playFromCatchMeUp}
          />
        </Suspense>
      )}
      {showAllowFor && (
        <AllowTitleDialog
          open={allowDialogOpen}
          onOpenChange={setAllowDialogOpen}
          itemId={item.content_id}
          itemTitle={item.title}
          profiles={allowanceProfiles ?? []}
        />
      )}
    </>
  );
}
