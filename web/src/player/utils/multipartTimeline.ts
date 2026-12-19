import type { FileVersion, PlaybackVariant } from "@/api/types";

/**
 * A multipart presentation (a movie's CD1/CD2, an episode's part1/part2) saves
 * one position for the whole item: the earlier parts' durations plus the
 * position inside the part playing. The web player asks the server for that
 * with `multipart_item_timeline_v1` and maps it back to a part here, using the
 * same part durations the server sums (`parts[].total_duration`).
 */

interface PartSpan {
  versions: FileVersion[];
  defaultFileId?: number;
  start: number;
  duration: number;
}

/**
 * Whether variant is a multipart presentation. It counts by its declared part
 * total too, so a variant down to one part is still a multipart item, just an
 * incomplete one.
 */
export function isMultipartVariant(variant: PlaybackVariant): boolean {
  return (
    variant.parts.length > 1 ||
    variant.parts.some((part) =>
      part.versions.some((version) => (version.presentation_part_total ?? 0) > 1),
    )
  );
}

/** The multipart variant holding fileId, or undefined when fileId is not a part. */
function multipartVariant(
  variants: PlaybackVariant[] | undefined,
  fileId: number | null | undefined,
) {
  if (fileId == null) return undefined;
  return (variants ?? []).find(
    (candidate) =>
      isMultipartVariant(candidate) &&
      candidate.parts.some((part) => part.versions.some((version) => version.file_id === fileId)),
  );
}

/** Whether fileId is a part of a multipart variant. */
export function isMultipartPart(
  variants: PlaybackVariant[] | undefined,
  fileId: number | null | undefined,
): boolean {
  return multipartVariant(variants, fileId) !== undefined;
}

/**
 * The parts of the multipart variant holding fileId, or null when it is not a
 * part or its timeline is incomplete.
 */
function partSpans(variants: PlaybackVariant[] | undefined, fileId: number | null | undefined) {
  const variant = multipartVariant(variants, fileId);
  if (!variant) return null;
  const parts = [...variant.parts].sort((a, b) => a.part_index - b.part_index);
  // A missing part, in the middle or at the end, leaves a timeline the server
  // does not save across either.
  const declaredTotal = Math.max(
    0,
    ...parts.flatMap((part) =>
      part.versions.map((version) => version.presentation_part_total ?? 0),
    ),
  );
  if (
    parts.some((part, i) => part.part_index !== i + 1) ||
    (declaredTotal > 0 && parts.length !== declaredTotal)
  ) {
    return null;
  }
  const spans: PartSpan[] = [];
  let start = 0;
  for (const part of parts) {
    // Without every part's duration the server saves nothing for the item,
    // so there is no whole-item position to map.
    if (!part.total_duration || part.total_duration <= 0) return null;
    spans.push({
      versions: part.versions,
      defaultFileId: part.default_file_id ?? part.versions[0]?.file_id,
      start,
      duration: part.total_duration,
    });
    start += part.total_duration;
  }
  return { spans, total: start };
}

/**
 * Places localPosition, a position inside the part fileId, on its item's
 * whole timeline. Null when fileId is not a part of a multipart variant.
 */
export function multipartItemPosition(
  variants: PlaybackVariant[] | undefined,
  fileId: number | null | undefined,
  localPosition: number,
  fileDuration?: number,
  savedDuration?: number,
): { position: number; duration: number } | null {
  const timeline = partSpans(variants, fileId);
  if (!timeline || (savedDuration && savedDuration !== timeline.total)) return null;
  const span = timeline.spans.find((candidate) =>
    candidate.versions.some((v) => v.file_id === fileId),
  );
  if (!span) return null;
  const atEnd = fileDuration != null && fileDuration > 0 && localPosition >= fileDuration;
  return {
    position:
      span.start + (atEnd ? span.duration : Math.min(Math.max(localPosition, 0), span.duration)),
    duration: timeline.total,
  };
}

/**
 * Where a saved whole-item position resumes when playback asks for fileId:
 * the part the position falls in and the position inside it. A position in a
 * later part moves playback forward to that part. Only an explicit file
 * selection can advance past a saved position. A remembered file identifies
 * the presentation, even when the viewer restarts or seeks back elsewhere.
 */
export function multipartResume(
  variants: PlaybackVariant[] | undefined,
  fileId: number | null | undefined,
  itemPosition: number,
  {
    explicitFile = true,
    savedDuration,
    versionPicked,
  }: { explicitFile?: boolean; savedDuration?: number; versionPicked?: boolean } = {},
): { fileId: number; position: number } | null {
  const timeline = partSpans(variants, fileId);
  if (!timeline || (explicitFile && itemPosition <= 0)) return null;
  // The viewer may see a different set of versions from the one the
  // server timed. Let the server map the saved point in that case.
  if (itemPosition > 0 && savedDuration && savedDuration !== timeline.total) return null;
  const requested = timeline.spans.findIndex((span) =>
    span.versions.some((v) => v.file_id === fileId),
  );
  let target = timeline.spans.findIndex((span) => itemPosition < span.start + span.duration);
  if (target === -1) target = timeline.spans.length - 1;
  if (explicitFile && target < requested) return { fileId: fileId as number, position: 0 };
  const span = timeline.spans[target];
  if (!span) return null;
  const targetFileId = target === requested ? (fileId as number) : span.defaultFileId;
  if (targetFileId == null) return null;
  const position = Math.min(itemPosition - span.start, span.duration);
  // A remembered file can be shorter than the copy that actually played.
  const preferred = span.versions.find((v) => v.file_id === targetFileId);
  if (preferred && position > 0 && preferred.duration <= position) {
    if (versionPicked && target === requested) return { fileId: targetFileId, position: 0 };
    const longer = span.versions.find((v) => v.duration > position);
    if (longer) return { fileId: longer.file_id, position };
    return null;
  }
  return { fileId: targetFileId, position };
}
