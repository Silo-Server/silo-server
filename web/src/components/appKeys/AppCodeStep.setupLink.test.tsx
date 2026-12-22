// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { SessionAppCode } from "@/api/v2/appCodes";
import vectors from "@/lib/setupLink.vectors.json";
import { SessionCodeStep } from "./AppCodeStep";
import { MIN_LINK_LIFE_MS } from "./SetupLinkCode";

const state = vi.hoisted(() => ({ handheld: true }));
vi.mock("@/lib/handheld", () => ({ isHandheldDevice: () => state.handheld }));
vi.mock("react-qr-code", async () =>
  (await import("@/components/appKeys/codeLinkGuard.test-support")).qrCodeMock(),
);

const first = vectors.cases.find((c) => c.valid)!;
// The renewed code: same server, a different code.
const renewedCode = "Q".repeat(42) + "A";
const second = {
  ...first,
  code: renewedCode,
  link: first.link.replace(/[^.]+$/, renewedCode),
};

function setupCode(c: { code?: string; address?: string; link: string }, expiresIn: number) {
  return {
    code: c.code,
    expires_in: expiresIn,
    server_address: c.address,
    link_allowed: true,
    setup: { universal_link: c.link },
  } as unknown as SessionAppCode;
}

beforeEach(() => {
  state.handheld = true;
});
afterEach(cleanup);

it("heads the panel for this phone, not for scanning, when it shows the button", () => {
  render(<SessionCodeStep appCode={setupCode(first, 600)} setup />);
  expect(screen.getByRole("heading", { name: "Sign in on this phone or tablet" })).toBeTruthy();
  expect(screen.queryByRole("heading", { name: "Scan this with your phone or tablet" })).toBeNull();
});

it("keeps the scan heading on a computer", () => {
  state.handheld = false;
  render(<SessionCodeStep appCode={setupCode(first, 600)} setup />);
  expect(screen.getByRole("heading", { name: "Scan this with your phone or tablet" })).toBeTruthy();
});

// The renewed code brings its own deadline: the link panel must see it, or
// every tap on the new link asks for yet another code.
it("lets the renewed code's link open on the next tap", () => {
  const onRenew = vi.fn();
  const short = (MIN_LINK_LIFE_MS - 30_000) / 1000;
  const view = render(
    <SessionCodeStep appCode={setupCode(first, short)} setup onRenew={onRenew} />,
  );
  fireEvent.click(screen.getByRole("link", { name: "Continue in the Silo App" }));
  expect(onRenew).toHaveBeenCalledTimes(1);

  // The caller that issues codes says this one replaced a tapped one.
  view.rerender(
    <SessionCodeStep appCode={setupCode(second, 600)} setup onRenew={onRenew} renewedByTap />,
  );
  const next = screen.getByRole("link", { name: "Continue in the Silo App" });
  expect(next.getAttribute("href")).toBe(second.link);
  // fireEvent returns false when the default (following the link) was prevented.
  expect(fireEvent.click(next)).toBe(true);
  expect(onRenew).toHaveBeenCalledTimes(1);
  // The new code says the next tap opens Silo, for a screen reader too.
  expect(screen.getByText("Tap again to open Silo").getAttribute("role")).toBe("status");
});

// A link too long for the QR code the page can draw (a very long server
// address) shows the address and the code to type on a computer instead; a
// phone or tablet, which draws no QR code, keeps its button.
it("falls back to the address and code on a computer when the link is too long to draw", () => {
  const address = "https://media.example.com/" + "a".repeat(250);
  const encoded = btoa(address).replace(/\+/g, "-").replace(/\//g, "_").replace(/=+$/, "");
  const longLink = `https://connect.siloserver.org/setup#v1.${encoded}.${first.code}`;
  const code = setupCode({ code: first.code, address, link: longLink }, 600);

  state.handheld = false;
  const computer = render(<SessionCodeStep appCode={code} setup />);
  expect(screen.queryByRole("img", { name: "Setup link QR code" })).toBeNull();
  expect(screen.queryByRole("link", { name: "Continue in the Silo App" })).toBeNull();
  expect(screen.getByText("Server address")).toBeTruthy();
  computer.unmount();

  state.handheld = true;
  render(<SessionCodeStep appCode={code} setup />);
  expect(screen.getByRole("link", { name: "Continue in the Silo App" }).getAttribute("href")).toBe(
    longLink,
  );
});
