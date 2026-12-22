// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { SessionAppCode } from "@/api/v2/appCodes";
import vectors from "@/lib/setupLink.vectors.json";
import { OPEN_AFTER_RENEW_KEY } from "@/lib/setupLinkOpen";
import { MIN_LINK_LIFE_MS, SetupLinkCode } from "./SetupLinkCode";

const state = vi.hoisted(() => ({ handheld: false, copy: vi.fn(), open: vi.fn() }));
vi.mock("@/lib/handheld", () => ({ isHandheldDevice: () => state.handheld }));
vi.mock("@/lib/clipboard", () => ({ copyTextToClipboard: state.copy }));
vi.mock("@/lib/setupLinkOpen", async (original) => ({
  ...(await original<typeof import("@/lib/setupLinkOpen")>()),
  openSetupLink: state.open,
}));
vi.mock("react-qr-code", async () =>
  (await import("@/components/appKeys/codeLinkGuard.test-support")).qrCodeMock(),
);

const vector = vectors.cases.find((c) => c.valid)!;
const link = vector.link;
const appCode = {
  code: vector.code!,
  expires_in: 600,
  server_address: vector.address!,
  link_allowed: false,
} as unknown as SessionAppCode;

beforeEach(() => {
  state.handheld = false;
  state.copy.mockReset().mockResolvedValue(undefined);
  state.open.mockReset();
  sessionStorage.clear();
});
afterEach(cleanup);

function continueLink() {
  return screen.getByRole("link", { name: "Continue in the Silo App" });
}

it("on a computer, puts the link in the QR code with Copy link and Continue", async () => {
  const { container } = render(
    <SetupLinkCode
      appCode={appCode}
      link={link}
      expiresAt={Date.now() + 600_000}
      renewing={false}
    />,
  );
  const qr = screen.getByRole("img", { name: "Setup link QR code" });
  expect(qr.getAttribute("data-qr-value")).toBe(link);
  expect(screen.getByText("Already on your phone or tablet?")).toBeTruthy();
  expect(continueLink().getAttribute("href")).toBe(link);

  fireEvent.click(screen.getByRole("button", { name: "Copy link" }));
  expect(await screen.findByText("Link copied.")).toBeTruthy();
  expect(state.copy).toHaveBeenCalledWith(link);
  // The code can still be typed by hand.
  expect(container.querySelector("details")).not.toBeNull();
});

it("on a phone or tablet, shows one Continue button and no QR code", () => {
  state.handheld = true;
  render(
    <SetupLinkCode
      appCode={appCode}
      link={link}
      expiresAt={Date.now() + 600_000}
      renewing={false}
    />,
  );
  expect(screen.queryByRole("img", { name: "Setup link QR code" })).toBeNull();
  expect(screen.queryByRole("button", { name: "Copy link" })).toBeNull();
  expect(continueLink().getAttribute("href")).toBe(link);
});

it("opens a link with life left by itself, without a new code", () => {
  state.handheld = true;
  const onRenew = vi.fn();
  render(
    <SetupLinkCode
      appCode={appCode}
      link={link}
      expiresAt={Date.now() + MIN_LINK_LIFE_MS + 60_000}
      onRenew={onRenew}
      renewing={false}
    />,
  );
  // fireEvent returns false when the default (following the link) was prevented.
  expect(fireEvent.click(continueLink())).toBe(true);
  expect(onRenew).not.toHaveBeenCalled();
});

it("replaces a code about to expire, then opens the new link", () => {
  state.handheld = true;
  const onRenew = vi.fn();
  const view = render(
    <SetupLinkCode
      appCode={appCode}
      link={link}
      expiresAt={Date.now() + MIN_LINK_LIFE_MS - 1_000}
      onRenew={onRenew}
      renewing={false}
    />,
  );
  expect(fireEvent.click(continueLink())).toBe(false);
  expect(onRenew).toHaveBeenCalledTimes(1);
  expect(sessionStorage.getItem(OPEN_AFTER_RENEW_KEY)).toBe("1");
  expect(state.open).not.toHaveBeenCalled();

  const fresh = vectors.cases.filter((c) => c.valid)[1]!.link;
  view.rerender(
    <SetupLinkCode
      appCode={appCode}
      link={fresh}
      expiresAt={Date.now() + 600_000}
      renewing={false}
    />,
  );
  expect(state.open).toHaveBeenCalledWith(fresh);
  expect(sessionStorage.getItem(OPEN_AFTER_RENEW_KEY)).toBeNull();
});
