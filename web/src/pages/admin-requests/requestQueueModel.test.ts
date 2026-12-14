import { expect, it } from "vitest";
import { formatTargetStatus, rejectionAttempt } from "./requestQueueModel";

it("keeps an uncertain order out of the ordinary queued state until acceptance", () => {
  expect(formatTargetStatus("queued", "uncertain")).not.toBe(formatTargetStatus("queued"));
  expect(formatTargetStatus("queued", "accepted")).toBe(formatTargetStatus("queued"));
});

it("distinguishes upstream completion from library verification", () => {
  expect(formatTargetStatus("completed", "accepted")).not.toBe(
    formatTargetStatus("completed", "verified"),
  );
});

it("requires a fresh uncertain lookup before an administrator can confirm rejection", () => {
  const lookup = { dispatch: "uncertain", attempt: 1 };
  expect(rejectionAttempt("uncertain", undefined)).toBeUndefined();
  expect(rejectionAttempt("sending", lookup)).toBeUndefined();
  expect(rejectionAttempt("accepted", lookup)).toBeUndefined();
  expect(rejectionAttempt("uncertain", { dispatch: "accepted", attempt: 1 })).toBeUndefined();
  expect(rejectionAttempt("uncertain", lookup)).toBe(1);
});
