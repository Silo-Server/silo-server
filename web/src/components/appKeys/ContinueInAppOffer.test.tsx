// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { CONTINUE_IN_APP_OFFER_KEY, offerContinueInApp } from "@/lib/continueInAppOffer";
import vectors from "@/lib/setupLink.vectors.json";
import { ContinueInAppOffer } from "./ContinueInAppOffer";

const state = vi.hoisted(() => ({
  handheld: true,
  setupCodes: true,
  createSessionAppCode: vi.fn(),
}));
vi.mock("@/lib/handheld", () => ({ isHandheldDevice: () => state.handheld }));
vi.mock("@/api/v2/appCodes", () => ({ createSessionAppCode: state.createSessionAppCode }));
vi.mock("@/hooks/queries/appKeys", () => ({
  useAppKeyCapability: () => ({ isPending: false, data: { setup_codes: state.setupCodes } }),
}));

const link = vectors.cases.find((c) => c.valid)!.link;

function setupCode(universalLink?: string) {
  return { code: "x", expires_in: 600, setup: { universal_link: universalLink } };
}

beforeEach(() => {
  state.handheld = true;
  state.setupCodes = true;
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

it("offers nothing on a computer", () => {
  state.handheld = false;
  offerContinueInApp();
  render(<ContinueInAppOffer />);
  expect(state.createSessionAppCode).not.toHaveBeenCalled();
  expect(screen.queryByRole("dialog")).toBeNull();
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
