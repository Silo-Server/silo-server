// @vitest-environment node

import { describe, expect, it } from "vitest";
import type { PlaybackVariant } from "@/api/types";
import { makeFileVersion as makeVersion } from "../itemDetail.test-support";
import {
  playbackEditions,
  selectDefaultPlaybackVariantVersion,
  selectDefaultVersion,
} from "./versionRankingUtils";
import { buildEditionOptions } from "./versionOptions";

function variant(
  editionKey: string,
  editionRaw: string,
  versions: ReturnType<typeof makeVersion>[],
): PlaybackVariant {
  return {
    variant_id: editionKey ? `${editionKey}||` : "default",
    edition_key: editionKey || undefined,
    edition_raw: editionRaw || undefined,
    part_count: 1,
    default_file_id: versions[0]?.file_id,
    parts: [
      {
        part_index: 1,
        default_file_id: versions[0]?.file_id,
        versions,
      },
    ],
  };
}

describe("selectDefaultPlaybackVariantVersion follows server authority", () => {
  it("opens playback_variants[0] even when another variant has higher resolution", () => {
    const standard = makeVersion({ file_id: 2, resolution: "1080p" });
    const extended = makeVersion({
      file_id: 1,
      resolution: "2160p",
      hdr: true,
      edition_key: "extended",
      edition_raw: "EXTENDED CUT",
    });
    const variants = [variant("", "", [standard]), variant("extended", "EXTENDED CUT", [extended])];
    expect(selectDefaultPlaybackVariantVersion([extended, standard], variants)).toBe(standard);
  });

  it("preserves server version order within an edition and applies only the local quality cap", () => {
    const preferredLocal = makeVersion({ file_id: 10, resolution: "1080p", file_size: 1_000 });
    const largerRemote = makeVersion({
      file_id: 11,
      resolution: "2160p",
      hdr: true,
      file_size: 9_000,
    });
    const low = makeVersion({ file_id: 12, resolution: "720p", file_size: 500 });

    // Without a cap, server order wins even if a later item has higher resolution.
    expect(selectDefaultVersion([preferredLocal, largerRemote, low], "auto")).toBe(preferredLocal);
    // With a 1080p cap, the first fitting file in server order wins.
    expect(selectDefaultVersion([largerRemote, preferredLocal, low], "1080p")).toBe(preferredLocal);
    // When nothing fits the cap, the closest resolution above the cap wins in server order.
    expect(selectDefaultVersion([largerRemote, preferredLocal], "720p")).toBe(preferredLocal);
  });

  it("preserves server playback_variants order in playbackEditions", () => {
    const directors = makeVersion({ file_id: 1, resolution: "1080p", edition_key: "directors" });
    const standard = makeVersion({ file_id: 2, resolution: "1080p" });
    const variants = [
      variant("directors", "Director's Cut", [directors]),
      variant("", "", [standard]),
    ];
    expect(playbackEditions([standard, directors], variants).map((e) => e.key)).toEqual([
      "directors",
      "",
    ]);
  });

  it("preserves server versions order when multiple presentations merge into one edition", () => {
    const uhdPart1 = makeVersion({
      file_id: 101,
      resolution: "2160p",
      edition_key: "theatrical",
      edition_raw: "Theatrical",
    });
    const sdPart1 = makeVersion({
      file_id: 103,
      resolution: "720p",
      edition_key: "theatrical",
      edition_raw: "Theatrical",
    });
    const hdSingle = makeVersion({
      file_id: 102,
      resolution: "1080p",
      edition_key: "theatrical",
      edition_raw: "Theatrical",
    });

    const variants: PlaybackVariant[] = [
      {
        variant_id: "theatrical|multipart|disc",
        edition_key: "theatrical",
        edition_raw: "Theatrical",
        presentation_kind: "multipart",
        part_count: 2,
        default_file_id: uhdPart1.file_id,
        parts: [
          {
            part_index: 1,
            default_file_id: uhdPart1.file_id,
            versions: [uhdPart1, sdPart1],
          },
        ],
      },
      variant("theatrical", "Theatrical", [hdSingle]),
    ];

    const editions = playbackEditions([uhdPart1, hdSingle, sdPart1], variants);
    expect(editions).toHaveLength(1);
    expect(editions[0]?.versions.map((v) => v.file_id)).toEqual([101, 102, 103]);
    expect(selectDefaultVersion(editions[0]?.versions ?? [], "1080p")?.file_id).toBe(102);
  });

  it("matches playback default in edition options when an unmeasured file precedes a measured one", () => {
    const unknown = makeVersion({ file_id: 201, resolution: "", edition_key: "theatrical" });
    const measured = makeVersion({ file_id: 202, resolution: "1080p", edition_key: "theatrical" });
    const options = buildEditionOptions(
      ((key: string) => key) as never,
      [variant("theatrical", "Theatrical", [unknown, measured])],
      [unknown, measured],
    );
    expect(options).toHaveLength(1);
    expect(options[0]?.defaultVersion.file_id).toBe(202);
  });
});
