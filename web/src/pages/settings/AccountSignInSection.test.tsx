// @vitest-environment jsdom
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { v2 } from "@/api/v2/request";
import { AccountSignInSection } from "./AccountSignInSection";

const leave = vi.hoisted(() => vi.fn());

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ providers: [LOCAL, OIDC], isImpersonating: false }),
}));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/lib/externalSignIn", async (original) => ({
  ...(await original<typeof import("@/lib/externalSignIn")>()),
  leaveForProvider: leave,
}));
vi.mock("sonner", () => ({ toast: { success: vi.fn() } }));

const LOCAL = { id: "local", mode: "credentials", display_name: "Silo account", default: true };
const OIDC = {
  id: "plugin:5:oidc",
  installation_id: "5",
  mode: "oauth",
  display_name: "Company SSO",
  default: false,
};
const calls: Array<{ op: string; options?: unknown }> = [];

beforeEach(() => {
  calls.length = 0;
  vi.mocked(v2).mockImplementation(((op: string, options?: unknown) => {
    calls.push({ op, options });
    switch (op) {
      case "GET /api/v2/account/identities":
        return Promise.resolve({ items: [], can_unlink: false, can_link: true });
      case "GET /api/v2/account/password/capability":
        return Promise.resolve({
          revision: "1",
          state: "available",
          allowed: true,
          requires_current_password: true,
          minimum_password_length: 8,
          maximum_password_bytes: 72,
        });
      case "POST /api/v2/account/identities/link-ticket":
        return Promise.resolve({ ticket: "t-1", expires_at: "2026-01-02T03:09:05.678Z" });
      case "POST /api/v2/account/identities/link-start":
        return Promise.resolve({ authorize_url: "https://id.example.test/authorize?state=s" });
    }
    return Promise.reject(new Error(`unexpected ${op}`));
  }) as never);
});
afterEach(() => {
  cleanup();
  leave.mockReset();
});

function mount() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter initialEntries={["/settings/account"]}>
        <AccountSignInSection />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

const opCalls = (op: string) => calls.filter((call) => call.op === op);

async function openOAuthConnect() {
  mount();
  fireEvent.click(await screen.findByRole("button", { name: "Connect Company SSO" }));
  fireEvent.change(screen.getByLabelText("Silo password"), { target: { value: "local pw" } });
  fireEvent.click(screen.getByRole("button", { name: "Continue to Company SSO" }));
}

it("connects an OAuth provider after the local password, in this browser", async () => {
  await openOAuthConnect();
  await waitFor(() =>
    expect(leave).toHaveBeenCalledWith("https://id.example.test/authorize?state=s"),
  );
  expect(opCalls("POST /api/v2/account/identities/link-ticket")[0]?.options).toEqual({
    body: { installation_id: "5", password: "local pw" },
    profileContext: undefined,
    retryAuthentication: false,
  });
  expect(opCalls("POST /api/v2/account/identities/link-start")[0]?.options).toEqual({
    body: { link_ticket: "t-1", next: "/settings/account" },
    profileContext: undefined,
    retryAuthentication: false,
  });
});
