import { expect, it } from "vitest";
import { fulfillmentSummary, rejectionAttempt, targetFulfillment } from "./requestQueueModel";

it("keeps an unconfirmed submission out of the queued and available totals", () => {
  for (const dispatch of ["prepared", "uncertain", "sending", "rejected"]) {
    expect(targetFulfillment({ status: "queued", dispatch })).toBeUndefined();
  }
  expect(targetFulfillment({ status: "downloading", dispatch: "accepted" })).toBe("queued");
  expect(targetFulfillment({ status: "completed", dispatch: "accepted" })).toBe("queued");
  expect(targetFulfillment({ status: "completed", dispatch: "verified" })).toBe("available");
});

it("requires a fresh uncertain lookup before an administrator can confirm rejection", () => {
  const lookup = { dispatch: "uncertain", attempt: 1 };
  expect(rejectionAttempt("uncertain", undefined)).toBeUndefined();
  expect(rejectionAttempt("sending", lookup)).toBeUndefined();
  expect(rejectionAttempt("accepted", lookup)).toBeUndefined();
  expect(rejectionAttempt("uncertain", { dispatch: "accepted", attempt: 1 })).toBeUndefined();
  expect(rejectionAttempt("uncertain", lookup)).toBe(1);
});
it("waits for all required versions without counting an optional order as delivered", () => {
  const available = { status: "completed", dispatch: "verified" } as const;
  const accepted = { status: "queued", dispatch: "accepted" } as const;
  const request = {
    status: "queued",
    outcome: "active",
    state: "partially_available",
    targets: [available, accepted, accepted],
  } as const;
  expect(fulfillmentSummary(request)).toEqual({ status: "queued", available: 1, total: 3 });
  expect(
    fulfillmentSummary({
      ...request,
      status: "completed",
      targets: [available, { ...accepted, optional: true }],
    }),
  ).toEqual({ status: "available", available: 1, total: 2 });
  expect(
    fulfillmentSummary({
      ...request,
      state: "available",
      targets: [available, { ...accepted, dispatch: "uncertain" }],
    }).status,
  ).toBeUndefined();
});
it("waits for library evidence on legacy orders and never mislabels closed or unsent requests", () => {
  const target = { status: "completed", external_id: "42" } as const;
  const request = {
    status: "completed",
    outcome: "active",
    state: "processing",
    targets: [target],
  } as const;
  expect(fulfillmentSummary(request)).toEqual({ status: "queued", available: 0, total: 1 });
  expect(fulfillmentSummary({ ...request, state: "available" })).toEqual({
    status: "available",
    available: 1,
    total: 1,
  });
  expect(fulfillmentSummary({ ...request, outcome: "cancelled" }).status).toBeUndefined();
  expect(
    fulfillmentSummary({ ...request, status: "approved", targets: [] }).status,
  ).toBeUndefined();
});

it("ignores an old request-level external ID without a live, accepted target", () => {
  const prior = {
    status: "approved",
    outcome: "active",
    external_id: "stale",
    targets: [],
  } as const;
  expect(fulfillmentSummary(prior).status).toBeUndefined();
});
