import { useEffect, useRef } from "react";
import { useQueryClient } from "@tanstack/react-query";
import { toast } from "sonner";

import type { BookDetail, BookEdition, ItemDetail } from "@/api/types";
import { fetchCatalogItemDetail } from "@/hooks/queries/catalogRead";
import { catalogKeys } from "@/hooks/queries/keys";
import { t } from "@/i18n";
import { bookOf, playerFilesOf } from "@/lib/books";
import { useAudiobookPlaybackController } from "@/pages/audiobooks/player/audiobookPlaybackContext";
import { coldResumePosition } from "@/pages/audiobooks/player/smartRewind";
import { getAudiobookSmartRewind } from "@/pages/audiobooks/player/useAudiobookPrefs";

import { namesOf } from "./components/bookText";

/** Plays the audiobooks of a book, and says where each one is. */
export function useBookPlayer(item: ItemDetail, book: BookDetail, libraryId?: number) {
  const controller = useAudiobookPlaybackController();
  const queryClient = useQueryClient();
  const queryKey = catalogKeys.itemDetail(item.content_id, libraryId);
  // The read that a click waits for. Only the newest wish counts: anything else that is started, here
  // or in the player, ends the wait, and so does leaving the page.
  const waiting = useRef<AbortController>(null);
  useEffect(() => () => waiting.current?.abort(), [controller?.activeRequest]);

  const isOpen = (edition: BookEdition) =>
    controller?.activeRequest?.contentId === edition.content_id;

  function playAt(edition: BookEdition, seconds: number) {
    waiting.current?.abort();
    controller?.startPlayback({
      contentId: edition.content_id,
      title: item.title,
      author: namesOf(book.authors) || undefined,
      narrator: namesOf(edition.narrators) || undefined,
      posterUrl: item.poster_url,
      posterThumbhash: item.poster_thumbhash,
      files: playerFilesOf(edition),
      initialPositionSeconds: seconds,
    });
  }

  function resume(edition: BookEdition) {
    const saved = edition.position_seconds;
    playAt(edition, saved ? coldResumePosition(saved, getAudiobookSmartRewind()) : 0);
  }

  /**
   * Plays an edition as the server has it now, undefined when the book has it no longer. Without an
   * answer, the page's copy is the best one known.
   */
  async function playAsReadAgain(
    editionId: string,
    play: (edition: BookEdition | undefined) => void,
  ) {
    waiting.current?.abort();
    const { signal } = (waiting.current = new AbortController());
    const shown = book.editions.find(({ content_id: id }) => id === editionId);
    let current = shown;
    try {
      // Not through the page's query: a favorite or a rating cancels that one, and it then answers
      // with its old copy.
      const detail = await fetchCatalogItemDetail(item.content_id, libraryId, { signal });
      current = bookOf(detail).editions.find(({ content_id: id }) => id === editionId);
    } catch {
      // Offline, for example.
    }
    if (signal.aborted) return;
    play(current);
    if (Boolean(current) !== Boolean(shown)) void queryClient.invalidateQueries({ queryKey });
  }

  return {
    isOpen,
    isPlaying: (edition: BookEdition) => isOpen(edition) && Boolean(controller?.active?.playing),
    /** Where the profile is in it: live while it plays, else as saved. Undefined before it began. */
    positionOf: (edition: BookEdition): number | undefined =>
      (isOpen(edition) ? controller?.active?.currentTime : undefined) ?? edition.position_seconds,
    playAt,
    /** Goes on where the profile left off, or pauses what plays. */
    toggle(edition: BookEdition) {
      if (isOpen(edition) && controller?.active) {
        waiting.current?.abort();
        controller.toggleActivePlayback();
        return;
      }
      // The page can be behind another device. It then knows that it is outdated, or is being read.
      const query = queryClient.getQueryState(queryKey);
      const outdated = query?.isInvalidated || query?.fetchStatus === "fetching";
      if (!outdated || query.fetchStatus === "paused") {
        resume(edition);
        return;
      }
      void playAsReadAgain(edition.content_id, (current) => {
        if (current) resume(current);
        else toast.error(t("web.detail.books.link.refused.gone"));
      });
    },
    playAsReadAgain,
  };
}

export type BookPlayer = ReturnType<typeof useBookPlayer>;
