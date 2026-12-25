import { describe, expect, it } from "vitest";
import type { FileVersion, PlaybackVariant } from "@/api/types";
import { mayPlayAPart } from "./multipartTimeline";

function variant(...parts: { files: number[]; total?: number }[]) {
  return {
    variant_id: String(parts[0]?.files[0]),
    parts: parts.map((part, i) => ({
      part_index: i + 1,
      versions: part.files.map(
        (file_id) => ({ file_id, presentation_part_total: part.total }) as FileVersion,
      ),
    })),
  } as PlaybackVariant;
}

const movie = variant({ files: [11, 12], total: 2 }, { files: [21], total: 2 });
const single = variant({ files: [31] });

describe("mayPlayAPart", () => {
  it.each([
    ["a part", [movie, single], 21, true],
    ["a single file", [movie, single], 31, false],
    ["a file the item no longer lists", [movie, single], 99, true],
    ["no file", [single], undefined, false],
    ["a variant down to one part", [variant({ files: [21], total: 2 })], 21, true],
  ] as const)("%s", (_name, variants, fileId, expected) => {
    expect(mayPlayAPart([...variants], fileId)).toBe(expected);
  });
});
