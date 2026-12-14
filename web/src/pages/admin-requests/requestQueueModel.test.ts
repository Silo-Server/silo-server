import { expect, it } from "vitest";
import { formatTargetStatus } from "./requestQueueModel";

it("keeps an uncertain order out of the ordinary queued state until acceptance", () => {
  expect(formatTargetStatus("queued", "uncertain")).not.toBe(formatTargetStatus("queued"));
  expect(formatTargetStatus("queued", "accepted")).toBe(formatTargetStatus("queued"));
});

it("distinguishes upstream completion from library verification", () => {
  expect(formatTargetStatus("completed", "accepted")).not.toBe(
    formatTargetStatus("completed", "verified"),
  );
});
