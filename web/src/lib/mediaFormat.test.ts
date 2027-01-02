// @vitest-environment node

import { describe, expect, it } from "vitest";
import { audioTrackLabel, titleOnlyNamesAudioFormat } from "./mediaFormat";

it("identifies DTS:X from the matching stream profile, even when titles are stale", () => {
  const profile = "DTS-HD MA + DTS:X IMAX";
  expect(audioTrackLabel({ codec: "dts", profile })).toBe("DTS:X");
  expect(audioTrackLabel({ codec: "DTS", profile: " dts-hd hra + dts:x " })).toBe("DTS:X");
  expect(audioTrackLabel({ codec: "ac3", profile, title: "from DTS:X" })).toBe("AC3");
  expect(audioTrackLabel({ codec: "dts", profile: "DTS-HD MA", title: "DTS:X" })).toBe("DTS");
  expect(audioTrackLabel({ codec: "truehd", title: "Dolby Atmos" })).toBe("TrueHD Atmos");
});

// The scanner stores FFprobe's codec long name as the title of an audio track
// that has no title tag (#4568). Displays drop such a title and show the
// language; a real title, numbers alone included, stays.
describe("titleOnlyNamesAudioFormat", () => {
  it.each([
    ["ATSC A/52B (AC-3, E-AC-3)", true],
    ["PCM 32-bit floating point little-endian", true],
    ["DTS-HD MA 5.1", true],
    ["1", false],
    ["French (France)", false],
    ["", false],
  ])("%j -> %s", (title, want) => {
    expect(titleOnlyNamesAudioFormat(title)).toBe(want);
  });

  // Releases also write DTS:X as "DTS-X" and "DTSX".
  it.each(["DTS:X 7.1", "DTS-X 7.1", "DTSX MA 7.1", "DTS: X 7.1"])(
    "drops %j only beside a DTS:X label",
    (title) => {
      expect(titleOnlyNamesAudioFormat(title, "DTS:X")).toBe(true);
      expect(titleOnlyNamesAudioFormat(title, "DTS")).toBe(false);
    },
  );
});
