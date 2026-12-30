// @vitest-environment jsdom
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { BrowserRouter } from "react-router";
import { markSignedOut } from "@/lib/externalSignIn";
import Login from "./Login";
import {
  renderLogin,
  signInWithPassword,
  waitForPasswordResetCapability,
} from "./loginPage.test-support";

const request = vi.hoisted(() => vi.fn());
const leave = vi.hoisted(() => vi.fn());
const auth = vi.hoisted(() => ({
  login: vi.fn(),
  providers: [] as Array<Record<string, unknown>>,
  sessionRestoreUnavailable: false,
  sessionRestoreProviderUnavailable: false,
}));
vi.mock("@/api/v2/request", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/request")>("@/api/v2/request")),
  v2: request,
}));
vi.mock("@/lib/externalSignIn", async () => ({
  ...(await vi.importActual<typeof import("@/lib/externalSignIn")>("@/lib/externalSignIn")),
  leaveForProvider: leave,
}));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({
    loading: false,
    setupLoading: false,
    setupRequired: false,
    user: null,
    providers: auth.providers,
    login: auth.login,
    sessionRestoreUnavailable: auth.sessionRestoreUnavailable,
    sessionRestoreProviderUnavailable: auth.sessionRestoreProviderUnavailable,
    retrySessionRestore: vi.fn(),
  }),
  getBootstrapProfile: vi.fn(),
}));
vi.mock("@/hooks/usePostSignInNavigation", () => ({
  CHANGE_PASSWORD_PATH: "/change-password",
  usePostSignInNavigation: () => vi.fn(async () => undefined),
}));
vi.mock("@/hooks/useServerBranding", () => ({
  useServerBranding: () => ({ serverName: "Silo", loginSubtitle: "Sign in" }),
}));
vi.mock("@/hooks/useDocumentTitle", () => ({ useDocumentTitle: vi.fn() }));
vi.mock("@/components/auth/AuthBackground", () => ({ AuthBackground: () => null }));

const LOCAL = { id: "local", mode: "credentials", display_name: "Silo account", default: true };
const OIDC = {
  id: "plugin:5:oidc",
  installation_id: "5",
  mode: "oauth",
  display_name: "Company SSO",
  icon_url: "/api/v2/plugins/5/icon.svg",
  default: false,
};

beforeEach(() => {
  window.sessionStorage.clear();
  auth.providers = [];
  auth.sessionRestoreUnavailable = false;
  auth.sessionRestoreProviderUnavailable = false;
  request.mockImplementation(async (operation: string) =>
    operation === "GET /api/v2/capabilities/password-reset"
      ? { revision: "r", state: "available" }
      : { enabled: false },
  );
});
afterEach(() => {
  cleanup();
  request.mockReset();
  leave.mockReset();
  auth.login.mockReset();
});

const settled = () => waitForPasswordResetCapability(request);

it.each([
  ["not_permitted", "Your account at the sign-in provider isn't allowed to use this server."],
  ["something_new", "Sign-in with the provider failed. Try again."],
])("explains the %s refusal and does not send the person straight back", async (reason, text) => {
  auth.providers = [OIDC];
  renderLogin(`/login?error=oauth_failed&reason=${reason}`);
  expect(screen.getByRole("alert").textContent).toBe(text);
  if (reason === "not_permitted") expect(screen.queryByText(/not_permitted/)).toBeNull();
  await settled();
  expect(leave).not.toHaveBeenCalled();
});

it("goes straight to the only provider when password sign-in is off", async () => {
  auth.providers = [OIDC];
  renderLogin("/login?redirect=%2Factivate%3Fcode%3D1");
  await waitFor(() =>
    expect(leave).toHaveBeenCalledWith("/api/v2/auth/oauth/5/start?next=%2Factivate%3Fcode%3D1"),
  );
  expect(leave).toHaveBeenCalledTimes(1);
  expect(screen.getByText("Taking you to Company SSO…")).toBeTruthy();
  expect(screen.queryByLabelText("Password")).toBeNull();
  expect(screen.queryByRole("link", { name: "Forgot password?" })).toBeNull();
});

// The login page stays in the history, where the next person can go Back to it.
it.each([
  ["automatically", [OIDC]],
  ["with the provider's button", [LOCAL, OIDC]],
])("forgets the asked-for page once left for the provider %s", async (_how, providers) => {
  window.history.replaceState(null, "", "/login?redirect=%2Fitem%2F9&switch=0");
  auth.providers = providers;
  let addressOnLeaving: string | undefined;
  leave.mockImplementation(() => (addressOnLeaving = window.location.search));
  render(
    <QueryClientProvider client={new QueryClient()}>
      <BrowserRouter>
        <Login />
      </BrowserRouter>
    </QueryClientProvider>,
  );
  const link = await screen.findByRole("link", { name: "Sign in with Company SSO" });
  if (providers.length > 1) {
    // Stands in for the browser following the link, which jsdom can't.
    link.addEventListener("click", (event) => event.preventDefault());
    window.addEventListener("click", leave, { once: true });
    fireEvent.click(link);
  }
  await waitFor(() => expect(addressOnLeaving).toBe("?switch=0"));
  // The start still carries the page for the person who asked for it.
  expect(link).toHaveAttribute("href", "/api/v2/auth/oauth/5/start?next=%2Fitem%2F9");

  // Back, with the page restored from the browser's cache.
  fireEvent(window, Object.assign(new Event("pageshow"), { persisted: true }));
  await waitFor(() => expect(link).toHaveAttribute("href", "/api/v2/auth/oauth/5/start"));
  await settled();
});

it("shows the password form instead with /login?local=1", async () => {
  auth.providers = [OIDC];
  auth.login.mockResolvedValue({ id: "1" });
  renderLogin("/login?local=1");
  await screen.findByRole("link", { name: "Forgot password?" });
  expect(leave).not.toHaveBeenCalled();
  signInWithPassword("admin");
  // No provider named: the server keeps the name on the local provider.
  await waitFor(() =>
    expect(auth.login).toHaveBeenCalledWith("admin", "pw", undefined, { secondFactor: false }),
  );
});

it("does not go back to the provider after signing out in this tab", async () => {
  // The provider may still have its own session and would sign the person
  // straight back in.
  markSignedOut();
  auth.providers = [OIDC];
  renderLogin();
  await settled();
  expect(leave).not.toHaveBeenCalled();
  expect(screen.getByRole("link", { name: "Sign in with Company SSO" })).toBeTruthy();
});
