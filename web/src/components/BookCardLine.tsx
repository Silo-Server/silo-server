import { BookOpen, Headphones } from "lucide-react";

import type { BookCardSummary } from "@/api/types";
import { useT, type Translate } from "@/i18n";
import { partWayPercent } from "@/lib/books";
import { formatCardRuntime } from "@/lib/cardRuntime";
import { formatPageCount } from "@/pages/ItemDetail/components/versionFormatUtils";

/** The line under a book's title and author. */
export const BOOK_CARD_META_CLASS =
  "text-foreground/80 mt-1.5 flex min-w-0 items-center gap-1.5 text-[0.71875rem] font-medium hover:underline";

/**
 * What is left of the edition used last, or how much of it is read, once it is begun; else its
 * length or pages. Null when the server knows neither.
 */
export function bookCardStatus(t: Translate, book: BookCardSummary): string | null {
  const ratio = book.progress_ratio ?? 0;
  if (book.format === "audiobook") {
    const minutes = (book.duration_seconds ?? 0) / 60;
    if (ratio === 0 || minutes === 0) return formatCardRuntime(t, Math.round(minutes));
    const left = formatCardRuntime(t, Math.max(1, Math.round(minutes * (1 - ratio))));
    return t("web.audiobooks.duration.left", { duration: left });
  }
  return ratio > 0
    ? t("web.home.continueWatching.percentRead", { percent: partWayPercent(ratio) })
    : formatPageCount(book.page_count) || null;
}

/** "Audiobook and ebook": the formats that a book has. */
export function bookFormatsText(t: Translate, formats: BookCardSummary["formats"]): string {
  if (formats.length > 1) return t("web.item.card.bothFormats");
  return t(formats[0] === "audiobook" ? "web.search.typeAudiobook" : "web.search.typeEbook");
}

/** Which formats a book has. */
export function BookFormatIcons({ formats }: { formats: BookCardSummary["formats"] }) {
  const t = useT();
  return (
    <span
      role="img"
      aria-label={bookFormatsText(t, formats)}
      className="flex shrink-0 gap-1.5 pe-0.5"
    >
      {formats.includes("audiobook") ? <Headphones className="size-3.5" /> : null}
      {formats.includes("ebook") ? <BookOpen className="size-3.5" /> : null}
    </span>
  );
}
