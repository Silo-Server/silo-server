import { useMutation, useQueryClient } from "@tanstack/react-query";
import { v2 } from "@/api/v2/request";
import { toast } from "sonner";
import { t } from "@/i18n";
import { requestKeys } from "./keys";
import {
  cancelItemDetailQueries,
  scheduleMediaSurfaceInvalidation,
  updateCatalogItemDetail,
} from "./mediaSurfaceRefresh";
import {
  PERSONAL_STATE_WRITE_TIMEOUT_MS,
  personalStateMutationOptions,
} from "./personalStateWrites";
import { invalidateRequestSurfaces } from "./useRequests";

export function useToggleWatchlist(itemId: string) {
  const queryClient = useQueryClient();

  return useMutation({
    ...personalStateMutationOptions,
    mutationFn: (currentlyInWatchlist: boolean) =>
      currentlyInWatchlist
        ? v2("DELETE /api/v2/watchlist/{item_id}", {
            path: { item_id: itemId },
            timeoutMs: PERSONAL_STATE_WRITE_TIMEOUT_MS,
          })
        : v2("PUT /api/v2/watchlist/{item_id}", {
            path: { item_id: itemId },
            timeoutMs: PERSONAL_STATE_WRITE_TIMEOUT_MS,
          }),
    onMutate: async (currentlyInWatchlist: boolean) => {
      await cancelItemDetailQueries(queryClient, itemId);
      updateCatalogItemDetail(queryClient, itemId, (detail) => ({
        ...detail,
        user_state: {
          ...detail.user_state,
          played: detail.user_state?.played ?? detail.user_data?.played ?? false,
          is_favorite: detail.user_state?.is_favorite ?? false,
          in_watchlist: !currentlyInWatchlist,
        },
      }));
    },
    // Revert only this mutation's own field. Restoring a whole snapshot would
    // discard a concurrent favorite/watched toggle's optimistic state.
    onError: (_err, currentlyInWatchlist) => {
      updateCatalogItemDetail(queryClient, itemId, (detail) => ({
        ...detail,
        user_state: {
          ...detail.user_state,
          played: detail.user_state?.played ?? detail.user_data?.played ?? false,
          is_favorite: detail.user_state?.is_favorite ?? false,
          in_watchlist: currentlyInWatchlist,
        },
      }));
      toast.error(t("web.library.watchlist.updateFailed"));
    },
    onSuccess: (_data, currentlyInWatchlist) => {
      toast.success(
        currentlyInWatchlist
          ? t("web.library.watchlist.removed")
          : t("web.library.watchlist.added"),
      );
    },
    onSettled: (_data, _err, currentlyInWatchlist) => {
      scheduleMediaSurfaceInvalidation(queryClient, {
        itemId,
        skipItemDetail: true,
        skipSimilarItems: true,
      });
      // A request card can show this item even without a library link.
      // Removing it can also withdraw a request from the admin queue.
      if (currentlyInWatchlist) {
        invalidateRequestSurfaces(queryClient);
      } else {
        queryClient.invalidateQueries({ queryKey: requestKeys.all });
      }
    },
  });
}
