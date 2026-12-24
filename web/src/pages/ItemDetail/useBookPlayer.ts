import { useRef } from "react";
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
  const reading = useRef(false);

  const isOpen = (edition: BookEdition) =>
    controller?.activeRequest?.contentId === edition.content_id;

  function playAt(edition: BookEdition, seconds: number) {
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

  /** The edition as the server has it now, or undefined when the book has it no longer. */
  async function readAgain(editionId: string): Promise<BookEdition | undefined> {
    const detail = await queryClient.fetchQuery({
      queryKey,
      queryFn: ({ signal }) => fetchCatalogItemDetail(item.content_id, libraryId, { signal }),
      staleTime: 0,
      // Offline it fails at once, instead of answering a click much later.
      networkMode: "always",
    });
    return bookOf(detail).editions.find(({ content_id: id }) => id === editionId);
  }

  return {
    isOpen,
    isPlaying: (edition: BookEdition) => isOpen(edition) && Boolean(controller?.active?.playing),
    /** Where the profile is in it: live while it plays, else as saved. Undefined before it began. */
    positionOf: (edition: BookEdition): number | undefined =>
      (isOpen(edition) ? controller?.active?.currentTime : undefined) ?? edition.position_seconds,
    playAt,
    /** Goes on where the profile left off, or pauses what plays. */
    async toggle(edition: BookEdition) {
      if (isOpen(edition) && controller?.active) {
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
      if (reading.current) return;
      reading.current = true;
      try {
        const current = await readAgain(edition.content_id);
        if (current) resume(current);
        else toast.error(t("web.detail.books.link.refused.gone"));
      } catch {
        // Without an answer, the position that the page shows is the best one known.
        resume(edition);
      } finally {
        reading.current = false;
      }
    },
    readAgain,
  };
}

export type BookPlayer = ReturnType<typeof useBookPlayer>;
