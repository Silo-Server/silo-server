// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { continueInAppOffered } from "@/lib/continueInAppOffer";
import Signup from "./Signup";

const state = vi.hoisted(() => ({ signup: vi.fn(), selectProfile: vi.fn() }));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({
    signup: state.signup,
    selectProfile: state.selectProfile,
    profile: null,
    user: null,
    loading: false,
  }),
  getBootstrapProfile: () => null,
}));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn().mockResolvedValue({ enabled: true }),
}));
vi.mock("@/hooks/queries/profiles", () => ({
  listProfiles: vi.fn().mockResolvedValue({ profiles: [] }),
}));
vi.mock("@/hooks/queries/account", async () => {
  const { DEFAULT_PASSWORD_POLICY } = await import("@/lib/newPassword");
  return { usePasswordPolicy: () => DEFAULT_PASSWORD_POLICY };
});
vi.mock("@/hooks/useServerBranding", () => ({ useServerBranding: () => ({ serverName: "Silo" }) }));
vi.mock("@/components/auth/AuthBackground", () => ({ AuthBackground: () => null }));
vi.mock("@/components/auth/AuthLanguagePicker", () => ({ AuthLanguagePicker: () => null }));
vi.mock("@/lib/handheld", () => ({ isHandheldDevice: () => true }));

beforeEach(() => {
  sessionStorage.clear();
  state.signup.mockReset().mockResolvedValue({ id: 42, username: "alex", role: "user" });
});
afterEach(cleanup);

// Creating an account on a phone leaves the Continue in the Silo App offer
// waiting for that account, for Home to show.
it("offers Continue in the Silo App to the account it created", async () => {
  render(
    <MemoryRouter>
      <QueryClientProvider client={new QueryClient()}>
        <Signup />
      </QueryClientProvider>
    </MemoryRouter>,
  );
  const fill = (id: string, value: string) =>
    fireEvent.change(document.getElementById(id)!, { target: { value } });
  await screen.findByRole("button", { name: "Create account" });
  fill("signup-username", "alex");
  fill("signup-email", "alex@example.com");
  fill("signup-password", "a long enough password 1");
  fill("signup-confirm-password", "a long enough password 1");
  fill("signup-invite-code", "WELCOME");
  fireEvent.click(screen.getByRole("button", { name: "Create account" }));
  await waitFor(() => expect(state.signup).toHaveBeenCalled());
  await waitFor(() => expect(continueInAppOffered(42)).toBe(true));
  expect(continueInAppOffered(43)).toBe(false);
});
