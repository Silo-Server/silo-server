// @vitest-environment jsdom
import { act, renderHook } from "@testing-library/react";
import { beforeEach, expect, it, vi } from "vitest";
import {
  continueInAppOffered,
  endContinueInAppOffer,
  offerContinueInApp,
  useContinueInAppOffer,
} from "./continueInAppOffer";

const server = vi.hoisted(() => ({ origin: "https://media.example.com" }));
vi.mock("@/lib/handheld", () => ({ isHandheldDevice: () => true }));
vi.mock("@/api/client", () => ({
  captureSessionIdentity: () => ({ authContextVersion: 0, serverOrigin: server.origin }),
}));

beforeEach(() => {
  sessionStorage.clear();
  server.origin = "https://media.example.com";
});

// The offer is the account's that signed up, on this server: a later sign-in
// in the same tab, by anyone else or on another server, isn't offered it.
it("waits only for the account that signed up, on its server", () => {
  offerContinueInApp(7);
  expect(continueInAppOffered(7)).toBe(true);
  expect(continueInAppOffered(8)).toBe(false);
  expect(continueInAppOffered(undefined)).toBe(false);
  server.origin = "https://other.example";
  expect(continueInAppOffered(7)).toBe(false);
});

// Home drops an offer stored for anyone else, and the tour and the dialog
// follow the offer as it starts and ends.
it("tells Home a stored offer for someone else is stale, and follows changes", () => {
  const someoneElse = renderHook(() => useContinueInAppOffer(8));
  const theAccount = renderHook(() => useContinueInAppOffer(7));
  expect(theAccount.result.current).toEqual({ offered: false, stale: false });
  act(() => offerContinueInApp(7));
  expect(theAccount.result.current).toEqual({ offered: true, stale: false });
  expect(someoneElse.result.current).toEqual({ offered: false, stale: true });
  act(() => endContinueInAppOffer());
  expect(theAccount.result.current).toEqual({ offered: false, stale: false });
  expect(someoneElse.result.current).toEqual({ offered: false, stale: false });
});
