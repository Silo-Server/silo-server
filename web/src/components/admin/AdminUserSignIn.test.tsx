// @vitest-environment jsdom
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import type { AdminUser, PluginInstallation } from "@/api/types";
import { v2, V2ProblemError } from "@/api/v2/request";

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

function problem(type: string, status: number, detail = `raw ${type}`) {
  return new V2ProblemError("op", {
    type: `https://siloserver.org/docs/api/v2/problems/${type}`,
    title: type,
    status,
    detail,
  } as never);
}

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

/** A 422 that refuses the password itself, with the rule it broke. */
function passwordRefusal(detail: string) {
  return new V2ProblemError("op", {
    type: "https://siloserver.org/docs/api/v2/problems/validation_failed",
    title: "Validation failed",
    status: 422,
    detail: "The request is not valid.",
    errors: [{ location: "body.password", code: "invalid", detail }],
  } as never);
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

  // Unlinking revokes only the keys bound to that provider account, so the
  // dialog says so only when such a key exists.
  it.each([
    ["4", true],
    ["9", false],
  ])("mentions app keys only when one is bound to it (identity %s)", async (bound, warns) => {
    appKeys = {
      devices: [
        {
          id: "k1",
          kid: "k1",
          kind: "device",
          name: "Phone",
          platform: "ios",
          status: "active",
          enrolled_by: "session",
          allowed_by: null,
          enrolled_at: "2026-10-01T00:00:00Z",
          last_used_at: null,
          provider_bound: true,
          identity_gone: false,
          identity_id: bound,
          waiting_until: null,
        },
      ],
    };
    const user = userEvent.setup();
    mount();
    await user.click(await screen.findByRole("button", { name: "Unlink Company SSO (alice)" }));
    const dialog = await screen.findByRole("alertdialog");
    await waitFor(() =>
      expect(within(dialog).getByRole("button", { name: "Unlink" })).toBeEnabled(),
    );
    const sentence = "Silo app keys tied to this provider account are removed";
    if (warns) expect(dialog).toHaveTextContent(sentence);
    else expect(dialog).not.toHaveTextContent(sentence);
  });

  // A key list that couldn't be read can't say whether keys go with the
  // provider account, so the dialog says what holds either way.
  it("hedges about app keys when the key list failed, and lets the unlink go ahead", async () => {
    appKeys = { devices: [] };
    failures["GET /api/v2/admin/users/{user_id}/keys"] = new Error("unavailable");
    const user = userEvent.setup();
    mount();
    await user.click(await screen.findByRole("button", { name: "Unlink Company SSO (alice)" }));
    const dialog = await screen.findByRole("alertdialog");
    await waitFor(() =>
      expect(within(dialog).getByRole("button", { name: "Unlink" })).toBeEnabled(),
    );
    expect(dialog).toHaveTextContent(
      "Any of alice’s Silo app keys tied to this provider account are removed",
    );
  });

  // Until both the account capability and the key list answer, the dialog
  // can't know what unlinking removes.
  it.each([["GET /api/v2/admin/users/capabilities"], ["GET /api/v2/admin/users/{user_id}/keys"]])(
    "keeps Unlink off while %s hasn't answered",
    async (op) => {
      appKeys = { devices: [] };
      hanging.add(op);
      const user = userEvent.setup();
      mount();
      await user.click(await screen.findByRole("button", { name: "Unlink Company SSO (alice)" }));
      const dialog = await screen.findByRole("alertdialog");
      // The key list is asked for only once the capability says it is served.
      if (op.endsWith("/keys"))
        await waitFor(() =>
          expect(opCalls("GET /api/v2/admin/users/{user_id}/keys")).toHaveLength(1),
        );
      expect(within(dialog).getByRole("button", { name: "Unlink" })).toBeDisabled();
    },
  );

  it("hides changes from an admin who may not manage the account", async () => {
    mount({ ...USER, role: "admin" }, { manageable: false, viewerIsOwner: false });
    await screen.findByRole("list", { name: "Connected identities" });
    expect(screen.queryByRole("button", { name: /Unlink/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "Connect identity" })).toBeNull();
    expect(screen.queryByRole("button", { name: "Set a password" })).toBeNull();
    expect(
      screen.getByText("Only the server owner can change another admin's sign-in."),
    ).toBeInTheDocument();
  });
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

  it.each([
    ["identity_linked_elsewhere", 409, "already connected to another Silo account"],
    [
      "permission_denied",
      403,
      "Only the server owner can change another admin’s sign-in settings.",
    ],
    ["validation_failed", 422, "raw validation_failed"],
  ])("explains a %s refusal", async (type, status, text) => {
    const user = userEvent.setup();
    failures["POST /api/v2/admin/users/{id}/identities"] = problem(type, status);
    mount();
    await user.click(await screen.findByRole("button", { name: "Connect identity" }));
    const dialog = await screen.findByRole("dialog");
    await user.type(within(dialog).getByLabelText("Subject"), "subject-1");
    await user.click(within(dialog).getByRole("button", { name: "Connect" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(text);
  });
});

describe("AdminUserSignIn password and break-glass", () => {
  it("counts password limits the way the server does and shows its field detail", async () => {
    const user = userEvent.setup();
    const detail = "The password must be at most 72 bytes.";
    state.updateAdminUser.mockRejectedValueOnce(passwordRefusal(detail));
    mount();
    await user.click(screen.getByRole("button", { name: "Set a password" }));
    const dialog = await screen.findByRole("dialog");
    const input = within(dialog).getByLabelText("New password");
    // Eight emoji: 16 UTF-16 units and 32 bytes, but eight characters.
    await user.type(input, "😀😀😀😀😀😀😀");
    await user.click(within(dialog).getByRole("button", { name: "Set password" }));
    expect(within(dialog).getByRole("alert")).toHaveTextContent("Use at least 8 characters.");
    await user.type(input, "😀");
    await user.click(within(dialog).getByRole("button", { name: "Set password" }));
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(detail);
    // 19 four-byte characters: 76 bytes, over the server's limit.
    await user.clear(input);
    await user.type(input, "😀".repeat(19));
    await user.click(within(dialog).getByRole("button", { name: "Set password" }));
    expect(within(dialog).getByRole("alert")).toHaveTextContent("Use no more than 72 bytes.");
    expect(state.updateAdminUser).toHaveBeenCalledTimes(1);
  });

  it("marks the password invalid only for a password refusal, until it changes", async () => {
    const user = userEvent.setup();
    const detail = "Include at least one capital letter.";
    state.updateAdminUser
      .mockRejectedValueOnce(problem("conflict", 409, "The account changed."))
      .mockRejectedValueOnce(passwordRefusal(detail));
    mount();
    await user.click(screen.getByRole("button", { name: "Set a password" }));
    const dialog = await screen.findByRole("dialog");
    const input = within(dialog).getByLabelText("New password");
    const send = () => user.click(within(dialog).getByRole("button", { name: "Set password" }));

    await user.type(input, "short");
    await send();
    expect(input).toHaveAttribute("aria-invalid", "true");
    expect(input).toHaveAccessibleDescription(
      expect.stringContaining("Use at least 8 characters."),
    );
    await user.type(input, "er");
    expect(input).not.toHaveAttribute("aria-invalid");
    // The refusal's alert goes with it.
    expect(within(dialog).queryByRole("alert")).not.toBeInTheDocument();

    await user.type(input, " still");
    await send();
    expect(await within(dialog).findByRole("alert")).toBeInTheDocument();
    expect(input).not.toHaveAttribute("aria-invalid");
    // An error that isn't about the password stays while it is edited.
    await user.type(input, "!");
    expect(within(dialog).getByRole("alert")).toHaveTextContent("The account changed.");
    await user.type(input, "{Backspace}");

    await send();
    await waitFor(() => expect(input).toHaveAttribute("aria-invalid", "true"));
    expect(input).toHaveAccessibleDescription(expect.stringContaining(detail));
    // Undoing the edit does not bring the refusal back.
    await user.type(input, "x");
    await user.type(input, "{Backspace}");
    expect(input).not.toHaveAttribute("aria-invalid");
  });

  it("leaves a password edited while saving unmarked when the server refuses the sent one", async () => {
    const user = userEvent.setup();
    let refuse: (err: unknown) => void = () => {};
    state.updateAdminUser.mockImplementationOnce(
      () => new Promise((_, reject) => (refuse = reject)),
    );
    mount();
    await user.click(screen.getByRole("button", { name: "Set a password" }));
    const dialog = await screen.findByRole("dialog");
    const input = within(dialog).getByLabelText("New password");
    await user.type(input, "long enough");
    await user.click(within(dialog).getByRole("button", { name: "Set password" }));
    await waitFor(() => expect(state.updateAdminUser).toHaveBeenCalled());
    await user.type(input, "!");
    refuse(passwordRefusal("Too weak."));

    expect(await within(dialog).findByRole("alert")).toHaveTextContent("Too weak.");
    expect(input).not.toHaveAttribute("aria-invalid");
  });

  it("lets the owner make an admin break-glass", async () => {
    const user = userEvent.setup();
    mount({ ...USER, role: "admin", password_login: true });
    const toggle = await screen.findByRole("switch", { name: "Break-glass account" });
    expect(toggle).not.toBeChecked();
    await user.click(toggle);
    await waitFor(() => expect(state.updateAdminUser).toHaveBeenCalledTimes(1));
    expect(state.getAdminUser).toHaveBeenCalledWith(7, expect.anything());
    expect(state.updateAdminUser.mock.calls[0]![1]).toEqual({ break_glass: true });
    const status = await screen.findByText("alice is a break-glass account.");
    await waitFor(() => expect(document.activeElement).toBe(status));
  });

  it("keeps break-glass read-only for anyone but the owner", async () => {
    mount({ ...USER, role: "admin", break_glass: true }, { viewerIsOwner: false });
    expect(await screen.findByRole("switch", { name: "Break-glass account" })).toBeDisabled();
    expect(screen.getByText("Only the server owner can change this.")).toBeInTheDocument();
    expect(screen.getByText(/can't act as break-glass/)).toBeInTheDocument();
  });
});
