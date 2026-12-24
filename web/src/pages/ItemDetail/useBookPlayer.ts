import type { BookDetail, BookEdition, ItemDetail } from "@/api/types";
import { playerFilesOf } from "@/lib/books";
import { useAudiobookPlaybackController } from "@/pages/audiobooks/player/audiobookPlaybackContext";
import { coldResumePosition } from "@/pages/audiobooks/player/smartRewind";
import { getAudiobookSmartRewind } from "@/pages/audiobooks/player/useAudiobookPrefs";

import { namesOf } from "./components/bookText";

/** Plays the audiobooks of a book, and says where each one is. */
export function useBookPlayer(item: ItemDetail, book: BookDetail) {
  const controller = useAudiobookPlaybackController();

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
        controller.toggleActivePlayback();
        return;
      }
      const saved = edition.position_seconds;
      playAt(edition, saved ? coldResumePosition(saved, getAudiobookSmartRewind()) : 0);
    },
  };
}

export type BookPlayer = ReturnType<typeof useBookPlayer>;
