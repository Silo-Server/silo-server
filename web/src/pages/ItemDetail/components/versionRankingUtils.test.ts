// @vitest-environment node

import { describe, expect, it } from "vitest";
import type { PlaybackVariant } from "@/api/types";
import { makeFileVersion as makeVersion } from "../itemDetail.test-support";
import {
  pickBestAttributes,
  selectChannelVersion,
  selectDefaultPlaybackVariantVersion,
  selectDefaultVersion,
} from "./versionRankingUtils";

it("shows DTS:X on a codec tie without promoting a different version or codec", () => {
  const plain = makeVersion({ codec_audio: "dts" });
  const spatial = makeVersion({
    file_id: 2,
    resolution: "2160p",
    codec_audio: "dts",
    audio_tracks: [{ codec: "dts" }, { codec: "dts", profile: "DTS-HD MA + DTS:X" }],
  });
  const versions = [plain, spatial];
  expect(pickBestAttributes(versions)?.audioLabel).toBe("DTS:X");
  expect(pickBestAttributes(versions, "1080p")?.audioLabel).toBe("DTS");
  expect(selectDefaultVersion(versions)).toBe(plain);
  const lossless = makeVersion({ codec_audio: "truehd" });
  expect(pickBestAttributes([spatial, lossless])?.audioLabel).toBe("TrueHD");
});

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
});

it("starts a channel on Auto's version of the scheduled cut, among those that fill its slot", () => {
  const sharp = makeVersion({ file_id: 1, resolution: "2160p", duration: 734 });
  const scheduled = makeVersion({ file_id: 2, resolution: "1080p", duration: 730 });
  const small = makeVersion({ file_id: 3, resolution: "720p", duration: 734 });
  const longer = makeVersion({ file_id: 4, resolution: "2160p", duration: 900 });
  const otherCut = makeVersion({
    file_id: 5,
    resolution: "2160p",
    duration: 730,
    edition_key: "extended",
  });
  const versions = [otherCut, longer, sharp, scheduled, small];

  expect(selectChannelVersion(2, versions, undefined, "auto")).toBe(1);
  expect(selectChannelVersion(2, versions, undefined, "720p")).toBe(3);
});
