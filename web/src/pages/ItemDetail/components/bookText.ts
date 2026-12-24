import type { BookEdition, FileVersion } from "@/api/types";
import { numberText, t } from "@/i18n";
import { joinList } from "@/lib/appLocale";
import { formatHoursMinutes, formatListeningTimeLeft } from "@/lib/audiobooks/duration";
import { partWayPercent } from "@/lib/books";
import { formatLanguage } from "@/lib/languageDisplay";
import { formatFileSize } from "@/lib/mediaFormat";
import { readerFileFormat } from "@/reader/FoliateBookReader";

import { formatPageCount, metadataLine } from "./versionFormatUtils";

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

/** The files of an edition as the lists of files and of downloads take them. */
export function fileVersionsOf(edition: BookEdition): FileVersion[] {
  return edition.files.map((file) => ({
    file_id: Number(file.file_id),
    file_name: file.file_name,
    // Only a viewer who may see where it is gets the whole path.
    file_path: file.file_path || file.file_name,
    container: file.container,
    file_size: file.file_size,
    resolution: "",
    codec_video: "",
    codec_audio: "",
    hdr: false,
    duration: file.duration_seconds ?? 0,
    bitrate: 0,
  }));
}

/** "EPUB · 1.2 MB", or "MP4 · 210 MB · 10 hr 24 min": a file in a list of files. */
export function fileLine(
  file: Pick<FileVersion, "file_name" | "container" | "file_size" | "duration">,
) {
  return metadataLine([
    readerFileFormat(file).toUpperCase(),
    formatFileSize(file.file_size),
    file.duration ? formatHoursMinutes(file.duration) : undefined,
  ]);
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

/** What is left of an audiobook, or how much of an ebook is read. */
export function editionProgressText(edition: BookEdition, ratio: number): string {
  const duration = edition.duration_seconds ?? 0;
  if (edition.format === "audiobook" && duration > 0) {
    return formatListeningTimeLeft(ratio * duration, duration) ?? "";
  }
  return t("web.home.continueWatching.percentRead", { percent: partWayPercent(ratio) });
}
