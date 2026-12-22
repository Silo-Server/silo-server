// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryRouter, RouterProvider } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken } from "@/api/client";
import { expectNoLinkCarrying } from "@/components/appKeys/codeLinkGuard.test-support";
import { bodiesSentTo, json, openLink, problemResponse } from "./authPage.test-support";
import SignInLink from "./SignInLink";
import policyFixture from "../../../contracts/api/v2/fixtures/get_password_policy_ok.json";
import available from "../../../contracts/api/v2/fixtures/get_app_key_capability_ok.json";
import redeemed from "../../../contracts/api/v2/fixtures/redeem_sign_in_link_ok.json";
import redeemedKeysOff from "../../../contracts/api/v2/fixtures/redeem_sign_in_link_keys_off.json";
import redeemedAdministrator from "../../../contracts/api/v2/fixtures/redeem_sign_in_link_administrator.json";

vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: null, loading: false }) }));
vi.mock("@/components/auth/AuthBackground", () => ({ AuthBackground: () => null }));
vi.mock("react-qr-code", async () =>
  (await import("@/components/appKeys/codeLinkGuard.test-support")).qrCodeMock(),
);

const fetchMock = vi.fn<typeof fetch>();
let capability: () => Promise<Response>;
let redeem: () => Promise<Response>;
let setPassword: () => Promise<Response>;
const redeems = () => bodiesSentTo(fetchMock, "/api/v2/auth/sign-in-links/redeem");

// The page blocks router navigation, which needs a data router.
let router: ReturnType<typeof createMemoryRouter>;
function renderPage() {
  router = createMemoryRouter(
    [
      { path: "/sign-in-link", element: <SignInLink /> },
      { path: "/login", element: <p>Ordinary login</p> },
    ],
    { initialEntries: ["/sign-in-link"] },
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const page = render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return { ...page, client };
}

function mount(link = "/sign-in-link#link-secret") {
  openLink(link);
  return renderPage();
}

async function mountWithCodes() {
  const page = mount();
  await screen.findByText(/Install the Silo app/);
  return page;
}

beforeEach(() => {
  setAccessToken(null);
  capability = async () => json(available);
  redeem = async () => json(redeemed);
  setPassword = async () => new Response(null, { status: 204 });
  fetchMock.mockImplementation(async (url) => {
    if (String(url).endsWith("/auth/keys/capability")) return capability();
    if (String(url).endsWith("/sign-in-links/redeem")) return redeem();
    if (String(url).endsWith("/sign-in-links/set-password")) return setPassword();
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

// The page holds a spent link's code and blocks leaving: Copy code copies in
// place, with no navigation for the leave dialog to catch.
it("copies the code without leaving the page", async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  Object.defineProperty(navigator, "clipboard", { configurable: true, value: { writeText } });
  try {
    await mountWithCodes();
    fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
    fireEvent.click(await screen.findByText("Enter the code manually"));
    fireEvent.click(screen.getByRole("button", { name: "Copy code" }));
    expect(await screen.findByText("Code copied")).toBeTruthy();
    expect(writeText).toHaveBeenCalledWith(redeemed.code);
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(router.state.location.pathname).toBe("/sign-in-link");
    expect(screen.getByText(redeemed.code)).toBeTruthy();
  } finally {
    Reflect.deleteProperty(navigator, "clipboard");
  }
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

it.each([
  ["unavailable", () => problemResponse(503, "dependency_unavailable")],
  ["disabled", () => json({ ...available, app_codes: false })],
])("keeps password recovery when app codes are %s despite a stale code", async (_, answer) => {
  capability = async () => answer();
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  expect(await screen.findByLabelText("New password")).toBeVisible();
  expect(screen.queryByText(redeemed.code)).toBeNull();
  expect(screen.queryByRole("button", { name: "Back to the code" })).toBeNull();
  await act(async () => {
    void router.navigate("/login");
  });
  expect(await screen.findByRole("alertdialog")).not.toHaveTextContent("the code for the Silo app");
});

it("rechecks a stale disabled response when the single-use link returns a code", async () => {
  const { client } = await mountWithCodes();
  capability = async () => json({ ...available, app_codes: false });
  await act(async () => client.refetchQueries());
  await waitFor(() => expect(screen.queryByText(/Install the Silo app/)).toBeNull());

  // The operator opened enrollment between the last capability read and Continue.
  let finish: (response: Response) => void = () => {};
  capability = () => new Promise((resolve) => (finish = resolve));
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  const password = await screen.findByLabelText("New password");
  fireEvent.change(password, { target: { value: "draft" } });
  expect(screen.queryByText(redeemed.code)).toBeNull();
  expect(screen.queryByRole("button", { name: "Back to the code" })).toBeNull();

  await act(async () => finish(json(available)));
  const back = await screen.findByRole("button", { name: "Back to the code" });
  expect(screen.getByLabelText("New password")).toHaveValue("draft");
  fireEvent.click(back);
  expect(await screen.findByText(redeemed.code)).toBeTruthy();
  expect(redeems()).toHaveLength(1);
});

// Continue spends the link even when a capability refresh just failed.
async function redeemAfterCapabilityError() {
  const { client } = await mountWithCodes();
  capability = async () => problemResponse(503, "dependency_unavailable");
  await act(async () => client.refetchQueries());
  await waitFor(() => expect(screen.queryByText(/Install the Silo app/)).toBeNull());
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  return client;
}

it("keeps the draft and recovers the original code after a failed capability check", async () => {
  const client = await redeemAfterCapabilityError();
  const password = await screen.findByLabelText("New password");
  fireEvent.change(password, { target: { value: "draft" } });
  expect(screen.queryByText(redeemed.code)).toBeNull();
  capability = async () => json(available);
  await act(async () => client.refetchQueries());
  const back = await screen.findByRole("button", { name: "Back to the code" });
  expect(password).toHaveValue("draft");
  fireEvent.click(back);
  expect(await screen.findByText(redeemed.code)).toBeTruthy();
  expect(redeems()).toHaveLength(1);
});

it("retries only the capability check while holding a code without a password token", async () => {
  redeem = async () => json({ ...redeemed, set_password_token: undefined });
  await redeemAfterCapabilityError();
  const retry = await screen.findByRole("button", { name: "Retry" });
  expect(screen.queryByText(redeemed.code)).toBeNull();
  const leaving = new Event("beforeunload", { cancelable: true });
  window.dispatchEvent(leaving);
  expect(leaving.defaultPrevented).toBe(true);
  capability = async () => json(available);
  fireEvent.click(retry);
  expect(await screen.findByText(redeemed.code)).toBeTruthy();
  expect(redeems()).toHaveLength(1);
});

it("accepts a disabled answer from an explicit Retry without another request", async () => {
  redeem = async () => json({ ...redeemed, set_password_token: undefined });
  await redeemAfterCapabilityError();
  const retry = await screen.findByRole("button", { name: "Retry" });
  capability = vi
    .fn()
    .mockResolvedValueOnce(json({ ...available, app_codes: false }))
    .mockImplementation(async () => problemResponse(503, "dependency_unavailable"));
  fireEvent.click(retry);
  await screen.findByText(/Ask an administrator of this server for a new one/);
  expect(capability).toHaveBeenCalledOnce();
  expect(redeems()).toHaveLength(1);
  expect(screen.queryByText(redeemed.code)).toBeNull();
});

it("confirms a stale disabled retry after a failed background capability read", async () => {
  const { client } = await mountWithCodes();
  capability = async () => problemResponse(503, "dependency_unavailable");
  await act(async () => client.refetchQueries());
  await waitFor(() => expect(screen.queryByText(/Install the Silo app/)).toBeNull());

  // The retry starts before enrollment opens, but finishes after redemption.
  let finish!: (response: Response) => void;
  const retry = new Promise<Response>((resolve) => (finish = resolve));
  capability = () => retry;
  const refreshing = client.refetchQueries();
  redeem = async () => json({ ...redeemed, set_password_token: undefined });
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(await screen.findByRole("button", { name: "Retry" })).toBeDisabled();
  expect(screen.queryByText(redeemed.code)).toBeNull();

  capability = vi.fn(async () => json(available));
  await act(async () => {
    finish(json({ ...available, app_codes: false }));
    await refreshing;
  });
  expect(await screen.findByText(redeemed.code)).toBeTruthy();
  expect(capability).toHaveBeenCalledOnce();
  expect(redeems()).toHaveLength(1);
});

it("keeps the password draft and a valid code when Continue beats the capability read", async () => {
  let finish: (response: Response) => void = () => {};
  capability = () => new Promise((resolve) => (finish = resolve));
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  const password = await screen.findByLabelText("New password");
  fireEvent.change(password, { target: { value: "draft" } });
  await act(async () => finish(json(available)));
  const code = await screen.findByRole("button", { name: "Back to the code" });
  expect(screen.getByLabelText("New password")).toHaveValue("draft");
  fireEvent.click(code);
  fireEvent.click(await screen.findByText("Enter the code manually"));
  expect(await screen.findByText(redeemed.code)).toBeVisible();
  expect(redeems()).toHaveLength(1);
});

it.each([
  ["unavailable", () => problemResponse(503, "dependency_unavailable")],
  ["disabled", () => json({ ...available, app_codes: false })],
])("keeps the draft after app codes become %s and recover", async (_, answer) => {
  const { client } = await mountWithCodes();
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  await screen.findByText(redeemed.code);
  capability = async () => answer();
  await act(async () => client.refetchQueries());
  const password = await screen.findByLabelText("New password");
  expect(screen.queryByText(redeemed.code)).toBeNull();
  expect(screen.queryByRole("button", { name: "Back to the code" })).toBeNull();
  fireEvent.change(password, { target: { value: "draft" } });
  capability = async () => json(available);
  await act(async () => client.refetchQueries());
  const back = await screen.findByRole("button", { name: "Back to the code" });
  expect(screen.getByLabelText("New password")).toHaveValue("draft");
  fireEvent.click(back);
  expect(await screen.findByText(redeemed.code)).toBeTruthy();
  expect(redeems()).toHaveLength(1);
});

it("keeps a usable password token when optional code metadata is invalid", async () => {
  redeem = async () => json({ ...redeemed, expires_in: 0 });
  await mountWithCodes();
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(await screen.findByLabelText("New password")).toBeVisible();
  expect(screen.queryByText(redeemed.code)).toBeNull();
  expect(screen.queryByRole("button", { name: "Back to the code" })).toBeNull();
  expect(redeems()).toHaveLength(1);
});

it("rechecks a disabled answer that arrives between Continue and a code-only redemption", async () => {
  let finishLookup!: (response: Response) => void;
  let finishRedeem!: (response: Response) => void;
  const initial = new Promise<Response>((resolve) => (finishLookup = resolve));
  const result = new Promise<Response>((resolve) => (finishRedeem = resolve));
  capability = () => initial;
  redeem = () => result;
  const { client } = mount();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  await waitFor(() => expect(redeems()).toHaveLength(1));
  await act(async () => finishLookup(json({ ...available, app_codes: false })));
  await waitFor(() => expect(client.isFetching()).toBe(0));

  let confirm!: (response: Response) => void;
  const fresh = new Promise<Response>((resolve) => (confirm = resolve));
  capability = vi.fn(() => fresh);
  await act(async () => finishRedeem(json({ ...redeemed, set_password_token: undefined })));
  await waitFor(() => expect(capability).toHaveBeenCalledOnce());
  expect(screen.queryByText(/Ask an administrator/)).toBeNull();
  expect(screen.queryByText(redeemed.code)).toBeNull();
  await act(async () => confirm(json(available)));
  expect(await screen.findByText(redeemed.code)).toBeTruthy();
  expect(redeems()).toHaveLength(1);
  expect(capability).toHaveBeenCalledOnce();
});

it("hides a code-only result while checking support and lets the person leave when disabled", async () => {
  let finish: (response: Response) => void = () => {};
  capability = () => new Promise((resolve) => (finish = resolve));
  redeem = async () => json({ ...redeemed, set_password_token: undefined });
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  await waitFor(() => expect(redeems()).toHaveLength(1));
  expect(screen.queryByText(redeemed.code)).toBeNull();
  capability = vi.fn(async () => json({ ...available, app_codes: false }));
  await act(async () => finish(json({ ...available, app_codes: false })));
  await screen.findByText(/Ask an administrator of this server for a new one/);
  expect(capability).toHaveBeenCalledOnce();
  expect(screen.queryByText(redeemed.code)).toBeNull();
  fireEvent.click(screen.getByRole("link", { name: "Sign in" }));
  expect(await screen.findByText("Ordinary login")).toBeVisible();
});

it("keeps the password route if new setup closes after the page loads", async () => {
  redeem = async () => json(redeemedKeysOff);
  await mountWithCodes();
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(await screen.findByLabelText("New password")).toBeVisible();
  expect(screen.queryByText(/can’t sign in on this server right now/)).toBeNull();
  expect(screen.queryByRole("button", { name: "Back to the code" })).toBeNull();
});

it("explains an administrator's password-only recovery when setup is enabled", async () => {
  redeem = async () => json(redeemedAdministrator);
  await mountWithCodes();
  fireEvent.click(screen.getByRole("button", { name: "Continue" }));
  expect(await screen.findByLabelText("New password")).toBeVisible();
  expect(screen.getByText(/This is an administrator’s account/)).toBeVisible();
  expect(screen.queryByText(redeemed.code)).toBeNull();
});

// A used or expired link sends the person to the server's owner.
it("says a used link needs a new one from the owner", async () => {
  redeem = async () => problemResponse(404, "not_found");
  await mountWithCodes();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  await waitFor(() =>
    expect(screen.getByText(/Ask an administrator of this server for a new one/)).toBeTruthy(),
  );
});

// The code and the set-password token live in memory only. While they are
// on screen the page asks before it is left, and a reload says the link has
// been used, without asking the server again.
it("asks before leaving, and says the link is used after a reload", async () => {
  const first = await mountWithCodes();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  await screen.findByText(redeemed.code);
  expect(screen.getByText(/Keep this page open/)).toBeTruthy();
  const leaving = new Event("beforeunload", { cancelable: true });
  window.dispatchEvent(leaving);
  expect(leaving.defaultPrevented).toBe(true);
  first.unmount();
  renderPage();
  expect(await screen.findByText(/Ask an administrator of this server for a new one/)).toBeTruthy();
  expect(screen.queryByRole("button", { name: "Continue" })).toBeNull();
  expect(redeems()).toHaveLength(1);
});

// The code's expiry is fixed when the redeem answers: going to the password
// form and back doesn't restart it. Once the code runs out, only the code is
// gone: the password route stays.
it("keeps the code's expiry across the password form, and keeps the password route after it", async () => {
  vi.useFakeTimers({ shouldAdvanceTime: true });
  try {
    redeem = async () => json({ ...redeemed, expires_in: 2 });
    await mountWithCodes();
    fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
    await screen.findByText(redeemed.code);
    await act(async () => vi.advanceTimersByTime(1500));
    fireEvent.click(screen.getByRole("button", { name: "Set a password instead" }));
    fireEvent.click(await screen.findByRole("button", { name: "Back to the code" }));
    await act(async () => vi.advanceTimersByTime(700));
    expect(screen.getByText("This code has expired.")).toBeTruthy();
    expect(screen.getByText(/Ask an administrator of this server for a new link/)).toBeTruthy();
    expect(screen.queryByText(redeemed.code)).toBeNull();
    expect(screen.getByRole("button", { name: "Set a password instead" })).toBeTruthy();
  } finally {
    vi.useRealTimers();
  }
});

// Back to the code is off while a password is being saved.
it("disables Back while the password is saved", async () => {
  setPassword = () => new Promise<Response>(() => {});
  await mountWithCodes();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  fireEvent.click(await screen.findByRole("button", { name: "Set a password instead" }));
  fireEvent.change(screen.getByLabelText("New password"), { target: { value: "margin fossil" } });
  fireEvent.change(screen.getByLabelText("Confirm new password"), {
    target: { value: "margin fossil" },
  });
  fireEvent.submit(screen.getByRole("button", { name: "Save password" }).closest("form")!);
  await waitFor(() =>
    expect(screen.getByRole("button", { name: "Back to the code" })).toHaveProperty(
      "disabled",
      true,
    ),
  );
});

// In-app navigation (Back, Forward, a link) doesn't unload the page, so the
// router asks before it leaves while the page holds the code and the
// set-password token; staying keeps them. Once the password is saved nothing
// is held, and the page's own way out goes straight on.
it("asks before an in-app navigation leaves a held result, and not after the password is saved", async () => {
  await mountWithCodes();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  await screen.findByText(redeemed.code);
  await act(async () => {
    void router.navigate("/login");
  });
  expect(await screen.findByRole("alertdialog")).toHaveTextContent("Leave this page?");
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  expect(screen.getByText(redeemed.code)).toBeTruthy();
  expect(router.state.location.pathname).toBe("/sign-in-link");

  fireEvent.click(screen.getByRole("button", { name: "Set a password instead" }));
  fireEvent.change(screen.getByLabelText("New password"), { target: { value: "margin fossil" } });
  fireEvent.change(screen.getByLabelText("Confirm new password"), {
    target: { value: "margin fossil" },
  });
  fireEvent.submit(screen.getByRole("button", { name: "Save password" }).closest("form")!);
  await screen.findByText(/Your password is saved/);
  fireEvent.click(screen.getByRole("link", { name: "Sign in" }));
  expect(await screen.findByText("Ordinary login")).toBeTruthy();
  expect(screen.queryByRole("alertdialog")).toBeNull();
});

// From Continue until the redemption settles the link may already be spent,
// so navigation is asked about then too; a handled failure holds nothing, and
// the page lets the person leave.
it("asks before leaving while the redemption is pending, and not after a handled failure", async () => {
  let answer: (response: Response) => void = () => {};
  redeem = () => new Promise<Response>((resolve) => (answer = resolve));
  await mountWithCodes();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  await waitFor(() => expect(redeems()).toHaveLength(1));
  await act(async () => {
    void router.navigate("/login");
  });
  expect(await screen.findByRole("alertdialog")).toHaveTextContent("Leave this page?");
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  expect(router.state.location.pathname).toBe("/sign-in-link");
  await act(async () => answer(json(redeemed)));
  expect(await screen.findByText(redeemed.code)).toBeTruthy();

  cleanup();
  redeem = () => new Promise<Response>((resolve) => (answer = resolve));
  await mountWithCodes();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  await waitFor(() => expect(redeems()).toHaveLength(2));
  await act(async () => answer(new Response(null, { status: 500 })));
  await screen.findByRole("alert");
  await act(async () => {
    void router.navigate("/login");
  });
  expect(await screen.findByText("Ordinary login")).toBeTruthy();
  expect(screen.queryByRole("alertdialog")).toBeNull();
});
