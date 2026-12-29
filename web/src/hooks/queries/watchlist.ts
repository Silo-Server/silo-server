import { useMutation, useQueryClient, type QueryClient } from "@tanstack/react-query";
import {
  captureProfileRequestContext,
  isCapturedProfileAuthorityActive,
  StaleApiRequestContextError,
} from "@/api/client";
import { v2 } from "@/api/v2/request";
import { toast } from "sonner";
import { t } from "@/i18n";
import {
  cancelItemDetailQueries,
  scheduleMediaSurfaceInvalidation,
  updateCatalogItemDetail,
} from "./mediaSurfaceRefresh";
import {
  PERSONAL_STATE_WRITE_TIMEOUT_MS,
  personalStateMutationOptions,
} from "./personalStateWrites";

// Cards and detail pages share one queue per profile and item. A profile
// switch clears the mutation cache, but must not strand an already queued
// removal or send it with the new profile's credentials.
const queues = new WeakMap<QueryClient, Map<string, Promise<void>>>();

function queueToggle(client: QueryClient, itemId: string, saved: boolean) {
  const authority = captureProfileRequestContext();
  if (!authority) {
    toast.error(t("web.library.watchlist.updateFailed"));
    return Promise.reject(new StaleApiRequestContextError());
  }

  const key = JSON.stringify([authority.authContextVersion, authority.profileId, itemId]);
  const pending = queues.get(client) ?? new Map<string, Promise<void>>();
  queues.set(client, pending);

  const run = async () => {
    const active = () => isCapturedProfileAuthorityActive(authority);
    let previous: boolean | undefined;
    const setSaved = (value: boolean) => {
      updateCatalogItemDetail(client, itemId, (detail) => {
        previous ??= detail.user_state?.in_watchlist ?? saved;
        return {
          ...detail,
          user_state: {
            ...detail.user_state,
            played: detail.user_state?.played ?? detail.user_data?.played ?? false,
            is_favorite: detail.user_state?.is_favorite ?? false,
            in_watchlist: value,
          },
        };
      });
    };

    // Wait for the preceding rollback before taking our own starting value.
    if (active()) {
      await cancelItemDetailQueries(client, itemId);
      if (active()) setSaved(!saved);
    }
    try {
      const options = {
        path: { item_id: itemId },
        profileContext: authority,
        timeoutMs: PERSONAL_STATE_WRITE_TIMEOUT_MS,
      };
      if (saved) await v2("DELETE /api/v2/watchlist/{item_id}", options);
      else await v2("PUT /api/v2/watchlist/{item_id}", options);
      if (active()) {
        toast.success(
          saved ? t("web.library.watchlist.removed") : t("web.library.watchlist.added"),
        );
      }
    } catch (error) {
      if (active()) {
        if (previous !== undefined) setSaved(previous);
        toast.error(t("web.library.watchlist.updateFailed"));
      }
      throw error;
    } finally {
      if (active()) {
        scheduleMediaSurfaceInvalidation(client, {
          itemId,
          skipItemDetail: true,
          skipSimilarItems: true,
        });
      }
    }
  };

  const result = (pending.get(key) ?? Promise.resolve()).then(run, run).finally(() => {
    if (pending.get(key) === result) pending.delete(key);
  });
  pending.set(key, result);
  return result;
}

export function useToggleWatchlist(itemId: string) {
  const client = useQueryClient();
  // Track the queued work without storing access or PIN tokens in mutation variables.
  const toggle = useMutation({
    ...personalStateMutationOptions,
    mutationFn: (write: Promise<void>) => write,
  });
  return {
    isPending: toggle.isPending,
    mutate: (saved: boolean) => toggle.mutate(queueToggle(client, itemId, saved)),
    mutateAsync: (saved: boolean) => toggle.mutateAsync(queueToggle(client, itemId, saved)),
  };
}
