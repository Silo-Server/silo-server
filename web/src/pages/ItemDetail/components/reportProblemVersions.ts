import type { FileVersion } from "@/api/types";
import type { ReportProblemVersion } from "@/components/issues/ReportProblemDialog";
import { t } from "@/i18n";
import { buildQualitySummary } from "./VersionFlyout";

/**
 * The versions a report can name, labelled with the edition and quality the
 * version picker shows. Called while rendering, so the labels follow the
 * interface language.
 */
export function reportProblemVersions(
  versions: readonly FileVersion[] | undefined,
): ReportProblemVersion[] {
  return (versions ?? []).map((version) => {
    const quality = buildQualitySummary(version);
    const edition = version.edition_raw?.trim();
    let label =
      edition && quality
        ? t("web.issues.version.editionQuality", { edition, quality })
        : edition || quality || t("web.detail.versions.fileIdFallback", { id: version.file_id });
    const part = version.presentation_part_index;
    if ((version.presentation_part_total ?? 0) > 1 && part != null) {
      label = t("web.issues.version.part", { label, part });
    }
    return { fileId: String(version.file_id), label };
  });
}
