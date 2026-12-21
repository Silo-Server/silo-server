// @vitest-environment node
import { expect, it } from "vitest";
import { openSoftwareHEVC, type SoftwareHEVCConfig } from "./softwareHEVC";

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

it("drains reordered HEVC pictures with their timestamps, sample precision and range", async () => {
  const decoder = await openSoftwareHEVC(config);
  try {
    const pictures = packets.flatMap((packet, i) =>
      decoder.decode(packet, [0, 120000, 80000, 40000][i]!, 40000),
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

it("rejects a malformed packet or a stream whose dimensions disagree with the plan", async () => {
  const decoder = await openSoftwareHEVC(config);
  try {
    expect(() => decoder.decode(packets[0]!.subarray(0, 12), 0, 40000)).toThrow();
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
      decoder.decode(Buffer.from("AAAAEigBrwa4ZDWIZ/8TCbwsabbHwA==", "base64"), 0, 40000);
      decoder.flush();
    }).toThrow();
  } finally {
    decoder.close();
  }
});
