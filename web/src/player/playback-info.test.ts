// @vitest-environment node

import { expect, it } from "vitest";
import { formatOriginalAudioCodec } from "./playback-info";

it.each([
  ["", "DTS:X"],
  ["DTS-HD MA 7.1", "DTS:X"],
  ["DTS-HD Master Audio / 7.1", "DTS-HD Master Audio / 7.1 \u00B7 DTS:X"],
  ["DTS:X Master Audio / 7.1", "DTS:X Master Audio / 7.1"],
  ["German DTS-X 7.1", "German DTS-X 7.1"],
  ["DTS: X 7.1", "DTS: X 7.1"],
])("names DTS:X once for a confirmed track titled %j", (title, want) => {
  const track = { codec: "dts", profile: "DTS-HD MA + DTS:X", title };
  expect(formatOriginalAudioCodec(undefined, track)).toBe(want);
});
