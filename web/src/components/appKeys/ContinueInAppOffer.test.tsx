// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  CONTINUE_IN_APP_OFFER_KEY,
  continueInAppOffered,
  offerContinueInApp,
} from "@/lib/continueInAppOffer";
import vectors from "@/lib/setupLink.vectors.json";
import ContinueInAppOffer from "./ContinueInAppOffer";

const USER = 7;
const state = vi.hoisted(() => ({
  handheld: true,
  setupCodes: true,
  role: "user",
  createSessionAppCode: vi.fn(),
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 7, role: state.role } }) }));
vi.mock("@/lib/handheld", () => ({ isHandheldDevice: () => state.handheld }));
vi.mock("@/api/v2/appCodes", () => ({ createSessionAppCode: state.createSessionAppCode }));
vi.mock("@/hooks/queries/appKeys", () => ({
  useAppKeyCapability: () => ({ isPending: false, data: { setup_codes: state.setupCodes } }),
}));

const link = vectors.cases.find((c) => c.valid)!.link;
const fresh = link.replace(/[^.]+$/, "Q".repeat(42) + "A");

function setupCode(universalLink?: string, expiresIn = 600) {
  return { code: "x", expires_in: expiresIn, setup: { universal_link: universalLink } };
}

function continueLink() {
  return screen.getByRole("link", { name: "Continue in the Silo App" });
}

beforeEach(() => {
  state.handheld = true;
  state.setupCodes = true;
  state.role = "user";
  state.createSessionAppCode.mockReset().mockResolvedValue(setupCode(link));
  sessionStorage.clear();
});
afterEach(cleanup);

it("offers the setup link on a phone after sign-up, and Stay ends the offer", async () => {
  offerContinueInApp(USER);
  render(<ContinueInAppOffer />);
  const open = await screen.findByRole("link", { name: "Continue in the Silo App" });
  expect(open.getAttribute("href")).toBe(link);
  expect(state.createSessionAppCode).toHaveBeenCalledWith(expect.anything(), "setup");

  fireEvent.click(screen.getByRole("button", { name: "Stay in the browser" }));
  await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
  expect(sessionStorage.getItem(CONTINUE_IN_APP_OFFER_KEY)).toBeNull();
});

it("leaves no offer waiting on a computer", () => {
  state.handheld = false;
  offerContinueInApp(USER);
  expect(continueInAppOffered(USER)).toBe(false);
});

it.each([
  ["the server gives no setup link (links off)", true, undefined],
  ["setup codes are off", false, link],
])("offers nothing when %s", async (_, setupCodes, universalLink) => {
  state.setupCodes = setupCodes;
  state.createSessionAppCode.mockResolvedValue(setupCode(universalLink));
  offerContinueInApp(USER);
  render(<ContinueInAppOffer />);
  await waitFor(() => expect(sessionStorage.getItem(CONTINUE_IN_APP_OFFER_KEY)).toBeNull());
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("offers nothing to an administrator, and makes no code", async () => {
  state.role = "admin";
  offerContinueInApp(USER);
  render(<ContinueInAppOffer />);
  await waitFor(() => expect(sessionStorage.getItem(CONTINUE_IN_APP_OFFER_KEY)).toBeNull());
  expect(state.createSessionAppCode).not.toHaveBeenCalled();
});

// Only a tapped link opens the app: a tap on a code about to expire gets a
// fresh one, says so while it does and then asks for the next tap, and the
// offer stays for it.
it("replaces a code about to expire, says so, and keeps the offer for the next tap", async () => {
  let answer!: (value: unknown) => void;
  state.createSessionAppCode
    .mockResolvedValueOnce(setupCode(link, 60))
    .mockReturnValueOnce(new Promise((resolve) => (answer = resolve)));
  offerContinueInApp(USER);
  render(<ContinueInAppOffer />);
  await screen.findByRole("link", { name: "Continue in the Silo App" });
  expect(fireEvent.click(continueLink())).toBe(false);
  expect(screen.getByRole("status").textContent).toBe("Getting a new code…");

  await act(async () => answer(setupCode(fresh)));
  expect(continueLink().getAttribute("href")).toBe(fresh);
  expect(screen.getByRole("status").textContent).toBe("Tap again to open Silo");
  expect(continueInAppOffered(USER)).toBe(true);
  expect(fireEvent.click(continueLink())).toBe(true);
  expect(sessionStorage.getItem(CONTINUE_IN_APP_OFFER_KEY)).toBeNull();
});

// An offer left before its code arrived (Home unmounted it) must not end the
// offer a newer Home shows when its late answer is a failure.
it("ignores a late failure from an earlier offer", async () => {
  let fail!: (reason: unknown) => void;
  state.createSessionAppCode
    .mockReturnValueOnce(new Promise((_, reject) => (fail = reject)))
    .mockResolvedValueOnce(setupCode(link));
  offerContinueInApp(USER);
  const first = render(<ContinueInAppOffer />);
  first.unmount();
  render(<ContinueInAppOffer />);
  await screen.findByRole("link", { name: "Continue in the Silo App" });
  await act(async () => fail(new Error("network")));
  expect(continueInAppOffered(USER)).toBe(true);
  expect(screen.getByRole("dialog")).toBeTruthy();
});
