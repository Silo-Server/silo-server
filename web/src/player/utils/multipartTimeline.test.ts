// @vitest-environment node

import { describe, expect, it } from "vitest";
import type { FileVersion, PlaybackVariant } from "@/api/types";
import { multipartItemPosition, multipartResume } from "./multipartTimeline";

const version = (fileId: number) => ({ file_id: fileId }) as FileVersion;

// CD1 (files 11 and 12, two versions) and CD2 (file 21), 120 s each.
const variants: PlaybackVariant[] = [
  {
    variant_id: "movie",
    part_count: 2,
    parts: [
      { part_index: 2, default_file_id: 21, total_duration: 120, versions: [version(21)] },
      {
        part_index: 1,
        default_file_id: 11,
        total_duration: 120,
        versions: [version(11), version(12)],
      },
    ],
  },
  {
    variant_id: "single",
    part_count: 1,
    parts: [{ part_index: 1, total_duration: 240, versions: [version(99)] }],
  },
];

describe("multipartItemPosition", () => {
  it("adds the earlier parts to a position in a later part", () => {
    expect(multipartItemPosition(variants, 21, 35)).toEqual({ position: 155, duration: 240 });
    expect(multipartItemPosition(variants, 12, 35)).toEqual({ position: 35, duration: 240 });
  });

  it("maps the end of a shorter version to the end of its part", () => {
    expect(multipartItemPosition(variants, 21, 60, 60)).toEqual({ position: 240, duration: 240 });
  });

  it("defers to the server when the visible parts disagree with saved duration", () => {
    expect(multipartItemPosition(variants, 21, 35, 120, 260)).toBeNull();
    expect(multipartResume(variants, 11, 175, { savedDuration: 260 })).toBeNull();
  });

  it("leaves a single-file version alone", () => {
    expect(multipartItemPosition(variants, 99, 35)).toBeNull();
  });
});

describe("multipartResume", () => {
  it("moves a resume forward to the part the position falls in", () => {
    expect(multipartResume(variants, 11, 155)).toEqual({ fileId: 21, position: 35 });
  });

  it("selects a copy that reaches the saved point unless the viewer pinned a file", () => {
    const copies = [
      {
        variant_id: "movie",
        part_count: 2,
        parts: [
          { part_index: 1, total_duration: 120, versions: [version(11)] },
          {
            part_index: 2,
            total_duration: 120,
            default_file_id: 21,
            versions: [
              { ...version(21), duration: 60 },
              { ...version(22), duration: 120 },
            ],
          },
        ],
      },
    ];
    expect(multipartResume(copies, 11, 210)).toEqual({ fileId: 22, position: 90 });
    expect(multipartResume(copies, 21, 210, { versionPicked: true })).toEqual({
      fileId: 21,
      position: 0,
    });
    expect(multipartResume(copies, 21, 210, { explicitFile: false })).toEqual({
      fileId: 22,
      position: 90,
    });
  });

  it("keeps the requested version of the part it falls in", () => {
    expect(multipartResume(variants, 12, 35)).toEqual({ fileId: 12, position: 35 });
  });

  it("starts the next part from its beginning after the previous one ended", () => {
    expect(multipartResume(variants, 21, 119.8)).toEqual({ fileId: 21, position: 0 });
  });

  it("does not map a single-file version or an unknown part duration", () => {
    expect(multipartResume(variants, 99, 155)).toBeNull();
    const unknown = variants.map((variant) => ({
      ...variant,
      parts: variant.parts.map((part) => ({ ...part, total_duration: undefined })),
    }));
    expect(multipartResume(unknown, 11, 155)).toBeNull();
    const gap = variants.map((variant) => ({
      ...variant,
      parts: variant.parts.map((part) =>
        part.part_index === 2 ? { ...part, part_index: 3 } : part,
      ),
    }));
    expect(multipartResume(gap, 11, 155)).toBeNull();
    const missingLast = variants.map((variant) => ({
      ...variant,
      parts: variant.parts.map((part) => ({
        ...part,
        versions: part.versions.map((v) => ({ ...v, presentation_part_total: 3 })),
      })),
    }));
    expect(multipartResume(missingLast, 11, 155)).toBeNull();
  });
});
