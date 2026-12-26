import type { PlaybackVariant } from "@/api/types";

/**
 * A multipart movie (CD1/CD2) or split episode (part1/part2) is one item whose
 * parts each play on their own clock. The server saves and resumes it on the
 * whole item (`multipart_item_timeline_v1`), so the player only needs to know
 * which files are parts. Don't place a position by the listed part durations:
 * they merge libraries and leave out copies the viewer can't play, so they can
 * differ from the ones the server uses.
 */

/**
 * Whether variant is split into parts. A variant down to one part still counts
 * by its declared total.
 */
function isMultipartVariant(variant: PlaybackVariant): boolean {
  return (
    variant.parts.length > 1 ||
    variant.parts.some((part) =>
      part.versions.some((version) => (version.presentation_part_total ?? 0) > 1),
    )
  );
}

function variantOf(variants: PlaybackVariant[] | undefined, fileId: number | null | undefined) {
  if (fileId == null) return undefined;
  return variants?.find((variant) =>
    variant.parts.some((part) => part.versions.some((version) => version.file_id === fileId)),
  );
}

/**
 * Whether playing fileId may open a part. Without a listed file the player picks
 * one, so any multipart variant counts.
 */
export function mayPlayAPart(
  variants: PlaybackVariant[] | undefined,
  fileId: number | null | undefined,
): boolean {
  const variant = variantOf(variants, fileId);
  return variant ? isMultipartVariant(variant) : (variants ?? []).some(isMultipartVariant);
}
