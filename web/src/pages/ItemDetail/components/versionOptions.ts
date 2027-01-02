import type { FileVersion, PlaybackVariant } from "@/api/types";
import type { Translate } from "@/i18n";
import { editionName } from "@/lib/editionName";
import { playbackEditions, selectDefaultVersion } from "./versionRankingUtils";

/** One edition the version picker offers, with its versions in server order. */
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
    const defaultVersion = selectDefaultVersion(edition.versions) ?? edition.versions[0];
    if (!defaultVersion) return [];
    return [
      {
        id: edition.key,
        label:
          editionName(edition.raw, edition.key) ||
          t(
            hasNamedEditions
              ? "web.detail.versions.standardEdition"
              : "web.detail.versions.editionFallback",
          ),
        defaultVersion,
        versions: edition.versions,
        allVersions: edition.allVersions,
      },
    ];
  });
}
