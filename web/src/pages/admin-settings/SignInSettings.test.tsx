// @vitest-environment jsdom
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import type { AdminUser, PluginInstallation } from "@/api/types";
import { v2 } from "@/api/v2/request";

import SignInSettings from "./SignInSettings";

const state = vi.hoisted(() => ({
  values: {} as Record<string, string>,
  dirty: new Set<string>(),
  setValue: vi.fn(),
  save: vi.fn(),
}));

vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: () => {
    return {
      isLoading: false,
      loadError: false,
      loaded: true,
      retryLoad: vi.fn(),
      getValue: (key: string) => state.values[key] ?? "",
      getPersistedValue: (key: string) => state.values[key] ?? "",
      setValue: state.setValue,
      isDirty: (key: string) => state.dirty.has(key),
      dirtyCount: state.dirty.size,
      save: state.save,
      discard: vi.fn(),
      isSaving: false,
      envVar: () => undefined,
    };
  },
}));
vi.mock("@/hooks/queries/admin/plugins", () => ({
  useAdminPluginInstallations: () => ({
    data: installations,
    isLoading: false,
    isError: false,
  }),
}));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({ data: [ROOT] }),
}));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));

const STAMP = "2026-09-01T00:00:00.000Z";

function oidcInstallation(): PluginInstallation {
  return {
    id: 5,
    plugin_id: "silo.auth.oidc",
    version: "0.1.0",
    install_path: "/plugins/oidc",
    enabled: true,
    runtime: {},
    capabilities: [
      {
        type: "auth_provider.v1",
        id: "oidc",
        display_name: "Single sign-on",
        metadata: { connection_test: true },
        sign_in_mode: "oauth",
        callback_url: "https://silo.example.test/api/v2/auth/oauth/5/callback",
        post_logout_redirect_url: "https://silo.example.test/login",
      },
    ],
    presentation: { display_name: "OpenID Connect Sign-in" },
    global_config_schema: [
      {
        key: "connection",
        title: "Provider connection",
        json_schema: "{}",
        required: true,
        admin_form: {
          fields: [
            { key: "issuer_url", label: "Issuer URL", control: "TEXT" },
            { key: "client_secret", label: "Client secret", control: "PASSWORD", secret: true },
            { key: "provider_logout", label: "Sign out at the provider", control: "SWITCH" },
          ],
        },
      },
    ],
    global_configs: [
      {
        key: "connection",
        value: { issuer_url: "https://id.example.test/realms/silo", provider_logout: false },
        configured_secrets: ["client_secret"],
      },
    ],
    user_config_schema: [],
    routes: [],
    assets: [],
    auth_bindings: [
      {
        capability_id: "oidc",
        enabled: true,
        display_order: 3,
        auto_provision: true,
        default_login: false,
        callback_url: "https://silo.example.test/api/v2/auth/oauth/5/callback",
        post_logout_redirect_url: "https://silo.example.test/login",
        created_at: STAMP,
        updated_at: STAMP,
      },
    ],
    task_bindings: [],
    update_policy: "manual",
    source_kind: "silo",
    updates_paused: false,
  } as unknown as PluginInstallation;
}

const installations = [oidcInstallation()];

const ROOT = {
  id: 1,
  username: "root",
  role: "admin",
  enabled: true,
  password_login: true,
  break_glass: true,
} as AdminUser;

// Who loses sign-in when passwords go off, per group.
let localOff: Record<string, { items: unknown[]; total: number }>;
type LocalOffQuery = { group: string; email_auto_match: string; limit: number };

/** One group's answer, with both groups' totals. */
function localOffPage(query: LocalOffQuery) {
  return {
    items: localOff[query.group]!.items,
    page: { has_more: false },
    email_auto_match: query.email_auto_match === "true",
    totals: {
      email_match: localOff.email_match!.total,
      admin_link: localOff.admin_link!.total,
      ...(localOff.blocking ? { blocking: localOff.blocking.total } : {}),
    },
  };
}

function account(id: number, reason: string) {
  return {
    id: String(id),
    username: `person${id}`,
    email: `person${id}@example.test`,
    role: "user",
    is_owner: false,
    reason,
  };
}

const passwordSwitch = () => screen.getByRole("switch", { name: "Allow password sign-in" });
const calls: Array<{ op: string; options?: { body?: unknown; path?: unknown } }> = [];

beforeEach(() => {
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
  state.values = {
    "auth.local_password_login": "true",
    "auth.email_auto_match": "false",
    "auth.provider_recheck_interval": "12h",
    "auth.provider_recheck_outage_policy": "fail_open",
    "auth.access_token_expiry": "30m",
    "auth.refresh_token_expiry": "30d",
    "signup.enabled": "false",
    "password_reset.self_service_enabled": "false",
    "server.public_url": "https://silo.example.test",
  };
  state.dirty = new Set();
  state.setValue.mockReset();
  state.save.mockReset().mockResolvedValue(undefined);
  localOff = { email_match: { items: [], total: 0 }, admin_link: { items: [], total: 0 } };
  calls.length = 0;
  vi.mocked(v2).mockImplementation(((
    op: string,
    options?: { body?: unknown; query?: LocalOffQuery },
  ) => {
    calls.push({ op, options });
    switch (op) {
      case "GET /api/v2/auth/external-sign-in/capabilities":
        return Promise.resolve({
          available: true,
          identities: true,
          admin_identities: true,
          break_glass: true,
          connection_test: true,
          live_provider_changes: true,
          provider_recheck: true,
          revision: "r1",
          state: "available",
        });
      case "GET /api/v2/admin/settings/restart-keys":
        return Promise.resolve({ keys: [], prefixes: [] });
      case "GET /api/v2/admin/sign-in/local-password-off/accounts":
        return Promise.resolve(localOffPage(options!.query!));
      case "GET /api/v2/auth/providers":
        return Promise.resolve({
          items: [
            { id: "plugin:5:oidc", installation_id: "5", mode: "oauth", display_name: "SSO" },
          ],
          password_login: false,
        });
      case "PUT /api/v2/admin/plugins/installations/{id}/auth-binding":
      case "PUT /api/v2/admin/plugins/installations/{id}/config":
        return Promise.resolve(undefined);
    }
    return Promise.reject(new Error(`unexpected ${op}`));
  }) as never);
});

afterEach(() => {
  cleanup();
  localStorage.clear();
});

function mount(client = new QueryClient({ defaultOptions: { queries: { retry: false } } })) {
  return render(<SignInSettings />, {
    wrapper: ({ children }) => (
      <QueryClientProvider client={client}>
        <MemoryRouter>{children}</MemoryRouter>
      </QueryClientProvider>
    ),
  });
}

const opCalls = (op: string) => calls.filter((call) => call.op === op);
const providerPanel = (name: string) => screen.getByRole("region", { name }) as HTMLElement;

describe("SignInSettings saving provider changes", () => {
  it("drops completed and pending connection checks when the provider changes", async () => {
    const user = userEvent.setup();
    const client = new QueryClient();
    mount(client);
    const run = await screen.findByRole("button", { name: "Test connection" });
    const passed = { ok: true, steps: [], callback_url: "" };
    vi.mocked(v2).mockResolvedValueOnce(passed as never);
    await user.click(run);
    expect(await screen.findByText("Every check passed.")).toBeVisible();

    await user.click(screen.getByRole("switch", { name: "Create accounts on first sign-in" }));
    expect(screen.getByText("Every check passed.")).toBeVisible();

    const issuer = screen.getByLabelText("Issuer URL");
    await user.type(issuer, "a");
    expect(screen.queryByText("Every check passed.")).toBeNull();

    let finish!: () => void;
    const pending = new Promise<typeof passed>((resolve) => {
      finish = () => resolve(passed);
    });
    vi.mocked(v2).mockReturnValueOnce(pending as never);
    await user.click(run);
    expect(run).toBeDisabled();
    await user.type(issuer, "b");
    finish();
    await waitFor(() => expect(client.isMutating()).toBe(0));
    expect(screen.queryByText("Every check passed.")).toBeNull();
  });

  it("clears a saved secret only when asked", async () => {
    const user = userEvent.setup();
    mount();
    const oidc = providerPanel("OpenID Connect");
    expect(within(oidc).getByLabelText("Client secret")).toHaveAttribute(
      "placeholder",
      "Saved. Type to replace.",
    );
    await user.click(within(oidc).getByRole("button", { name: "Clear" }));
    expect(within(oidc).getByText("Will be cleared when you save.")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(
        opCalls("PUT /api/v2/admin/plugins/installations/{id}/config")[0]?.options?.body,
      ).toMatchObject({ key: "connection", clear_secrets: ["client_secret"] }),
    );
  });
});

describe("SignInSettings password sign-in", () => {
  it("names who loses sign-in and stages the change only on confirm", async () => {
    const user = userEvent.setup();
    state.values["auth.email_auto_match"] = "true";
    localOff = {
      email_match: {
        items: [
          {
            id: "12",
            username: "alice",
            email: "alice@example.test",
            role: "user",
            is_owner: false,
            reason: "email_match",
          },
        ],
        total: 7,
      },
      admin_link: {
        items: [
          {
            id: "2",
            username: "carol",
            email: "carol@example.test",
            role: "admin",
            is_owner: false,
            reason: "administrator",
          },
          {
            id: "9",
            username: "dave",
            email: "",
            role: "user",
            is_owner: false,
            reason: "no_email",
          },
        ],
        total: 2,
      },
    };
    mount();
    await user.click(screen.getByRole("switch", { name: "Allow password sign-in" }));
    const dialog = await screen.findByRole("alertdialog");
    const matched = await within(dialog).findByRole("region", {
      name: "7 accounts connect by email",
    });
    expect(matched).toHaveTextContent("alice");
    const unmatched = within(dialog).getByRole("region", {
      name: "2 accounts can't sign in until an admin links them",
    });
    expect(unmatched).toHaveTextContent("carol");
    expect(unmatched).toHaveTextContent("Admin");
    expect(unmatched).toHaveTextContent("No email");
    // The provider creates accounts, so the second group is warned.
    expect(unmatched).toHaveTextContent("a new, separate account");
    expect(dialog).toHaveTextContent("This doesn't sign anyone out");
    expect(dialog).toHaveTextContent("they can still approve new devices");
    for (const link of within(dialog).getAllByRole("link", { name: /Users/ })) {
      expect(link).toHaveAttribute("href", "/admin/users");
    }
    // The staged email matching value decides the grouping.
    expect(
      opCalls("GET /api/v2/admin/sign-in/local-password-off/accounts").map(
        (call) => (call.options as { query?: unknown }).query,
      ),
    ).toContainEqual({ group: "email_match", email_auto_match: "true", limit: 5 });
    expect(state.setValue).not.toHaveBeenCalled();

    await user.click(within(dialog).getByRole("button", { name: "Turn off password sign-in" }));
    expect(state.setValue).toHaveBeenCalledWith("auth.local_password_login", "false");
  });

  it("lists the accounts that block turning password sign-in off and won't confirm", async () => {
    const user = userEvent.setup();
    localOff = {
      email_match: { items: [], total: 0 },
      admin_link: { items: [], total: 0 },
      blocking: { items: [account(5, "keys_only"), account(6, "no_way_in")], total: 2 },
    };
    mount();
    await user.click(screen.getByRole("switch", { name: "Allow password sign-in" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(
      await within(dialog).findByText(
        "2 accounts would be left with only Silo app keys, or no way in",
      ),
    ).toBeInTheDocument();
    expect(within(dialog).getByText("Only app keys would sign it in")).toBeInTheDocument();
    expect(
      within(dialog).getByText(/You can still set a password for other accounts/),
    ).toBeInTheDocument();
    expect(within(dialog).getByText("Couldn't sign in at all")).toBeInTheDocument();
    // One way out for each: that person's page in Users, to link a provider
    // account. No password or sign-in link here: neither keeps them in.
    for (const id of [5, 6]) {
      expect(
        within(dialog).getByRole("link", { name: `Link a provider account for person${id}` }),
      ).toHaveAttribute("href", `/admin/users/${id}?tab=sign-in`);
    }
    expect(
      within(dialog).getByText(
        "Only break-glass administrators will be able to sign in with a password while password sign-in is off.",
      ),
    ).toBeInTheDocument();
    expect(
      within(dialog).queryByRole("button", { name: /sign-in link|set a password/i }),
    ).toBeNull();
    expect(
      within(dialog).queryByText("Every account can still sign in after this."),
    ).not.toBeInTheDocument();
    expect(
      within(dialog).getByRole("button", { name: "Turn off password sign-in" }),
    ).toBeDisabled();
    expect(
      opCalls("GET /api/v2/admin/sign-in/local-password-off/accounts").map(
        (call) => (call.options as { query: LocalOffQuery }).query.group,
      ),
    ).toContain("blocking");
  });
});

/** Confirms the open "Turn off password sign-in?" dialog. */
async function confirmOff(user: ReturnType<typeof userEvent.setup>) {
  const dialog = await screen.findByRole("alertdialog");
  const confirm = within(dialog).getByRole("button", { name: "Turn off password sign-in" });
  await waitFor(() => expect(confirm).toBeEnabled());
  await user.click(confirm);
}

describe("SignInSettings confirming with what will be saved", () => {
  // The form mock keeps what the page stages, as the real form does.
  beforeEach(() => {
    state.setValue.mockImplementation((key: string, value: string) => {
      state.values[key] = value;
      state.dirty.add(key);
    });
  });

  async function confirmThenSave(
    user: ReturnType<typeof userEvent.setup>,
    change: () => Promise<void> | void,
  ) {
    const view = mount();
    await user.click(passwordSwitch());
    await confirmOff(user);
    await change();
    view.rerender(<SignInSettings />);
    await user.click(screen.getByRole("button", { name: "Save" }));
    // The confirmation was made with other values, so it asks again first.
    expect(state.save).not.toHaveBeenCalled();
    await confirmOff(user);
    await waitFor(() => expect(state.save).toHaveBeenCalledTimes(1));
  }

  it("asks again when email matching changed", async () => {
    const user = userEvent.setup();
    await confirmThenSave(user, () => {
      state.values["auth.email_auto_match"] = "true";
      state.dirty.add("auth.email_auto_match");
    });
    // The second confirmation was answered with the staged value.
    expect(
      opCalls("GET /api/v2/admin/sign-in/local-password-off/accounts").map(
        (call) => (call.options as { query?: LocalOffQuery }).query?.email_auto_match,
      ),
    ).toContain("true");
  });

  it("asks before turning the provider off", async () => {
    const user = userEvent.setup();
    mount();
    const writes = () => opCalls("PUT /api/v2/admin/plugins/installations/{id}/auth-binding");
    const oidc = providerPanel("OpenID Connect");
    await user.click(within(oidc).getByRole("button", { name: "Turn off" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("won’t be able to sign in until you turn it back on");
    expect(writes()).toHaveLength(0);
    await user.click(within(dialog).getByRole("button", { name: "Turn off" }));
    await waitFor(() =>
      expect(writes()[0]?.options?.body).toMatchObject({ capability_id: "oidc", enabled: false }),
    );
  });
});
