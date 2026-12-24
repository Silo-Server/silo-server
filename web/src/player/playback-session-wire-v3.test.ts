import { describe, expect, it } from "vitest";
import { boundFailureV3 } from "./playback-session-wire-v3";

describe("boundFailureV3", () => {
  it("counts UTF-8 bytes and never splits a character", () => {
    const message = boundFailureV3({ classification: "x", message: "é".repeat(300) }).message!;
    expect(new TextEncoder().encode(message).length).toBeLessThanOrEqual(512);
    expect(message).toBe("é".repeat(256));
    const emoji = boundFailureV3({ classification: "x", message: "a" + "😀".repeat(200) }).message!;
    expect(new TextEncoder().encode(emoji).length).toBeLessThanOrEqual(512);
    expect(emoji.endsWith("\ud83d")).toBe(false);
  });
});
