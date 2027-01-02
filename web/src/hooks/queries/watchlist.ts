import { useMutation, useQueryClient, type QueryClient } from "@tanstack/react-query";
import {
  captureProfileRequestContext,
  isProfileRequestContextCurrent,
  type ProfileRequestContextSnapshot,
  StaleApiRequestContextError,
} from "@/api/client";
import type { ItemDetail } from "@/api/types";
import { v2 } from "@/api/v2/request";
import { toast } from "sonner";
import { t } from "@/i18n";
import {
  cancelItemDetailQueries,
  isItemDetailQueryKey,
  refetchDetailWhenWritesSettle,
  scheduleMediaSurfaceInvalidation,
  updateCatalogItemDetail,
} from "./mediaSurfaceRefresh";
import {
  PERSONAL_STATE_WRITE_TIMEOUT_MS,
  personalStateMutationOptions,
} from "./personalStateWrites";

type UpdateMenu = (saved: boolean) => void;

// Cards and detail pages share one queue per profile and item. A profile
// switch clears the mutation cache, but must not strand an already queued
// removal or send it with the new profile's credentials.
interface WatchlistQueue {
  tail: Promise<void>;
  confirmed: boolean;
  desired: boolean;
  menus: Set<UpdateMenu>;
}

const queues = new WeakMap<QueryClient, Map<string, WatchlistQueue>>();

function queueKey(authority: ProfileRequestContextSnapshot, itemId: string) {
  return JSON.stringify([authority.authContextVersion, authority.profileId, itemId]);
}

// The server can announce an earlier write before its HTTP response arrives.
// Keep the viewer's latest choice visible until the queue settles.
export function pendingWatchlistChoice(
  client: QueryClient,
  authority: ProfileRequestContextSnapshot | null,
  itemId: string,
) {
  const pending = queues.get(client);
  if (!authority || !pending?.size) return;
  return pending.get(queueKey(authority, itemId))?.desired;
}

function queueToggle(client: QueryClient, itemId: string, saved: boolean, updateMenu?: UpdateMenu) {
  const authority = captureProfileRequestContext();
  if (!authority) {
    toast.error(t("web.library.watchlist.updateFailed"));
    return Promise.reject(new StaleApiRequestContextError());
  }

  const key = queueKey(authority, itemId);
  const pending = queues.get(client) ?? new Map<string, WatchlistQueue>();
  queues.set(client, pending);
  let queue = pending.get(key);
  if (queue) {
    queue.desired = !saved;
  } else {
    queue = { tail: Promise.resolve(), confirmed: saved, desired: !saved, menus: new Set() };
    pending.set(key, queue);
  }
  if (updateMenu) queue.menus.add(updateMenu);

  // Re-entering a PIN changes the request token but keeps the profile's cache.
  const latestInSession = () => queue.tail === result && isProfileRequestContextCurrent(authority);
  const current = () =>
    latestInSession() && captureProfileRequestContext()?.profileId === authority.profileId;

  const show = (value: boolean) => {
    updateCatalogItemDetail(client, itemId, (detail) => ({
      ...detail,
      user_state: {
        ...detail.user_state,
        played: detail.user_state?.played ?? detail.user_data?.played ?? false,
        is_favorite: detail.user_state?.is_favorite ?? false,
        in_watchlist: value,
      },
    }));
  };

  // Start the optimistic update now, even when an earlier request is pending.
  const optimistic = cancelItemDetailQueries(client, itemId).then(() => {
    if (current()) show(queue.desired);
  });

  // A newly opened page or a prefetch may read the old value before the
  // server applies this write. Keep the rest of that response intact.
  const stopWatching = client.getQueryCache().subscribe((event) => {
    if (
      event.type !== "updated" ||
      event.action.type !== "success" ||
      !isItemDetailQueryKey(event.query.queryKey, itemId) ||
      !current()
    ) {
      return;
    }
    client.setQueryData<ItemDetail>(event.query.queryKey, (detail) => {
      if (!detail?.user_state || detail.user_state.in_watchlist === queue.desired) return;
      return { ...detail, user_state: { ...detail.user_state, in_watchlist: queue.desired } };
    });
  });

  const send = async () => {
    await optimistic;
    const options = {
      path: { item_id: itemId },
      profileContext: authority,
      timeoutMs: PERSONAL_STATE_WRITE_TIMEOUT_MS,
    };
    if (saved) await v2("DELETE /api/v2/watchlist/{item_id}", options);
    else await v2("PUT /api/v2/watchlist/{item_id}", options);
    queue.confirmed = !saved;
  };

  const settle = async (failed: boolean) => {
    stopWatching();
    // A detail may have loaded (or been cleared and reloaded) during the write.
    // Only the last intent can replace it, including on rollback.
    if (current()) await cancelItemDetailQueries(client, itemId);
    if (!latestInSession()) return;
    const profile = captureProfileRequestContext();
    if (!profile && failed) {
      // A mounted PIN prompt can retain the cache without an active profile.
      // Recheck it on the next read, never with the profile unset.
      void client.invalidateQueries({
        predicate: (query) => isItemDetailQueryKey(query.queryKey, itemId),
        refetchType: "none",
      });
    }
    if (profile?.profileId !== authority.profileId) return;
    show(queue.confirmed);
    // Cancelling a first read leaves no detail to patch. Restart it even
    // when another title's write delays the failure recovery below.
    void client.refetchQueries({
      type: "active",
      predicate: (query) =>
        query.state.status === "pending" && isItemDetailQueryKey(query.queryKey, itemId),
    });
    if (failed) {
      // A lost response can hide a committed write. Recheck active details
      // after other writes finish and leave inactive copies stale.
      refetchDetailWhenWritesSettle(client, itemId);
    }
    // Cards with their own list state must also follow the last choice.
    for (const update of queue.menus) update(queue.confirmed);
    if (failed) toast.error(t("web.library.watchlist.updateFailed"));
    else {
      toast.success(saved ? t("web.library.watchlist.removed") : t("web.library.watchlist.added"));
    }
    scheduleMediaSurfaceInvalidation(client, {
      itemId,
      skipItemDetail: true,
      skipSimilarItems: true,
    });
  };

  const result: Promise<void> = queue.tail
    .then(send, send)
    .then(
      () => settle(false),
      async (error) => {
        await settle(true);
        throw error;
      },
    )
    .finally(() => {
      if (queue.tail === result) pending.delete(key);
    });
  queue.tail = result;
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
    mutate: (saved: boolean, updateMenu?: UpdateMenu) =>
      toggle.mutate(queueToggle(client, itemId, saved, updateMenu)),
    mutateAsync: (saved: boolean) => toggle.mutateAsync(queueToggle(client, itemId, saved)),
  };
}
