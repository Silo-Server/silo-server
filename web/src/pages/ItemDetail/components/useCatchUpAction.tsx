import { lazy, Suspense, type ReactNode } from "react";
import { useLocation } from "react-router";

import type { ItemDetail } from "@/api/types";
import { useOpenedOnce } from "@/hooks/useOpenedOnce";
import { useWatchPlaybackController } from "@/playback/watchPlaybackContext";

import type { ActionBarProps } from "./ActionBar";
import { buildPrePlayStartInput } from "./prePlayStart";
import { useCatchMeUp, useCatchUpLine } from "./useCatchMeUp";

// The dialog and the recap rows it draws load on the first tap.
const CatchMeUpDialog = lazy(() => import("./CatchMeUpDialog"));

/**
 * "Catch me up" for a page's action bar: the props that offer it there, and the dialog they open.
 * It recaps the version the page will play, and the dialog's Play starts what the page's Play
 * would: that version, with the page's audio and subtitle picks.
 */
export function useCatchUpAction(
  item: Pick<ItemDetail, "content_id" | "type">,
  props: ActionBarProps,
): { actions: Pick<ActionBarProps, "onCatchUp" | "catchUpLine">; dialog: ReactNode } {
  const catchMeUp = useCatchMeUp(item, props.selectedVersion?.file_id);
  const catchUpLine = useCatchUpLine(catchMeUp);
  const mounted = useOpenedOnce(catchMeUp.open);
  const playbackController = useWatchPlaybackController();
  const location = useLocation();
  const play = (target: { content_id: string; file_id: string }) => {
    playbackController.startPlayback(
      buildPrePlayStartInput(props, {
        contentId: target.content_id,
        fileId: props.selectedVersion?.file_id ?? Number(target.file_id),
        returnHref: `${location.pathname}${location.search}`,
      }),
      "viewer",
    );
  };
  return {
    actions: { onCatchUp: catchMeUp.available ? catchMeUp.tap : undefined, catchUpLine },
    dialog: mounted ? (
      <Suspense fallback={null}>
        <CatchMeUpDialog
          catchMeUp={catchMeUp}
          splitFilm={(props.selectedVersion?.presentation_part_total ?? 0) > 1}
          onPlay={play}
        />
      </Suspense>
    ) : null,
  };
}
