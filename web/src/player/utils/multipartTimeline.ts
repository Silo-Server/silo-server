import type { PlaybackVariant } from "@/api/types";

/**
 * A multipart movie (CD1/CD2) or split episode (part1/part2) is one item whose
 * parts each play on their own clock. The server saves and resumes it on the
 * whole item (`multipart_item_timeline_v1`), so the player only needs to know
 * which files are parts, and where a part sits for the progress bar it shows
 * before the item is read again.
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

/**
 * Where localPosition, a position inside the part fileId, falls on the whole
 * item. Null when a part is missing or its duration is unknown. A part counts as
 * long as its longest copy in any library, so with copies of different lengths
 * this can differ from what the server saves. It only moves the progress bar.
 */
export function multipartItemPosition(
  variants: PlaybackVariant[] | undefined,
  fileId: number | null | undefined,
  localPosition: number,
): { position: number; duration: number } | null {
  const parts = [...(variantOf(variants, fileId)?.parts ?? [])].sort(
    (a, b) => a.part_index - b.part_index,
  );
  const total = Math.max(
    parts.length,
    ...parts.flatMap((part) => part.versions.map((v) => v.presentation_part_total ?? 0)),
  );
  if (parts.length !== total) return null;
  let position = 0;
  let duration = 0;
  for (const part of parts) {
    if (!part.total_duration) return null;
    if (part.versions.some((version) => version.file_id === fileId)) {
      position = duration + Math.min(Math.max(localPosition, 0), part.total_duration);
    }
    duration += part.total_duration;
  }
  return { position, duration };
}
