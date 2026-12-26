import type { BookEdition } from "@/api/types";
import MediaLocations from "@/components/MediaLocations";
import { useAppLanguage, useT } from "@/i18n";

import { fileLine, fileVersionsOf } from "./bookText";

/** The files of the selected edition, or why it cannot be opened. */
export default function EditionFiles({ edition }: { edition: BookEdition }) {
  const t = useT();
  // The lines come from plain helpers.
  useAppLanguage();
  const audio = edition.format === "audiobook";
  return (
    <MediaLocations
      title={t("web.detail.sections.files")}
      versions={fileVersionsOf(edition)}
      emptyMessage={
        edition.files.length === 0
          ? t(audio ? "web.detail.mediaInfo.noFiles" : "web.detail.ebook.noFiles")
          : undefined
      }
      summaryBuilder={fileLine}
    />
  );
}
