import type { AudiobookChapter, AudiobookFile } from "@/lib/audiobooks/types";
import type { PlayerChapter } from "@/player/types";
import { t } from "@/i18n";

export interface ChapterListEntry {
  chapter: AudiobookChapter;
  absoluteStart: number;
  fileId: number;
  label: string;
}

/**
 * Flattens the per-file chapter lists of a multi-file audiobook into a single
 * list with absolute start offsets across the whole book.
 */
export function buildChapterList(files: AudiobookFile[]): ChapterListEntry[] {
  const result: ChapterListEntry[] = [];
  let offset = 0;
  for (const file of files) {
    for (const chapter of file.chapters ?? []) {
      result.push({
        chapter,
        absoluteStart: offset + chapter.start_seconds,
        fileId: file.id,
        label:
          chapter.title || t("web.audiobooks.chapter.fallbackTitle", { number: chapter.index + 1 }),
      });
    }
    offset += file.duration_seconds ?? 0;
  }
  return result;
}

/** Returns the chapter containing the given absolute position, 1-indexed. */
export function findChapterAt(
  chapters: ChapterListEntry[],
  seconds: number,
): { label: string; index: number } | null {
  for (let i = chapters.length - 1; i >= 0; i--) {
    const chapter = chapters[i];
    if (chapter && seconds >= chapter.absoluteStart) {
      return { label: chapter.label, index: i + 1 };
    }
  }
  return chapters[0] ? { label: chapters[0].label, index: 1 } : null;
}

/** Total duration of a multi-file audiobook in seconds. */
export function totalAudiobookDuration(files: AudiobookFile[]): number {
  return files.reduce((acc, file) => acc + (file.duration_seconds ?? 0), 0);
}

/**
 * Flattens per-file chapters into the player's chapter shape with absolute
 * start/end offsets and a contiguous 0-based index across the whole book.
 *
 * A chapter ends no later than the next one starts, or than its file does: a
 * file's precise length can run past the whole seconds the book is laid out
 * on, which would overlap the next file's first chapter. A chapter without an
 * end runs to that same limit, so a marker at the very end of a file has no
 * length.
 */
export function buildPlayerChapters(files: AudiobookFile[]): PlayerChapter[] {
  const out: PlayerChapter[] = [];
  let offset = 0;
  let nextIndex = 0;
  for (const file of files) {
    const fileChapters = file.chapters ?? [];
    const fileEnd = file.duration_seconds > 0 ? file.duration_seconds : Infinity;
    for (const chapter of fileChapters) {
      const start = Math.min(chapter.start_seconds, fileEnd);
      const next = fileChapters.find((other) => other.start_seconds > chapter.start_seconds);
      const ownEnd = chapter.end_seconds > chapter.start_seconds ? chapter.end_seconds : Infinity;
      const end = Math.min(ownEnd, next?.start_seconds ?? Infinity, fileEnd);
      out.push({
        index: nextIndex++,
        title:
          chapter.title || t("web.audiobooks.chapter.fallbackTitle", { number: chapter.index + 1 }),
        start_seconds: offset + start,
        // Nothing says how long the last chapter of a file of unknown length is.
        end_seconds: offset + (Number.isFinite(end) ? end : start + 1),
        source: chapter.source || "embedded",
      });
    }
    offset += file.duration_seconds ?? 0;
  }
  return out;
}

/**
 * How far before a chapter's end the sleep timer pauses, in book seconds, so
 * the next chapter's first syllable is never heard.
 */
export const CHAPTER_SLEEP_LEAD_SECONDS = 0.15;

/**
 * Where an end-of-chapter sleep timer set at `seconds` pauses: the end of the
 * chapter playing there, or of the next one from a gap between chapters or
 * from the point where the timer paused the last. Null after the last chapter.
 */
export function chapterSleepEnd(chapters: PlayerChapter[], seconds: number): number | null {
  const chapter = chapters.find(
    ({ end_seconds }) => end_seconds > seconds + CHAPTER_SLEEP_LEAD_SECONDS,
  );
  return chapter?.end_seconds ?? null;
}

/** Absolute start of the chapter after `current`, or null at the last chapter. */
export function nextChapterStart(
  chapters: PlayerChapter[],
  current: PlayerChapter | null,
): number | null {
  if (!current) return null;
  return chapters[current.index + 1]?.start_seconds ?? null;
}

/**
 * Target for a "previous chapter" press, following the universal player
 * convention: more than `restartThresholdSeconds` into the current chapter
 * restarts it; otherwise jump to the previous chapter's start.
 */
export function prevChapterStart(
  chapters: PlayerChapter[],
  current: PlayerChapter | null,
  currentTime: number,
  restartThresholdSeconds = 3,
): number | null {
  if (!current) return null;
  if (currentTime - current.start_seconds > restartThresholdSeconds) {
    return current.start_seconds;
  }
  return (chapters[current.index - 1] ?? current).start_seconds;
}
