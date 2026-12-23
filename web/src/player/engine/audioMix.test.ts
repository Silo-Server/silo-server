import { describe, expect, it } from "vitest";
import {
  continuousAudioStart,
  LinearResampler,
  mixMatrix,
  mixToInterleaved,
  SPEAKER,
  unpackPCM,
  type PreviousAudioFrame,
} from "./audioMix";

const S = SPEAKER;

describe("mixMatrix", () => {
  it("downmixes 5.1 to stereo with Lo/Ro coefficients and no LFE", () => {
    const matrix = mixMatrix([S.FL, S.FR, S.FC, S.LFE, S.SL, S.SR], 2);
    const c = Math.SQRT1_2;
    expect(Array.from(matrix.slice(0, 6))).toEqual([1, 0, Math.fround(c), 0, Math.fround(c), 0]);
    expect(Array.from(matrix.slice(6))).toEqual([0, 1, Math.fround(c), 0, 0, Math.fround(c)]);
  });
});

describe("mixToInterleaved", () => {
  it("applies the matrix and interleaves", () => {
    const out = mixToInterleaved(
      [new Float32Array([1, 0]), new Float32Array([0, 1])],
      new Float32Array([1, 0, 0, 1]),
      2,
    );
    expect(Array.from(out)).toEqual([1, 0, 0, 1]);
  });
});

describe("unpackPCM", () => {
  it("unpacks little-endian 24-bit and big-endian 16-bit samples", () => {
    const s24 = unpackPCM(new Uint8Array([0x00, 0x00, 0x40, 0x00, 0x00, 0xc0]), "pcm-s24", 2);
    expect(s24.map((plane) => plane[0])).toEqual([0.5, -0.5]);
    const s16be = unpackPCM(new Uint8Array([0x40, 0x00]), "pcm-s16be", 1);
    expect(s16be[0]![0]).toBe(0.5);
  });
});

describe("LinearResampler", () => {
  it("interpolates a ramp continuously over a chunk boundary", () => {
    const resampler = new LinearResampler(2, 4, 1);
    const first = resampler.process([new Float32Array([0, 2])])[0]!;
    const second = resampler.process([new Float32Array([4, 6])])[0]!;
    expect(Array.from([...first, ...second])).toEqual([0, 1, 2, 3, 4, 5, 6]);
  });
});

describe("continuousAudioStart", () => {
  const FRAME = 512 / 48_000;

  function place(stamps: number[]): number[] {
    let previous: PreviousAudioFrame | null = null;
    return stamps.map((stamped) => {
      const start = continuousAudioStart(stamped, previous);
      previous = { stamped, end: start + FRAME };
      return start;
    });
  }

  it("lays frames that share a laced block's timestamp end to end", () => {
    // A cluster's last block: every frame stamped 2.848 s, then the next
    // cluster's first block at its rounded millisecond.
    const starts = place([...Array<number>(8).fill(2.848), 2.933]);
    starts.forEach((start, i) => expect(start).toBeCloseTo(2.848 + i * FRAME, 9));
  });

  it("keeps a stamp after a real gap or a backward jump", () => {
    expect(place([5, 5.1])).toEqual([5, 5.1]);
    expect(place([5, 4.9])).toEqual([5, 4.9]);
    expect(place([5, 1])).toEqual([5, 1]);
  });
});
