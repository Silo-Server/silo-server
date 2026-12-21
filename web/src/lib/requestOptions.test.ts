import { canCancelOwnRequest } from "./mediaRequests";
import { expect, it } from "vitest";
import {
  canEditRequestOptions,
  requestOptionsToSend,
  canChooseRequestVersion,
} from "./requestOptions";

const first = {
  key: "slot-A",
  label: "Quality profile",
  destination: "Copy 1",
  default: "one",
  choices: [
    { value: "one", label: "Balanced" },
    { value: "two", label: "High quality" },
  ],
};
const second = { ...first, key: "slot-B", destination: "Copy 2", default: "" };
const offer = { offer: "revision", options: [first, second] };

it("requires a choice for each destination without borrowing the first value or another copy's profile", () => {
  expect(requestOptionsToSend(offer, { "slot-A": "two" })).toBeNull();
  expect(requestOptionsToSend(offer, { "slot-B": "two" })).toEqual({
    options: { "slot-A": "one", "slot-B": "two" },
    options_offer: "revision",
  });
});

it("never substitutes a new default when the server withdraws a selected option", () => {
  const recycled = {
    offer: "replacement",
    options: [{ ...first, choices: first.choices.slice(0, 1) }],
  };
  expect(requestOptionsToSend(recycled, { "slot-A": "two" })).toBeNull();
  expect(requestOptionsToSend(recycled, { "retired-slot": "one" })).toBeNull();
});

it("only lets the requesting profile edit a pending request before any orders exist", () => {
  const request = {
    status: "pending",
    outcome: "active",
    requested_by_user_id: 1,
    requested_by_profile_id: "a",
  } as const;
  expect(canCancelOwnRequest({ ...request, targets: [] }, "a")).toBe(true);
  expect(canCancelOwnRequest({ ...request, targets: [] }, "b")).toBe(false);
  expect(canEditRequestOptions(request, 1, "a")).toBe(true);
  expect(canEditRequestOptions(request, 1, "b")).toBe(false);
  expect(canEditRequestOptions(request, 2, "a")).toBe(false);
  expect(canEditRequestOptions({ ...request, status: "approved" }, 1, "a")).toBe(false);
  expect(canEditRequestOptions({ ...request, outcome: "cancelled" }, 1, "a")).toBe(false);
});

it("keeps a single provider result or 4K option reachable alongside the usual request", () => {
  const standard = {
    version: "standard" as const,
    offer: "first",
    options: [],
    requires_approval: false,
  };
  const uhd = { ...standard, version: "uhd" as const, offer: "second" };
  expect(canChooseRequestVersion(undefined)).toBe(false);
  expect(canChooseRequestVersion([standard])).toBe(false);
  expect(canChooseRequestVersion([uhd])).toBe(true);
  expect(canChooseRequestVersion([standard, uhd])).toBe(true);
  expect(
    canChooseRequestVersion([
      {
        id: "result-00000000000000000000000000000001",
        label: "French dub",
        offer: "dub",
        requires_approval: false,
        options: [],
      },
    ]),
  ).toBe(true);
});
