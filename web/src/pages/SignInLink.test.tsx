// @vitest-environment jsdom
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { createMemoryRouter, RouterProvider } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken } from "@/api/client";
import { bodiesSentTo, json, openLink, problemResponse } from "./authPage.test-support";
import SignInLink from "./SignInLink";
import policyFixture from "../../../contracts/api/v2/fixtures/get_password_policy_ok.json";
import redeemedKeysOff from "../../../contracts/api/v2/fixtures/redeem_sign_in_link_keys_off.json";
import redeemedAdministrator from "../../../contracts/api/v2/fixtures/redeem_sign_in_link_administrator.json";

vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: null, loading: false }) }));
vi.mock("@/components/auth/AuthBackground", () => ({ AuthBackground: () => null }));
const redeemed = { set_password_token: "password-secret" };
const fetchMock = vi.fn<typeof fetch>();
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
  return render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
}

function mount(link = "/sign-in-link#link-secret") {
  openLink(link);
  return renderPage();
}

beforeEach(() => {
  setAccessToken(null);
  redeem = async () => json(redeemed);
  setPassword = async () => new Response(null, { status: 204 });
  fetchMock.mockImplementation(async (url) => {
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

// A double press of Continue redeems once.
it("redeems only when Continue is pressed, once", async () => {
  mount();
  expect(await screen.findByRole("button", { name: "Continue" })).toBeTruthy();
  expect(window.location.hash).toBe("");
  expect(redeems()).toHaveLength(0);
  const button = screen.getByRole("button", { name: "Continue" });
  fireEvent.click(button);
  fireEvent.click(button);
  expect(await screen.findByLabelText("New password")).toBeTruthy();
  expect(redeems()).toEqual([{ token: "link-secret" }]);
});

it("uses only the password token when an older server also returns an app code", async () => {
  const code = "A".repeat(43);
  redeem = async () =>
    json({ ...redeemed, code, expires_in: 600, server_address: "https://studio.example.test" });
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  expect(await screen.findByLabelText("New password")).toBeTruthy();
  expect(screen.queryByText(code)).toBeNull();
});

it("sets a password with the redeem's token", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  await screen.findByLabelText("New password");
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

it.each([redeemedKeysOff, redeemedAdministrator])(
  "accepts a password token with a legacy reason",
  async (answer) => {
    redeem = async () => json(answer);
    mount();
    fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
    expect(await screen.findByLabelText("New password")).toBeTruthy();
  },
);

// A used or expired link sends the person to the server's owner.
it("says a used link needs a new one from the owner", async () => {
  redeem = async () => problemResponse(404, "not_found");
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  await waitFor(() =>
    expect(screen.getByText(/Ask an administrator of this server for a new one/)).toBeTruthy(),
  );
});

it("asks before leaving, and says the link is used after a reload", async () => {
  const first = mount();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  await screen.findByLabelText("New password");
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

it("asks before an in-app navigation leaves a held result, and not after the password is saved", async () => {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Continue" }));
  await screen.findByLabelText("New password");
  await act(async () => {
    void router.navigate("/login");
  });
  expect(await screen.findByRole("alertdialog")).toHaveTextContent("Leave this page?");
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  expect(screen.getByLabelText("New password")).toBeTruthy();
  expect(router.state.location.pathname).toBe("/sign-in-link");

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
  mount();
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
  expect(await screen.findByLabelText("New password")).toBeTruthy();

  cleanup();
  redeem = () => new Promise<Response>((resolve) => (answer = resolve));
  mount();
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
