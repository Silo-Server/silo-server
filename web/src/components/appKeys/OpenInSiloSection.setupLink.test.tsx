// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import vectors from "@/lib/setupLink.vectors.json";
import { OpenInSiloSection } from "./OpenInSiloSection";

const state = vi.hoisted(() => ({ createSessionAppCode: vi.fn(), readAppCodeStatus: vi.fn() }));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({
    user: { id: 7, username: "sam", role: "user" },
    isImpersonating: false,
    profile: { id: "p-main", name: "Main", has_pin: false },
    selectProfile: vi.fn(),
    verifyProfilePin: vi.fn(),
    logoutOfSiloOnly: vi.fn(),
  }),
}));
vi.mock("@/hooks/queries/appKeySession", () => ({
  useAppKeyCapability: () => ({ data: { setup_codes: true }, refetch: vi.fn() }),
  useAppKeySessionAccess: () => ({
    isPending: false,
    data: { list: true, manage: true, approve: false, sign_in_again: false },
    refetch: vi.fn(),
  }),
}));
vi.mock("@/api/v2/appCodes", () => ({
  createSessionAppCode: state.createSessionAppCode,
  readAppCodeStatus: state.readAppCodeStatus,
}));
vi.mock("@/lib/handheld", () => ({ isHandheldDevice: () => true }));

const first = vectors.cases.find((c) => c.valid)!;
const renewedLink = first.link.replace(/[^.]+$/, "Q".repeat(42) + "A");

function setupCode(id: string, link: string, expiresIn: number) {
  return {
    id,
    code: link.slice(link.lastIndexOf(".") + 1),
    expires_in: expiresIn,
    server_address: first.address,
    link_allowed: true,
    setup: { universal_link: link },
  };
}

beforeEach(() => {
  state.createSessionAppCode
    .mockReset()
    .mockResolvedValueOnce(setupCode("6f1c2b9e-3d4a-4f5b-8c7d-9e0f1a2b3c4d", first.link, 60))
    .mockResolvedValueOnce(setupCode("7a2d3c0f-4e5b-4a6c-9d8e-0f1a2b3c4d5e", renewedLink, 600));
  state.readAppCodeStatus.mockReset().mockResolvedValue({ state: "pending" });
});
afterEach(cleanup);

// In the panel as it is wired, each new code is a new step: a tap that
// replaced a nearly expired code must still say that the next tap opens Silo.
it("says to tap again after a tap replaced a nearly expired code", async () => {
  render(
    <MemoryRouter>
      <QueryClientProvider client={new QueryClient()}>
        <OpenInSiloSection />
      </QueryClientProvider>
    </MemoryRouter>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Show a setup code" }));
  const stale = await screen.findByRole("link", { name: "Continue in the Silo App" });
  expect(fireEvent.click(stale)).toBe(false);
  expect(await screen.findByText("Tap again to open Silo")).toBeTruthy();
  expect(screen.getByRole("link", { name: "Continue in the Silo App" }).getAttribute("href")).toBe(
    renewedLink,
  );
});

// A renewal that fails leaves the old code, which mustn't claim the next tap
// opens Silo.
it("doesn't say to tap again when the renewal fails", async () => {
  state.createSessionAppCode
    .mockReset()
    .mockResolvedValueOnce(setupCode("6f1c2b9e-3d4a-4f5b-8c7d-9e0f1a2b3c4d", first.link, 60))
    .mockRejectedValueOnce(new Error("network"));
  render(
    <MemoryRouter>
      <QueryClientProvider client={new QueryClient()}>
        <OpenInSiloSection />
      </QueryClientProvider>
    </MemoryRouter>,
  );
  fireEvent.click(screen.getByRole("button", { name: "Show a setup code" }));
  const stale = await screen.findByRole("link", { name: "Continue in the Silo App" });
  fireEvent.click(stale);
  await waitFor(() => expect(state.createSessionAppCode).toHaveBeenCalledTimes(2));
  await new Promise((resolve) => setTimeout(resolve, 50));
  expect(screen.queryByText("Tap again to open Silo")).toBeNull();
});
