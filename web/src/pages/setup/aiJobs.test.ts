import { expect, it } from "vitest";

import type { AIModel } from "@/hooks/queries/admin/aiProviders";

import { startingModel } from "./aiJobs";

const chat = (id: string): AIModel => ({ id, kind: "chat" });

it.each([
  ["the saved model", [chat("gpt-6-luna"), chat("mine")], "mine", "mine"],
  ["a usual one over a saved one it lacks", [chat("a"), chat("gpt-6-luna")], "gone", "gpt-6-luna"],
  [
    "a usual one behind a gateway",
    [chat("a/b"), chat("openai/gpt-6-luna")],
    "",
    "openai/gpt-6-luna",
  ],
  [
    "the first that fits",
    [{ id: "embed", kind: "embeddings" as const }, chat("llama")],
    "",
    "llama",
  ],
  ["none", [{ id: "embed", kind: "embeddings" as const }], "embed", ""],
])("starts with %s", (_, models, saved, expected) => {
  expect(startingModel(models, "chat", saved)).toBe(expected);
});
