import type { QueryClient } from "@tanstack/react-query";
import {
  leafUserData,
  type HomeSectionItemsResponse,
  type ItemDetail,
  type LeafItemUserData,
  type SectionItem,
  type WatchDetail,
} from "@/api/types";
import type { BooksHome } from "./booksHome";
import type { ProgressList } from "./progress";
import { catalogKeys, progressKeys, sectionKeys } from "./keys";
import { isBooksHomeQueryKey } from "@/lib/queryInvalidation";
import { updateCachedEdition } from "./mediaSurfaceRefresh";

export interface PlaybackProgressSnapshot {
  contentId: string;
  positionSeconds: number;
  durationSeconds?: number;
  lastFileId?: number | null;
  lastResolution?: string;
  lastHDR?: boolean;
  lastCodecVideo?: string;
  lastEditionKey?: string;
  updatedAt?: string;
}

function mergeLeafProgress(
  existing: LeafItemUserData | undefined,
  snapshot: PlaybackProgressSnapshot,
): LeafItemUserData {
  const rawPosition = Math.max(0, snapshot.positionSeconds);
  const durationSeconds = snapshot.durationSeconds ?? existing?.duration_seconds;
  // Mirror the server model: played is a one-way latch (a rewatch keeps the
  // watched badge), completion clears the resume point, and any nonzero
  // position is an active resume point.
  const completedNow =
    durationSeconds != null && durationSeconds > 0 && rawPosition >= durationSeconds;
  const played = existing?.played === true || completedNow;
  const positionSeconds = completedNow ? 0 : rawPosition;

  return {
    played,
    is_in_progress: positionSeconds > 0,
    position_seconds: positionSeconds,
    duration_seconds: durationSeconds,
    last_file_id: snapshot.lastFileId ?? existing?.last_file_id,
    last_resolution: snapshot.lastResolution ?? existing?.last_resolution,
    last_hdr: snapshot.lastHDR ?? existing?.last_hdr,
    last_codec_video: snapshot.lastCodecVideo ?? existing?.last_codec_video,
    last_edition_key: snapshot.lastEditionKey ?? existing?.last_edition_key,
  };
}

function applySnapshotToItemDetail(
  existing: ItemDetail | undefined,
  snapshot: PlaybackProgressSnapshot,
): ItemDetail | undefined {
  if (!existing) return existing;

  const currentUserData = leafUserData(existing.user_data);

  return {
    ...existing,
    user_data: mergeLeafProgress(currentUserData, snapshot),
  };
}

function applySnapshotToWatchDetail(
  existing: WatchDetail | undefined,
  snapshot: PlaybackProgressSnapshot,
): WatchDetail | undefined {
  if (!existing) return existing;

  return {
    ...existing,
    user_data: mergeLeafProgress(existing.user_data, snapshot),
  };
}

type Card = Pick<
  SectionItem,
  "content_id" | "play_content_id" | "book" | "position_seconds" | "duration_seconds"
>;

/** The cards of a cached BooksHome, which come in several lists. */
function updateBooksHomes(queryClient: QueryClient, updated: (card: Card) => Card) {
  const homes = queryClient.getQueryCache().findAll({
    predicate: ({ queryKey }) => isBooksHomeQueryKey(queryKey),
  });
  for (const query of homes) {
    const home = query.state.data as BooksHome | undefined;
    if (!home) continue;
    const { dataUpdatedAt: updatedAt, isInvalidated } = query.state;
    queryClient.setQueryData<BooksHome>(
      query.queryKey,
      { ...home, inProgress: home.inProgress.map((card) => ({ ...card, ...updated(card) })) },
      { updatedAt },
    );
    if (isInvalidated) query.invalidate();
  }
}

/** Shows progress on the cards that name the edition: its book's card and its own Continue card. */
function updateEditionCards(queryClient: QueryClient, editionId: string, ratio: number) {
  const isBookCard = (card: Card) => card.book && card.play_content_id === editionId;
  const isOwnCard = (card: Card) => card.content_id === editionId && card.duration_seconds;
  const progressRatio = ratio > 0 && ratio < 1 ? ratio : undefined;
  function updated(card: Card): Card {
    if (isBookCard(card))
      return { ...card, book: { ...card.book!, progress_ratio: progressRatio } };
    if (isOwnCard(card)) return { ...card, position_seconds: ratio * card.duration_seconds! };
    return card;
  }
  updateBooksHomes(queryClient, (card) => updated(card));
  const lists = queryClient
    .getQueryCache()
    .findAll({ predicate: ({ queryKey: [family, kind] }) => isCardList(family, kind) });
  for (const query of lists) {
    const data = query.state.data as Partial<HomeSectionItemsResponse & { items: Card[] }>;
    const cards: Card[] | undefined = data?.section?.items ?? data?.items;
    if (!Array.isArray(cards)) continue;
    if (!cards.some((card) => isBookCard(card) || isOwnCard(card))) continue;
    const next = cards.map(updated);
    // The rest of the list is as old as before, and still owes a refresh if it did.
    const { dataUpdatedAt: updatedAt, isInvalidated } = query.state;
    queryClient.setQueryData(
      query.queryKey,
      data.section
        ? { ...data, section: { ...data.section, items: next } }
        : { ...data, items: next },
      { updatedAt },
    );
    if (isInvalidated) query.invalidate();
  }
}

function isCardList(family: unknown, kind: unknown) {
  return family === sectionKeys.all[0] || (family === catalogKeys.all[0] && kind === "list");
}

/**
 * Shows how far the profile is into an audiobook or ebook on the cached page of its book and on
 * the cards, before the server is asked again. The ratio is of the whole edition, and only an
 * audiobook has a position.
 */
export function applyEditionProgress(
  queryClient: QueryClient,
  editionId: string,
  ratio: number,
  positionSeconds?: number,
) {
  const partWay = ratio > 0 && ratio < 1;
  updateCachedEdition(queryClient, editionId, (edition) => ({
    ...edition,
    played: edition.played || ratio >= 1,
    progress_ratio: partWay ? ratio : undefined,
    position_seconds: partWay ? positionSeconds : undefined,
  }));
  updateEditionCards(queryClient, editionId, ratio);
}

export function applyPlaybackProgressToCache(
  queryClient: QueryClient,
  snapshot: PlaybackProgressSnapshot,
) {
  for (const [queryKey, existing] of queryClient.getQueriesData<ItemDetail>({
    queryKey: ["catalog", "items", snapshot.contentId, "detail"],
  })) {
    queryClient.setQueryData<ItemDetail>(queryKey, applySnapshotToItemDetail(existing, snapshot));
  }
  for (const [queryKey, existing] of queryClient.getQueriesData<ItemDetail>({
    queryKey: ["items", "detail", snapshot.contentId],
  })) {
    queryClient.setQueryData<ItemDetail>(queryKey, applySnapshotToItemDetail(existing, snapshot));
  }
  for (const [queryKey, existing] of queryClient.getQueriesData<WatchDetail>({
    queryKey: ["items", "watchDetail", snapshot.contentId],
  })) {
    queryClient.setQueryData<WatchDetail>(queryKey, applySnapshotToWatchDetail(existing, snapshot));
  }

  const updatedAt = snapshot.updatedAt ?? new Date().toISOString();
  for (const [queryKey, existing] of queryClient.getQueriesData<ProgressList>({
    queryKey: progressKeys.all,
  })) {
    if (!existing) continue;

    const nextItems = existing.items.map((entry) => {
      if (entry.media_item_id !== snapshot.contentId) return entry;
      const rawPosition = Math.max(0, snapshot.positionSeconds);
      const duration = snapshot.durationSeconds ?? entry.duration_seconds;
      // Mirror the server model: completion latches and clears the resume point.
      const completedNow = duration > 0 && rawPosition >= duration;
      return {
        ...entry,
        position_seconds: completedNow ? 0 : rawPosition,
        duration_seconds: duration,
        completed: entry.completed || completedNow,
        updated_at: updatedAt,
      };
    });

    queryClient.setQueryData<ProgressList>(queryKey, {
      ...existing,
      items: nextItems,
    });
  }
}
