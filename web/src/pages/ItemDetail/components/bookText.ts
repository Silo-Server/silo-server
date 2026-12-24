import type { BookEdition } from "@/api/types";
import { numberText, t } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatHoursMinutes, formatListeningTimeLeft } from "@/lib/audiobooks/duration";
import { formatLanguage } from "@/lib/languageDisplay";
import { formatFileSize } from "@/lib/mediaFormat";
import { readerFileFormat } from "@/reader/FoliateBookReader";

import { formatPageCount, metadataLine } from "./versionFormatUtils";

type EditionFile = BookEdition["files"][number];

export function namesOf(people: ReadonlyArray<{ name: string }>): string {
  return joinList(people.map((person) => person.name.trim()).filter(Boolean));
}

/** What tells an edition from the others: who reads it, or who published it. */
export function editionName(edition: BookEdition): string {
  const audio = edition.format === "audiobook";
  return (
    (audio ? namesOf(edition.narrators) : edition.publisher) ||
    edition.title ||
    t(audio ? "web.search.typeAudiobook" : "web.search.typeEbook")
  );
}

/** "EPUB, MOBI": the formats of an ebook's files, each once. */
export function ebookFormats(edition: BookEdition): string {
  const formats = edition.files.map((file) => readerFileFormat(file).toUpperCase());
  return joinList([...new Set(formats.filter(Boolean))]);
}

/** "EPUB · 1.2 MB": a file of an ebook in the list to download from. */
export function ebookFileLine(file: Pick<EditionFile, "file_name" | "container" | "file_size">) {
  return metadataLine([readerFileFormat(file).toUpperCase(), formatFileSize(file.file_size)]);
}

/** The line under an edition's name: length, publisher and year, or file formats, pages and year. */
export function editionLine(edition: BookEdition, editions: readonly BookEdition[]): string {
  const { publisher, year } = edition;
  const languages = new Set(editions.map(({ language }) => language).filter(Boolean));
  const language =
    edition.language && languages.size > 1 ? formatLanguage(edition.language) : undefined;
  if (edition.format === "ebook") {
    return metadataLine([
      ebookFormats(edition),
      formatPageCount(edition.page_count),
      year ? numberText(year) : undefined,
      language,
    ]);
  }
  const released =
    publisher && year
      ? t("web.detail.books.publisherYear", { publisher, year })
      : publisher || (year ? numberText(year) : undefined);
  return metadataLine([
    edition.duration_seconds ? formatHoursMinutes(edition.duration_seconds) : undefined,
    released,
    language,
  ]);
}

/** A begun book never reads 0% or 100%. */
export function partWayPercent(ratio: number): number {
  return Math.min(99, Math.max(1, Math.round(ratio * 100)));
}

/** What is left of an audiobook, or how much of an ebook is read. */
export function editionProgressText(edition: BookEdition, ratio: number): string {
  const duration = edition.duration_seconds ?? 0;
  if (edition.format === "audiobook" && duration > 0) {
    return formatListeningTimeLeft(ratio * duration, duration) ?? "";
  }
  return t("web.home.continueWatching.percentRead", { percent: partWayPercent(ratio) });
}
