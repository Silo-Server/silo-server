import { expect, it } from "vitest";
import {
  parseRequestQueueView,
  requestQueueActions,
  fulfillmentSummary,
  rejectionAttempt,
  targetFulfillment,
  targetErrorDetail,
} from "./requestQueueModel";

it("only offers withdrawal for a queued plan when the server confirms no send has begun", () => {
  const queued = { status: "queued", outcome: "active" } as const;
  expect(requestQueueActions(queued)).toEqual([]);
  expect(requestQueueActions({ ...queued, can_withdraw_prepared: true })).toEqual(["cancel"]);
});

it("offers only retry while an optional copy is downloading and a required copy failed", () => {
  const request = { status: "downloading", outcome: "active", can_retry_required: true } as const;
  expect(requestQueueActions(request)).toEqual(["retry"]);
});

it("keeps an unconfirmed submission out of the queued and available totals", () => {
  for (const dispatch of ["prepared", "uncertain", "sending", "rejected"]) {
    expect(targetFulfillment({ status: "queued", dispatch })).toBeUndefined();
  }
  expect(targetFulfillment({ status: "downloading", dispatch: "accepted" })).toBe("queued");
  expect(targetFulfillment({ status: "completed", dispatch: "accepted" })).toBe("queued");
  expect(targetFulfillment({ status: "completed", dispatch: "verified" })).toBe("available");
});

it("keeps actionable server errors alongside an uncertain order's recovery guidance", () => {
  const dispatch = "uncertain";
  for (const last_error of [
    "Awaiting provider confirmation",
    "No acknowledgement. Check the original provider before confirming rejection.",
  ]) {
    expect(targetErrorDetail({ dispatch, last_error })).toBeUndefined();
    expect(targetErrorDetail({ last_error })).toBe(last_error);
  }
  const last_error = "The original server is disabled.";
  expect(targetErrorDetail({ dispatch, last_error })).toBe(last_error);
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
  // Season scans can finish while the provider still reports queued.
  expect(
    fulfillmentSummary({
      ...request,
      state: "available",
      status: "queued",
      targets: [{ ...target, status: "queued" }],
    }),
  ).toEqual({ status: "available", available: 1, total: 1 });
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

it("requires a matching scan for each legacy copy, even when the title already exists", () => {
  const request = { status: "completed", outcome: "active", state: "available" } as const;
  const hd = { status: "completed", external_id: "42", library_verified: true } as const;
  const uhd = { status: "completed", external_id: "48", library_verified: false } as const;
  expect(fulfillmentSummary({ ...request, targets: [hd, uhd] })).toEqual({
    status: "queued",
    available: 1,
    total: 2,
  });
  expect(
    fulfillmentSummary({
      ...request,
      targets: [hd, { ...uhd, status: "queued", library_verified: true }],
    }),
  ).toEqual({ status: "available", available: 2, total: 2 });
  const old = { status: "completed", external_id: "42" } as const;
  expect(fulfillmentSummary({ ...request, targets: [old, { ...old, external_id: "48" }] })).toEqual(
    { status: "queued", available: 0, total: 2 },
  );
});

it("falls back to the unfiltered queue for fulfillment links on older servers", () => {
  expect(parseRequestQueueView("queued", false)).toBe("all");
  expect(parseRequestQueueView("available", false)).toBe("all");
  expect(parseRequestQueueView("needs_approval", false)).toBe("needs_approval");
  expect(parseRequestQueueView("queued", true)).toBe("queued");
});

it("counts only copies still tracked after an admin closes a legacy order", () => {
  const request = { status: "completed", outcome: "active", state: "available" } as const;
  const hd = { status: "completed", external_id: "42", library_verified: true } as const;
  const closed = { status: "failed", external_id: "48", closed: true } as const;
  expect(fulfillmentSummary({ ...request, targets: [hd, closed] })).toEqual({
    status: "available",
    available: 1,
    total: 1,
  });
  // A title-level library hit cannot verify the remaining copy.
  expect(
    fulfillmentSummary({ ...request, targets: [{ ...hd, library_verified: false }, closed] })
      .status,
  ).toBe("queued");
});
