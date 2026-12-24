import { describe, expect, it } from "vitest";

import { runBatch } from "./batch";

describe("runBatch", () => {
  it("finishes every item when some fail, and names the failures in the order given", async () => {
    const result = await runBatch(
      ["Alpha", "Beta", "Gamma", "Delta"],
      async (item) => {
        // Beta fails after Delta, so the order comes from the input, not the answers.
        await new Promise((resolve) => setTimeout(resolve, item === "Beta" ? 5 : 0));
        if (item === "Beta" || item === "Delta") throw new Error(`${item} broke`);
      },
      (item, error) => `${item}: ${(error as Error).message}`,
    );
    expect(result).toEqual({
      done: 2,
      failures: ["Beta: Beta broke", "Delta: Delta broke"],
    });
  });
});
