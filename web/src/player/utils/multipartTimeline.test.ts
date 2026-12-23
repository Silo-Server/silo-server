import { describe, expect, it } from "vitest";
import type { FileVersion, PlaybackVariant } from "@/api/types";
import { mayPlayAPart, multipartItemPosition } from "./multipartTimeline";

function variant(...parts: { files: number[]; duration: number; total?: number }[]) {
  return {
    variant_id: String(parts[0]?.files[0]),
    parts: parts.map((part, i) => ({
      part_index: i + 1,
      total_duration: part.duration,
      versions: part.files.map(
        (file_id) => ({ file_id, presentation_part_total: part.total }) as FileVersion,
      ),
    })),
  } as PlaybackVariant;
}

const movie = variant(
  { files: [11, 12], duration: 120, total: 2 },
  { files: [21], duration: 100, total: 2 },
);
const single = variant({ files: [31], duration: 220 });

describe("mayPlayAPart", () => {
  it.each([
    ["a part", [movie, single], 21, true],
    ["a single file", [movie, single], 31, false],
    ["a file the item no longer lists", [movie, single], 99, true],
    ["no file", [single], undefined, false],
    ["a variant down to one part", [variant({ files: [21], duration: 100, total: 2 })], 21, true],
  ] as const)("%s", (_name, variants, fileId, expected) => {
    expect(mayPlayAPart([...variants], fileId)).toBe(expected);
  });
});

describe("multipartItemPosition", () => {
  it("adds the earlier parts", () => {
    expect(multipartItemPosition([single, movie], 21, 35)).toEqual({
      position: 155,
      duration: 220,
    });
    expect(multipartItemPosition([movie], 12, 130)).toEqual({ position: 120, duration: 220 });
  });

  it("gives nothing when a part is missing", () => {
    const missing = variant({ files: [11], duration: 120, total: 2 });
    expect(multipartItemPosition([missing], 11, 35)).toBeNull();
  });
});
