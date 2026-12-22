// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import {
  CONTINUE_IN_APP_OFFER_KEY,
  continueInAppOffered,
  offerContinueInApp,
} from "@/lib/continueInAppOffer";
import vectors from "@/lib/setupLink.vectors.json";
import ContinueInAppOffer from "./ContinueInAppOffer";

const state = vi.hoisted(() => ({
  handheld: true,
  setupCodes: true,
  role: "user",
  createSessionAppCode: vi.fn(),
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { role: state.role } }) }));
vi.mock("@/lib/handheld", () => ({ isHandheldDevice: () => state.handheld }));
vi.mock("@/api/v2/appCodes", () => ({ createSessionAppCode: state.createSessionAppCode }));
vi.mock("@/hooks/queries/appKeys", () => ({
  useAppKeyCapability: () => ({ isPending: false, data: { setup_codes: state.setupCodes } }),
}));

const link = vectors.cases.find((c) => c.valid)!.link;

function setupCode(universalLink?: string, expiresIn = 600) {
  return { code: "x", expires_in: expiresIn, setup: { universal_link: universalLink } };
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
  offerContinueInApp();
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
  offerContinueInApp();
  expect(continueInAppOffered()).toBe(false);
});

it.each([
  ["the server gives no setup link (administrator, links off)", true, undefined],
  ["setup codes are off", false, link],
])("offers nothing when %s", async (_, setupCodes, universalLink) => {
  state.setupCodes = setupCodes;
  state.createSessionAppCode.mockResolvedValue(setupCode(universalLink));
  offerContinueInApp();
  render(<ContinueInAppOffer />);
  await waitFor(() => expect(sessionStorage.getItem(CONTINUE_IN_APP_OFFER_KEY)).toBeNull());
  expect(screen.queryByRole("dialog")).toBeNull();
});

it("offers nothing to an administrator, and makes no code", async () => {
  state.role = "admin";
  offerContinueInApp();
  render(<ContinueInAppOffer />);
  await waitFor(() => expect(sessionStorage.getItem(CONTINUE_IN_APP_OFFER_KEY)).toBeNull());
  expect(state.createSessionAppCode).not.toHaveBeenCalled();
});

// Only a tapped link opens the app: a tap on a code about to expire gets a
// fresh one, and the offer stays for the next tap.
it("replaces a code about to expire and keeps the offer for the next tap", async () => {
  const fresh = link.replace(/[^.]+$/, "Q".repeat(42) + "A");
  state.createSessionAppCode
    .mockResolvedValueOnce(setupCode(link, 60))
    .mockResolvedValueOnce(setupCode(fresh));
  offerContinueInApp();
  render(<ContinueInAppOffer />);
  const stale = await screen.findByRole("link", { name: "Continue in the Silo App" });
  expect(fireEvent.click(stale)).toBe(false);
  await waitFor(() =>
    expect(
      screen.getByRole("link", { name: "Continue in the Silo App" }).getAttribute("href"),
    ).toBe(fresh),
  );
  expect(sessionStorage.getItem(CONTINUE_IN_APP_OFFER_KEY)).toBe("1");
  expect(fireEvent.click(screen.getByRole("link", { name: "Continue in the Silo App" }))).toBe(
    true,
  );
  expect(sessionStorage.getItem(CONTINUE_IN_APP_OFFER_KEY)).toBeNull();
});
