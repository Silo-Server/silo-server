import type { FileVersion, PlaybackVariant } from "@/api/types";
import type { Translate } from "@/i18n";
import { playbackEditions } from "./versionRankingUtils";
import { sortByResolution } from "./VersionFlyout";

/** One edition the version picker offers, with its versions best first. */
export interface EditionOption {
  id: string;
  label: string;
  defaultVersion: FileVersion;
  versions: FileVersion[];
  allVersions: FileVersion[];
}

/** The editions the title page's version picker offers, labelled as it shows them. */
export function buildEditionOptions(
  t: Translate,
  playbackVariants: PlaybackVariant[] | undefined,
  versions: FileVersion[],
): EditionOption[] {
  const editions = playbackEditions(versions, playbackVariants);
  const hasNamedEditions = editions.some((edition) => edition.key);
  return editions.flatMap((edition) => {
    const sorted = sortByResolution(edition.versions);
    const defaultVersion = sorted[0];
    if (!defaultVersion) return [];
    return [
      {
        id: edition.key,
        label:
          edition.raw?.trim() ||
          (edition.key
            ? humanizeEditionKey(edition.key)
            : t(
                hasNamedEditions
                  ? "web.detail.versions.standardEdition"
                  : "web.detail.versions.editionFallback",
              )),
        defaultVersion,
        versions: sorted,
        allVersions: edition.allVersions,
      },
    ];
  });
}

function humanizeEditionKey(value: string): string {
  return value
    .split(/[_-]+/)
    .filter(Boolean)
    .map((part) => {
      if (part.toLowerCase() === "imax") {
        return "IMAX";
      }
      return `${part.charAt(0).toUpperCase()}${part.slice(1)}`;
    })
    .join(" ");
}
