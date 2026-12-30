// @vitest-environment jsdom
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import type { AdminUser, PluginInstallation } from "@/api/types";
import { v2 } from "@/api/v2/request";

import { refusal } from "@/test/secondFactorProblem";
import { AdminUserSignIn } from "./AdminUserSignIn";

const state = vi.hoisted(() => ({
  installations: [] as unknown[],
  getAdminUser: vi.fn(),
  updateAdminUser: vi.fn(),
}));

vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/v2/adminUsers", async (original) => ({
  ...(await original<typeof import("@/api/v2/adminUsers")>()),
  getAdminUser: state.getAdminUser,
  updateAdminUser: state.updateAdminUser,
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
vi.mock("@/hooks/queries/admin/plugins", () => ({
  useAdminPluginInstallations: () => ({ data: state.installations, isLoading: false }),
}));

class MockResizeObserver implements ResizeObserver {
  observe() {}
  unobserve() {}
  disconnect() {}
}

const USER = {
  id: 7,
  username: "alice",
  email: "alice@example.test",
  role: "user",
  enabled: true,
  password_login: false,
  password_change_required: false,
  is_owner: false,
  break_glass: false,
} as AdminUser;

const IDENTITY = {
  id: "4",
  installation_id: "5",
  provider_id: "plugin:5:oidc",
  provider_name: "Company SSO",
  username: "alice",
  email: "alice@idp.example.test",
  display_name: "Alice Example",
  external_subject: "https://id.example.test/realms/silo|8f14e45f",
  issuer: "https://id.example.test/realms/silo",
  linked_at: "2026-09-01T10:00:00.000Z",
  last_sign_in_at: "2026-09-20T10:00:00.000Z",
  last_checked_at: "2026-09-29T10:00:00.000Z",
  last_check_status: "active",
};

const OIDC = {
  id: 5,
  plugin_id: "silo.auth.oidc",
  enabled: true,
  capabilities: [{ type: "auth_provider.v1", id: "oidc", display_name: "Single sign-on" }],
  presentation: { display_name: "OpenID Connect Sign-in" },
  auth_bindings: [{ capability_id: "oidc", enabled: true }],
} as unknown as PluginInstallation;
const LDAP = {
  id: 6,
  plugin_id: "silo.auth.ldap",
  enabled: true,
  capabilities: [{ type: "auth_provider.v1", id: "ldap", display_name: "LDAP" }],
  presentation: { display_name: "LDAP Sign-in" },
  auth_bindings: [{ capability_id: "ldap", enabled: false }],
} as unknown as PluginInstallation;

let capabilities: Record<string, unknown>;
let identities: Array<typeof IDENTITY>;
let appKeys: Record<string, unknown> | null = null;
let hanging: Set<string>;
let failures: Record<string, unknown>;
let serverPasswordLogin: string;
const calls: Array<{ op: string; options?: { body?: unknown; path?: unknown } }> = [];

beforeEach(() => {
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
  vi.stubGlobal("ResizeObserver", MockResizeObserver);
  Object.defineProperties(Element.prototype, {
    hasPointerCapture: { configurable: true, value: () => false },
    setPointerCapture: { configurable: true, value: () => {} },
    releasePointerCapture: { configurable: true, value: () => {} },
    scrollIntoView: { configurable: true, value: () => {} },
  });
  state.installations = [OIDC, LDAP];
  state.getAdminUser.mockReset().mockImplementation(async () => ({
    user: USER,
    etag: '"e1"',
    profileContext: (await import("@/api/client")).captureProfileRequestContext()!,
  }));
  state.updateAdminUser.mockReset().mockResolvedValue(undefined);
  capabilities = {
    available: true,
    identities: true,
    admin_identities: true,
    break_glass: true,
    connection_test: true,
    live_provider_changes: true,
    provider_recheck: true,
    revision: "r1",
    state: "available",
  };
  identities = [IDENTITY];
  appKeys = null;
  hanging = new Set();
  failures = {};
  serverPasswordLogin = "true";
  calls.length = 0;
  vi.mocked(v2).mockImplementation(((op: string, options?: { body?: unknown }) => {
    calls.push({ op, options });
    if (failures[op]) return Promise.reject(failures[op]);
    if (hanging.has(op)) return new Promise(() => {});
    switch (op) {
      case "GET /api/v2/auth/external-sign-in/capabilities":
        return Promise.resolve(capabilities);
      case "GET /api/v2/admin/settings/{key}":
        return Promise.resolve({ key: "auth.local_password_login", value: serverPasswordLogin });
      case "GET /api/v2/admin/users/{id}/identities":
        return Promise.resolve({ items: identities });
      case "GET /api/v2/admin/users/capabilities":
        return Promise.resolve({ state: "available", app_keys: appKeys !== null });
      case "GET /api/v2/admin/users/{user_id}/keys":
        return Promise.resolve(appKeys);
      case "GET /api/v2/admin/users/{user_id}/device-preapprovals":
        return Promise.resolve({ items: [] });
      case "POST /api/v2/admin/users/{id}/identities":
        identities = [{ ...IDENTITY, id: "9" }];
        return Promise.resolve(identities[0]);
      case "DELETE /api/v2/admin/users/{id}/identities/{identity_id}":
        identities = [];
        return Promise.resolve(undefined);
    }
    return Promise.reject(new Error(`unexpected ${op}`));
  }) as never);
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function mount(
  user: AdminUser = USER,
  options: { manageable?: boolean; viewerIsOwner?: boolean } = {},
) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <AdminUserSignIn
          user={user}
          manageable={options.manageable ?? true}
          viewerIsOwner={options.viewerIsOwner ?? true}
          canManagePassword={options.manageable ?? true}
        />
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

const opCalls = (op: string) => calls.filter((call) => call.op === op);

describe("AdminUserSignIn identities", () => {
  it("warns that unlinking the only way in locks the account out, then unlinks", async () => {
    const user = userEvent.setup();
    mount();
    await user.click(await screen.findByRole("button", { name: "Unlink Company SSO (alice)" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent(
      "alice won’t be able to sign in until you set a password or connect a provider again.",
    );
    await user.click(within(dialog).getByRole("button", { name: "Unlink" }));
    await waitFor(() =>
      expect(opCalls("DELETE /api/v2/admin/users/{id}/identities/{identity_id}")).toHaveLength(1),
    );
    expect(
      opCalls("DELETE /api/v2/admin/users/{id}/identities/{identity_id}")[0]?.options?.path,
    ).toEqual({ id: "7", identity_id: "4" });
    expect(await screen.findByText("Unlinked Company SSO from alice.")).toBeInTheDocument();
    await waitFor(() =>
      expect(document.activeElement).toBe(
        screen.getByRole("heading", { name: "Sign-in provider identities" }),
      ),
    );
  });
});

it("reports an unlink given up at the code dialog as a note, not an error", async () => {
  const closed = refusal(403, "recent_second_factor_required");
  closed.message = "Nothing was changed, because no code was entered.";
  failures["DELETE /api/v2/admin/users/{id}/identities/{identity_id}"] = closed;
  const user = userEvent.setup();
  mount();
  await user.click(await screen.findByRole("button", { name: "Unlink Company SSO (alice)" }));
  await user.click(
    within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Unlink" }),
  );
  const note = await screen.findByText(closed.message);
  expect(note).not.toHaveClass("text-destructive");
  expect(screen.queryByRole("alert")).toBeNull();
});

describe("AdminUserSignIn linking by subject", () => {
  it("links an identity to the enabled provider by its exact subject", async () => {
    const user = userEvent.setup();
    identities = [];
    mount();
    await user.click(await screen.findByRole("button", { name: "Connect identity" }));
    const dialog = await screen.findByRole("dialog", { name: "Connect a sign-in identity" });
    expect(dialog).toHaveTextContent("Connecting turns off password sign-in for this account.");
    expect(within(dialog).getByRole("combobox", { name: "Provider" })).toHaveTextContent(
      "OpenID Connect Sign-in",
    );
    const subject = within(dialog).getByLabelText("Subject");
    expect(subject).toHaveFocus();
    await user.type(subject, "  https://id.example.test/realms/silo|abc  ");
    await user.type(within(dialog).getByLabelText("Username"), "alice");
    await user.click(within(dialog).getByRole("button", { name: "Connect" }));
    await waitFor(() =>
      expect(opCalls("POST /api/v2/admin/users/{id}/identities")).toHaveLength(1),
    );
    expect(opCalls("POST /api/v2/admin/users/{id}/identities")[0]?.options?.body).toEqual({
      installation_id: "5",
      external_subject: "https://id.example.test/realms/silo|abc",
      username: "alice",
    });
    expect(
      await screen.findByText("alice is connected to OpenID Connect Sign-in."),
    ).toBeInTheDocument();
    expect(screen.queryByRole("dialog")).toBeNull();
  });
});
