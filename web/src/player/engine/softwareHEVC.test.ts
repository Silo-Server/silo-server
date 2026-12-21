// @vitest-environment node
import { afterEach, expect, it, vi } from "vitest";
import {
  HEVCDecodeBudget,
  openSoftwareHEVC,
  terminateHEVCThreads,
  type SoftwareHEVCConfig,
} from "./softwareHEVC";

// Four synthetic 64x64 full-range Main10 pictures from libx265. The two B
// pictures arrive out of order, and the final pictures need an explicit drain.
const config: SoftwareHEVCConfig = {
  description: Buffer.from(
    "AQIgAAAAkAAAAAAAHvAA/P36+gAADwOgAAEAGEABDAH//wIgAAADAJAAAAMAAAMAHpWQCaEAAQAtQgEBAiAAAAMAkAAAAwAAAwAeoCCBBNllZJJMrwFuEiASCAAAAwAIAAADAMhAogABAAZEAcFxoRI=",
    "base64",
  ),
  width: 64,
  height: 64,
  transfer: "pq",
};
const packets = [
  "AAAAGSgBrwa4Y+8Z/3ozP//4Uq8h+OmUF58FPn8=",
  "AAAADQIB0BlfikmAoGDNcJ8=",
  "AAAAEgIB4ESX4YMUcgLj90xCeadiFg==",
  "AAAACwAB4CT/+iwX4PPU",
].map((value) => Buffer.from(value, "base64"));

afterEach(() => vi.unstubAllGlobals());

it("closes a pool that finishes loading after a threaded start timed out", async () => {
  const terminateAllThreads = vi.fn();
  let finish!: () => void;
  const pending = new Promise<void>((resolve) => (finish = resolve));
  vi.doMock("./wasm/silo-hevc-decoder-mt.mjs", () => ({
    default: async () => {
      await pending;
      return { PThread: { terminateAllThreads } };
    },
  }));
  vi.stubGlobal("crossOriginIsolated", true);
  vi.useFakeTimers();
  try {
    const started = expect(openSoftwareHEVC({ ...config, threaded: true })).rejects.toThrow();
    await vi.advanceTimersByTimeAsync(9_000);
    await started;
    terminateHEVCThreads();
    finish();
    await vi.dynamicImportSettled();
    expect(terminateAllThreads).toHaveBeenCalledOnce();
  } finally {
    vi.useRealTimers();
    vi.unstubAllGlobals();
    vi.doUnmock("./wasm/silo-hevc-decoder-mt.mjs");
  }
});

it("fails a threaded start if the worker lacks cross-origin isolation", async () => {
  await expect(openSoftwareHEVC({ ...config, threaded: true })).rejects.toThrow();
});

it.each([
  ["single-threaded", "./wasm/silo-hevc-decoder.mjs", false],
  ["threaded", "./wasm/silo-hevc-decoder-mt.mjs", true],
])("loads the %s decoder again after a failed start", async (_name, path, threaded) => {
  const load = vi.fn().mockRejectedValue(new Error("offline"));
  vi.stubGlobal("crossOriginIsolated", true);
  vi.resetModules();
  vi.doMock(path, () => ({ default: load }));
  try {
    const { openSoftwareHEVC: open } = await import("./softwareHEVC");
    await expect(open({ ...config, threaded })).rejects.toThrow("offline");
    await expect(open({ ...config, threaded })).rejects.toThrow("offline");
    expect(load).toHaveBeenCalledTimes(2);
  } finally {
    vi.doUnmock(path);
  }
});

it("measures decoding against the playback speed", () => {
  // 25 fps pictures that take 25 ms each: enough for 1.5x, not for 2x.
  const decode = (budget: HEVCDecodeBudget) => {
    for (let i = 0; i < 60; i++) budget.record(25, i / 25);
  };
  const budget = new HEVCDecodeBudget();
  budget.playbackRate = 1.5;
  expect(() => decode(budget)).not.toThrow();
  const fast = new HEVCDecodeBudget();
  fast.playbackRate = 2;
  expect(() => decode(fast)).toThrow(/budget/);
});

it("drains reordered HEVC pictures with their timestamps, sample precision and range", async () => {
  const decoder = await openSoftwareHEVC(config);
  try {
    const pictures = packets.flatMap((packet, i) =>
      Array.from(decoder.decode(packet, [0, 120000, 80000, 40000][i]!, 40000)),
    );
    pictures.push(...decoder.flush());
    expect(pictures).toHaveLength(4);
    for (const [i, picture] of pictures.entries()) {
      if (picture.kind !== "planes") throw new Error("Expected raw HDR planes");
      const { buffer, offsets, timestamp, duration, fullRange, bitDepth } = picture.planes;
      expect([timestamp, duration, fullRange, bitDepth]).toEqual([i * 0.04, 0.04, true, 10]);
      const view = new DataView(buffer);
      expect(offsets.map((offset) => view.getUint16(offset, true))).toEqual([
        321 + 100 * i,
        443,
        671,
      ]);
    }
  } finally {
    decoder.close();
  }
});

it("copies the first visible sample after a two-pixel HEVC left crop", async () => {
  // Lossless 64x64 Main10 from libx265 with hevc_metadata=crop_left=2.
  // The cropped columns have luma 64 and the visible picture has luma 321.
  const description = Buffer.from(
    "AQIgAAAAkAAAAAAA//AA/P36+gAADwOgAAEAGEABDAH//wIgAAADAJAAAAMAAAMA/5WYCaEAAQAqQgEBAiAAAAMAkAAAAwAAAwD/oCCBBrtllZpJMrwFoCAAAAMAIAAAAwMhogABAAZEAcFxqRI=",
    "base64",
  );
  const packet = Buffer.from(
    "AAAAdygBrwW4EBLAGd///aGaz0LJGXmNIU8FhITSFPEe8R1LZ8R7xHvEe8R7xH7xX//yJ2v//6G9QfKh9M2zbNs20KwrCsKwrCsKudP/2PdAD/xr/jP+K/w3737373737777777777777775ztnaiqqWw+j+0Q9YIAmA",
    "base64",
  );
  const decoder = await openSoftwareHEVC({ ...config, description, width: 62 });
  try {
    const [picture] = [...decoder.decode(packet, 0, 40000), ...decoder.flush()];
    if (picture?.kind !== "planes") throw new Error("Expected raw HDR planes");
    const { buffer, offsets, width } = picture.planes;
    expect(width).toBe(62);
    expect(new DataView(buffer).getUint16(offsets[0], true)).toBe(321);
  } finally {
    decoder.close();
  }
});

it("hands an untagged ten-bit SDR picture to a browser with eight-bit frames as BT.709", async () => {
  // One red 1280x720 Main10 picture from libx265, with no colour description.
  const description = Buffer.from(
    "AQIgAAAAkAAAAAAAXfAA/P36+gAADwOgAAEAGEABDAH//wIgAAADAJAAAAMAAAMAXZWYCaEAAQArQgEBAiAAAAMAkAAAAwAAAwBdoAKAgC0TZZWaSTK8BaAgAAADACAAAAMDIaIAAQAHRAHBcrRiQA==",
    "base64",
  );
  const packet = Buffer.from(
    "AAABGigBrx0YaVdZVVRRNNJK98+A//HMH8peFzOVrr6zWG148ECGSYwAAAMAAAMAAAMAAAMAAT2oF5YDTE4agAAAAwAAAwAAAwAAAwAACfiTC5NAAAADAAADAAADAAADAAADAABIwIcAAAMAAAMAAAMAAAMAAAMAAAMAAaMAAAMAAAMAAAMAAAMAAAMAAAMAALWAAAADAAADAAADAAADAAADAAADAAvYAAADAAADAAADAAADAAADAAADAFHAAAADAAADAAADAAADAAADAAADATkAAAMAAAMAAAMAAAMAAAMAAAMCygAAAwAAAwAAAwAAAwAAAwAABHQAAAMAAAMAAAMAAAMAAAMAAAdsAAADAAADAAADAAADAAADAAAnoA==",
    "base64",
  );
  vi.stubGlobal(
    "VideoFrame",
    class {
      constructor(
        readonly data: ArrayBuffer,
        readonly init: VideoFrameBufferInit,
      ) {
        // Firefox 162 has no ten-bit VideoFrame.
        if (init.format !== "I420") throw new DOMException("unsupported", "NotSupportedError");
      }
    },
  );
  const decoder = await openSoftwareHEVC({
    ...config,
    description,
    width: 1280,
    height: 720,
    transfer: "sdr",
    colorSpace: {},
  });
  try {
    const [picture] = [...decoder.decode(packet, 0, 40000), ...decoder.flush()];
    if (picture?.kind !== "frame") throw new Error("Expected an SDR frame");
    const { data, init } = picture.frame as unknown as {
      data: ArrayBuffer;
      init: VideoFrameBufferInit;
    };
    const luma = 1280 * 720;
    const samples = new Uint8Array(data);
    expect([samples[0], samples[luma], samples[luma * 1.25]]).toEqual([81, 90, 240]);
    expect(init).toMatchObject({
      format: "I420",
      colorSpace: { primaries: "bt709", transfer: "bt709", matrix: "bt709", fullRange: false },
    });
  } finally {
    decoder.close();
  }
});

it("rejects a malformed packet or a stream whose dimensions disagree with the plan", async () => {
  const decoder = await openSoftwareHEVC(config);
  try {
    expect(() => Array.from(decoder.decode(packets[0]!.subarray(0, 12), 0, 40000))).toThrow();
  } finally {
    decoder.close();
  }
  await expect(openSoftwareHEVC({ ...config, width: 32 })).rejects.toThrow();
});

it("keeps 8-bit pictures out of the HDR presenter's 16-bit plane uploads", async () => {
  // A single 8-bit black frame whose container incorrectly claims Main10.
  const description = Buffer.from(
    "AQFgAAAAkAAAAAAAHvAA/P34+AAADwOgAAEAGEABDAH//wFgAAADAJAAAAMAAAMAHpKAkKEAAQApQgEBAWAAAAMAkAAAAwAAAwAeoCCBBZZKkkyvAWgIAAADAAgAAAMAyECiAAEABkQBwXGhEg==",
    "base64",
  );
  description[1] = 2;
  description[17] = description[18] = 0xfa;
  const decoder = await openSoftwareHEVC({ ...config, description });
  try {
    expect(() => {
      Array.from(
        decoder.decode(Buffer.from("AAAAEigBrwa4ZDWIZ/8TCbwsabbHwA==", "base64"), 0, 40000),
      );
      Array.from(decoder.flush());
    }).toThrow();
  } finally {
    decoder.close();
  }
});
