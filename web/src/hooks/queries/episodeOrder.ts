import {
  keepPreviousData,
  useMutation,
  useQuery,
  useQueryClient,
  type QueryClient,
} from "@tanstack/react-query";
import { toast } from "sonner";
import { StaleApiRequestContextError } from "@/api/client";
import { adminTaskJobFromV2 } from "@/api/v2/adminTasks";
import { withETag } from "@/api/v2/etag";
import { v2, V2ProblemError } from "@/api/v2/request";
import type { V2Body, V2Result } from "@/api/v2/request";
import { useRealtimeEventsActions } from "@/components/realtimeEventsContext";
import { t } from "@/i18n";
import { invalidateSeriesEpisodes } from "./items";
import { catalogKeys, isItemUnavailableEpisodesKey, requestKeys } from "./keys";

export type EpisodeOrderState = V2Result<"GET /api/v2/admin/items/{id}/episode-order">;
export type EpisodeOrderChoice = EpisodeOrderState["choice"];
export type EpisodeOrderOption = EpisodeOrderState["providers"][number]["orders"][number];
type EpisodeOrderSave = V2Body<"PUT /api/v2/admin/items/{id}/episode-order">;

const episodeOrderKey = (contentId: string, withOrders: boolean) =>
  ["episode-order", contentId, withOrders ? "orders" : "choice"] as const;

async function readEpisodeOrder(
  contentId: string,
  withOrders: boolean,
): Promise<EpisodeOrderState & { etag: string }> {
  const { body, etag } = await withETag("GET /api/v2/admin/items/{id}/episode-order", {
    path: { id: contentId },
    query: { orders: withOrders },
  });
  return { ...body, etag };
}

/**
 * A series' episode order. With `withOrders`, the server also asks each
 * provider which orders it offers, which the dialog needs and the series page
 * note does not. Admins and metadata curators only.
 */
export function useEpisodeOrder(contentId: string, withOrders: boolean, enabled = true) {
  return useQuery({
    queryKey: episodeOrderKey(contentId, withOrders),
    // The ETag guards the next save of the order or the arranged seasons.
    queryFn: () => readEpisodeOrder(contentId, withOrders),
    staleTime: withOrders ? 5 * 60_000 : 30_000,
    enabled: enabled && contentId !== "",
  });
}

/** Someone else saved the order or the seasons since they were loaded. */
export const isEpisodeOrderConflict = (err: unknown): err is V2ProblemError =>
  err instanceof V2ProblemError && err.status === 412;

/**
 * A saved order or arrangement changes the order and the arrangements. A
 * conflict keeps the arrangements: the admin is still editing one.
 */
function invalidateEpisodeOrder(
  queryClient: QueryClient,
  contentId: string,
  { arrangements = true } = {},
) {
  void queryClient.invalidateQueries({ queryKey: ["episode-order", contentId] });
  // Cached arrangements carry the revision a save moves past.
  if (arrangements) void queryClient.invalidateQueries({ queryKey: ["custom-seasons", contentId] });
}

/**
 * The series' seasons are, or are about to be, renumbered, so a cached
 * Request chip could ask for another season: offer none until a fresh read
 * answers.
 */
function resetSeasonRequests(queryClient: QueryClient, contentId: string) {
  return queryClient.resetQueries({ queryKey: requestKeys.seasonStateTitle(contentId) });
}

/**
 * After a save failed with something other than a conflict: whether the
 * server stored it anyway (its revision moved past `sentETag` to the choice
 * sent), so only the refresh that renumbers the series did not start. Answers
 * the stored order's ETag when it did, else null.
 */
export async function storedDespiteError(
  queryClient: QueryClient,
  contentId: string,
  sentETag: string,
  sent: EpisodeOrderChoice,
): Promise<string | null> {
  try {
    const state = await queryClient.fetchQuery({
      queryKey: episodeOrderKey(contentId, false),
      queryFn: () => readEpisodeOrder(contentId, false),
      staleTime: 0,
    });
    const stored = state.choice;
    const landed =
      state.etag !== sentETag &&
      stored.provider === sent.provider &&
      stored.order_id === sent.order_id &&
      stored.file_order === sent.file_order &&
      stored.layout === sent.layout;
    if (!landed) return null;
    void resetSeasonRequests(queryClient, contentId);
    return state.etag;
  } catch {
    return null;
  }
}

/**
 * After an arrangement save failed: whether the stored arrangement holds the
 * seasons sent, episode for episode. storedDespiteError compares only the
 * order around it, which another admin's arrangement from the same order
 * matches too.
 */
export async function arrangementStored(
  contentId: string,
  sent: ReadonlyArray<{ number: number; episodes: readonly string[] }>,
): Promise<boolean> {
  const keysBySeason = (seasons: ReadonlyArray<{ number: number; episodes: readonly string[] }>) =>
    new Map(
      seasons.filter((s) => s.episodes.length > 0).map((s) => [s.number, s.episodes.join("\n")]),
    );
  try {
    const stored = await v2("GET /api/v2/admin/items/{id}/custom-seasons", {
      path: { id: contentId },
      timeoutMs: 60_000,
    });
    const want = keysBySeason(sent);
    const got = keysBySeason(
      stored.seasons.map((s) => ({ number: s.number, episodes: s.episodes.map((e) => e.key) })),
    );
    return want.size === got.size && [...want].every(([n, keys]) => got.get(n) === keys);
  } catch {
    return false;
  }
}

/** Saves of a series' order and arrangement share it: the series page shows one renumbering. */
export const episodeOrderSaveKey = (contentId: string) =>
  ["episode-order-save", contentId] as const;

/** The save landed, but the refresh it queued to renumber the series failed. */
class RenumberFailedError extends Error {
  readonly toastId: string | number;
  constructor(toastId: string | number, cause: unknown) {
    super("renumbering failed", { cause });
    this.name = "RenumberFailedError";
    this.toastId = toastId;
  }
}

/** Whether a save's error is its renumbering failing, after the save itself landed. */
export const isRenumberFailure = (err: unknown) => err instanceof RenumberFailedError;

interface SaveVariables<B> {
  etag: string;
  body: B;
  /** Runs once the server stored the save, before the series is renumbered. */
  onSaved?: () => void;
}

/**
 * A save that queues the refresh renumbering the series, then follows that
 * job in a toast until it ends. The mutation stays pending until then, and
 * its hook-level callbacks run after the dialog that started it closed.
 */
function useRenumberingSave<B>(
  contentId: string,
  title: string,
  put: (etag: string, body: B) => Promise<V2Result<"PUT /api/v2/admin/items/{id}/episode-order">>,
) {
  const queryClient = useQueryClient();
  const { awaitAdminJob } = useRealtimeEventsActions();
  return useMutation({
    mutationKey: episodeOrderSaveKey(contentId),
    retry: false,
    mutationFn: async ({ etag, body, onSaved }: SaveVariables<B>) => {
      const job = adminTaskJobFromV2(await put(etag, body));
      // The dialog closes first, so its queries do not reload for nothing.
      onSaved?.();
      invalidateEpisodeOrder(queryClient, contentId);
      // Reset again when the job ends: a read while it runs answers against
      // the catalog's old numbering.
      void resetSeasonRequests(queryClient, contentId);
      const toastId = toast.loading(t("web.item.episodeOrder.applying", { title }), {
        description: t("web.item.episodeOrder.appliedBody"),
      });
      try {
        await awaitAdminJob(job.id);
      } catch (err) {
        throw new RenumberFailedError(toastId, err);
      }
      return { toastId };
    },
    onSuccess: async ({ toastId }) => {
      toast.success(t("web.item.episodeOrder.appliedDone", { title }), {
        id: toastId,
        description: undefined,
      });
      invalidateEpisodeOrder(queryClient, contentId);
      await Promise.all([
        resetSeasonRequests(queryClient, contentId),
        queryClient.invalidateQueries({ queryKey: ["items", "detail", contentId] }),
        queryClient.invalidateQueries({ queryKey: ["catalog", "items", contentId, "detail"] }),
        // Missing episodes carry the numbers the renumbering changed. Their
        // lists are keyed by season, which this hook does not know.
        queryClient.invalidateQueries({
          queryKey: catalogKeys.all,
          predicate: (query) => isItemUnavailableEpisodesKey(query.queryKey),
        }),
        invalidateSeriesEpisodes(queryClient, contentId),
      ]);
    },
    onError: (err) => {
      if (err instanceof RenumberFailedError) {
        // Signed out or switched account while it ran: nothing failed.
        if (err.cause instanceof StaleApiRequestContextError) toast.dismiss(err.toastId);
        else
          toast.error(t("web.item.episodeOrder.applyFailed", { title }), {
            id: err.toastId,
            description: undefined,
          });
        invalidateEpisodeOrder(queryClient, contentId);
        void resetSeasonRequests(queryClient, contentId);
        void invalidateSeriesEpisodes(queryClient, contentId);
        return;
      }
      // The save itself failed; the dialog says so.
      invalidateEpisodeOrder(queryClient, contentId, {
        arrangements: !isEpisodeOrderConflict(err),
      });
    },
  });
}

export function useSaveEpisodeOrder(contentId: string, title: string) {
  return useRenumberingSave<EpisodeOrderSave>(contentId, title, (etag, body) =>
    v2("PUT /api/v2/admin/items/{id}/episode-order", {
      path: { id: contentId },
      headers: { "If-Match": etag },
      body,
    }),
  );
}

export type CustomSeasons = V2Result<"GET /api/v2/admin/items/{id}/custom-seasons">;
export type CustomSeason = CustomSeasons["seasons"][number];
export type CustomSeasonEpisode = CustomSeason["episodes"][number];
export type EpisodeOrderFileFit = CustomSeasons["file_order_fits"][number];
type CustomSeasonsSave = V2Body<"PUT /api/v2/admin/items/{id}/custom-seasons">;

/**
 * A series' arranged seasons. With `startFrom`, a fresh arrangement from that
 * order's seasons instead of the stored one; with `keepPrevious`, the last
 * order's seasons stay while another order's load. Either carries how the
 * series' files fit its base order.
 */
export function useCustomSeasons(
  contentId: string,
  enabled: boolean,
  startFrom: EpisodeOrderChoice | null,
  keepPrevious = false,
) {
  return useQuery({
    queryKey: ["custom-seasons", contentId, startFrom] as const,
    queryFn: async ({ signal }): Promise<CustomSeasons & { etag: string }> => {
      const { body, etag } = await withETag("GET /api/v2/admin/items/{id}/custom-seasons", {
        path: { id: contentId },
        query: startFrom
          ? {
              start_over: true,
              provider: startFrom.provider,
              order_id: startFrom.order_id,
              file_order: startFrom.file_order,
            }
          : {},
        signal,
        timeoutMs: 60_000,
      });
      return { ...body, etag };
    },
    enabled,
    staleTime: Infinity,
    // The stored arrangement loads fresh on every opening; an order's own
    // seasons are kept a while, so switching layouts and orders back and
    // forth shows them at once.
    gcTime: startFrom ? 5 * 60_000 : 0,
    placeholderData: keepPrevious ? keepPreviousData : undefined,
    retry: false,
  });
}

export function useSaveCustomSeasons(contentId: string, title: string) {
  return useRenumberingSave<CustomSeasonsSave>(contentId, title, (etag, body) =>
    v2("PUT /api/v2/admin/items/{id}/custom-seasons", {
      path: { id: contentId },
      headers: { "If-Match": etag },
      body,
    }),
  );
}

/** Stores a poster for an arranged season; saving the seasons puts it on the season. */
export function useUploadCustomSeasonPoster(contentId: string) {
  return useMutation({
    retry: false,
    mutationFn: (image: File) =>
      v2("POST /api/v2/admin/items/{id}/custom-seasons/posters", {
        path: { id: contentId },
        form: { image },
      }),
  });
}
