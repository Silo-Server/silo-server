// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryRouter, RouterProvider } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken } from "@/api/client";
import { expectNoLinkCarrying } from "@/components/appKeys/codeLinkGuard.test-support";
import { bodiesSentTo, json, openLink } from "./authPage.test-support";
import SignInLink from "./SignInLink";
import policyFixture from "../../../contracts/api/v2/fixtures/get_password_policy_ok.json";
import available from "../../../contracts/api/v2/fixtures/get_app_key_capability_ok.json";
import redeemed from "../../../contracts/api/v2/fixtures/redeem_sign_in_link_ok.json";

vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: null, loading: false }) }));
vi.mock("@/components/auth/AuthBackground", () => ({ AuthBackground: () => null }));
vi.mock("react-qr-code", async () =>
  (await import("@/components/appKeys/codeLinkGuard.test-support")).qrCodeMock(),
);

const fetchMock = vi.fn<typeof fetch>();
const redeems = () => bodiesSentTo(fetchMock, "/api/v2/auth/sign-in-links/redeem");

// The page blocks router navigation, which needs a data router.
function renderPage() {
  const router = createMemoryRouter([{ path: "/sign-in-link", element: <SignInLink /> }], {
    initialEntries: ["/sign-in-link"],
  });
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

async function mountWithCodes() {
  openLink("/sign-in-link#link-secret");
  const page = renderPage();
  await screen.findByText(/Install the Silo app/);
  return page;
}

beforeEach(() => {
  setAccessToken(null);
  fetchMock.mockImplementation(async (url) => {
    if (String(url).endsWith("/auth/keys/capability")) return json(available);
    if (String(url).endsWith("/sign-in-links/redeem")) return json(redeemed);
    if (String(url).endsWith("/sign-in-links/set-password"))
      return new Response(null, { status: 204 });
    if (String(url).endsWith("/auth/password-policy")) return json(policyFixture);
    return new Response(null, { status: 404 });
  });
  vi.stubGlobal("fetch", fetchMock);
});
afterEach(() => {
  cleanup();
  vi.clearAllMocks();
  vi.unstubAllGlobals();
});

// The link works once and its code lives ten minutes, so opening the page
// spends nothing: it explains first, and the token leaves the address bar.
// A double press of Continue redeems once.
it("redeems only when Continue is pressed, once", async () => {
  await mountWithCodes();
  expect(await screen.findByRole("button", { name: "Continue" })).toBeTruthy();
  expect(window.location.hash).toBe("");
  expect(redeems()).toHaveLength(0);
  const button = screen.getByRole("button", { name: "Continue" });
  fireEvent.click(button);
  fireEvent.click(button);
  expect(await screen.findByText(redeemed.code)).toBeTruthy();
  expect(redeems()).toEqual([{ token: "link-secret" }]);
});

// The code is a session code for an existing account: shown to type or copy
// and as a scan code, never in a link, a scannable link or anything else a
// device could open. An app that took such a link would redeem the code with
// its own keys.
it("never puts the code in a link", async () => {
  const { container } = await mountWithCodes();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  expect(await screen.findByText(redeemed.code)).toBeTruthy();
  expect(screen.getAllByRole("definition")[0]?.textContent).toBe(redeemed.server_address);
  expect(screen.getByRole("img", { name: "Scan code for the Silo app" })).toBeTruthy();
  expectNoLinkCarrying(container, redeemed.code);
  expect(container.querySelector("a[href^='silo:'], img, canvas")).toBeNull();
});

// "Set a password instead" sends the redeem's set-password token, not the
// link's, with the new password.
it("sets a password with the redeem's token", async () => {
  await mountWithCodes();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  fireEvent.click(await screen.findByRole("button", { name: "Set a password instead" }));
  fireEvent.change(screen.getByLabelText("New password"), { target: { value: "margin fossil" } });
  fireEvent.change(screen.getByLabelText("Confirm new password"), {
    target: { value: "margin fossil" },
  });
  fireEvent.submit(screen.getByRole("button", { name: "Save password" }).closest("form")!);
  expect(await screen.findByRole("status")).toHaveTextContent("Your password is saved.");
  expect(screen.getByText(/Lost devices that used the Silo app can still sign in/)).toBeTruthy();
  expect(bodiesSentTo(fetchMock, "/api/v2/auth/sign-in-links/set-password")).toEqual([
    { token: redeemed.set_password_token, new_password: "margin fossil" },
  ]);
});

it("tells an account with two-step sign-in that it still needs a code after the password", async () => {
  fetchMock.mockImplementation(async (url) => {
    if (String(url).endsWith("/auth/keys/capability")) return json(available);
    if (String(url).endsWith("/auth/password-policy")) return json(policyFixture);
    return json({ set_password_token: "set-token", no_code_reason: "second_factor" });
  });
  await mountWithCodes();
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(await screen.findByText(/uses two-step sign-in, so this link only sets/)).toBeTruthy();
  expect(screen.getByLabelText("New password")).toBeTruthy();
});
