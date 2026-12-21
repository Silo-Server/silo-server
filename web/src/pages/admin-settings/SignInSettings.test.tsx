// @vitest-environment jsdom
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import type { AdminUser, PluginInstallation } from "@/api/types";
import { v2, V2ProblemError } from "@/api/v2/request";
import { breakGlassRequiredText } from "@/lib/externalSignInAdmin";

import SignInSettings from "./SignInSettings";

const state = vi.hoisted(() => ({
  loadError: false,
  retryLoad: vi.fn(),
  keys: [] as string[],
  values: {} as Record<string, string>,
  dirty: new Set<string>(),
  setValue: vi.fn(),
  save: vi.fn(),
  discard: vi.fn(),
  installations: undefined as unknown,
  installationsLoading: false,
  installationsError: false,
  users: undefined as unknown,
  copy: vi.fn(),
}));

vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: (options: { keys: string[] }) => {
    state.keys = options.keys;
    return {
      isLoading: false,
      loadError: state.loadError,
      loaded: !state.loadError,
      retryLoad: state.retryLoad,
      getValue: (key: string) => state.values[key] ?? "",
      getPersistedValue: (key: string) => state.values[key] ?? "",
      setValue: state.setValue,
      isDirty: (key: string) => state.dirty.has(key),
      dirtyCount: state.dirty.size,
      save: state.save,
      discard: state.discard,
      isSaving: false,
      envVar: () => undefined,
    };
  },
}));
vi.mock("@/hooks/queries/admin/plugins", () => ({
  useAdminPluginInstallations: () => ({
    data: state.installations,
    isLoading: state.installationsLoading,
    isError: state.installationsError,
  }),
}));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({ data: state.users }),
}));
vi.mock("@/lib/clipboard", () => ({ copyTextToClipboard: state.copy }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));

const STAMP = "2026-09-01T00:00:00.000Z";

function oidcInstallation(overrides: Partial<PluginInstallation> = {}): PluginInstallation {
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
    ...overrides,
  } as unknown as PluginInstallation;
}

function ldapInstallation(overrides: Partial<PluginInstallation> = {}): PluginInstallation {
  return {
    ...oidcInstallation(),
    id: 6,
    plugin_id: "silo.auth.ldap",
    capabilities: [
      {
        type: "auth_provider.v1",
        id: "ldap",
        display_name: "LDAP",
        metadata: { connection_test: true },
        sign_in_mode: "credentials",
      },
    ],
    presentation: { display_name: "LDAP Sign-in" },
    global_config_schema: [
      {
        key: "directory",
        title: "Directory",
        json_schema: "{}",
        required: false,
        admin_form: { fields: [{ key: "url", label: "Directory URL", control: "TEXT" }] },
      },
    ],
    global_configs: [],
    auth_bindings: [
      {
        capability_id: "ldap",
        enabled: false,
        display_order: 1,
        auto_provision: false,
        default_login: false,
        callback_url: "",
        post_logout_redirect_url: "",
        created_at: STAMP,
        updated_at: STAMP,
      },
    ],
    ...overrides,
  } as unknown as PluginInstallation;
}

function admin(overrides: Partial<AdminUser>): AdminUser {
  return {
    id: 1,
    username: "root",
    role: "admin",
    enabled: true,
    password_login: true,
    break_glass: false,
    ...overrides,
  } as AdminUser;
}

let capabilities: Record<string, unknown>;
let failures: Record<string, unknown>;
// Operations that answer only when the test resolves them.
let held: Record<string, Promise<unknown>>;
let testResult: unknown;
// Who loses sign-in when passwords go off, per group.
let localOff: Record<string, { items: unknown[]; total: number }>;
type LocalOffQuery = { group: string; email_auto_match: string; limit: number; cursor?: string };

// Totals a group's response reports instead of the current ones, to stand
// for a response answered at another moment than the other group's.
let staleTotals: Record<string, { email_match: number; admin_link: number; blocking?: number }>;
// Groups whose read fails while the others answer.
let failingGroups: string[];

/** One page of the fake read: the cursor is the index of the next row. */
function localOffPage(query: LocalOffQuery) {
  const group = localOff[query.group]!;
  const start = Number(query.cursor ?? 0);
  const end = start + query.limit;
  const more = end < group.items.length;
  return {
    items: group.items.slice(start, end),
    page: more ? { has_more: true, next_cursor: String(end) } : { has_more: false },
    email_auto_match: query.email_auto_match === "true",
    totals: staleTotals[query.group] ?? {
      email_match: localOff.email_match!.total,
      admin_link: localOff.admin_link!.total,
      // Only a test that sets the group answers it: a server whose accounts
      // hold no app keys answers 0, as main's own cases stand for.
      ...(localOff.blocking ? { blocking: localOff.blocking.total } : {}),
    },
  };
}

function account(id: number, reason = "email_match") {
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
// The server's restart registry, served to the page's useRestartKeys.
let restartKeys: { keys: string[]; prefixes: string[] };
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
  state.loadError = false;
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
  state.discard.mockReset();
  state.installations = [oidcInstallation(), ldapInstallation()];
  state.installationsLoading = false;
  state.installationsError = false;
  state.users = [admin({ id: 1, username: "root", break_glass: true })];
  state.copy.mockReset().mockResolvedValue(undefined);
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
  failures = {};
  held = {};
  restartKeys = { keys: [], prefixes: [] };
  testResult = {
    ok: false,
    callback_url: "https://silo.example.test/api/v2/auth/oauth/6/callback",
    steps: [
      { id: "discovery", label: "Discovery document reachable", ok: true, message: "Loaded" },
      { id: "client", label: "Client credentials accepted", ok: false, message: "invalid_client" },
    ],
  };
  localOff = { email_match: { items: [], total: 0 }, admin_link: { items: [], total: 0 } };
  staleTotals = {};
  failingGroups = [];
  calls.length = 0;
  vi.mocked(v2).mockImplementation(((
    op: string,
    options?: { body?: unknown; query?: LocalOffQuery },
  ) => {
    calls.push({ op, options });
    if (failures[op]) return Promise.reject(failures[op]);
    if (held[op]) return held[op];
    switch (op) {
      case "GET /api/v2/auth/external-sign-in/capabilities":
        return Promise.resolve(capabilities);
      case "GET /api/v2/admin/settings/restart-keys":
        return Promise.resolve(restartKeys);
      case "GET /api/v2/admin/sign-in/local-password-off/accounts":
        if (failingGroups.includes(options!.query!.group)) {
          return Promise.reject(problem("internal_error", 500));
        }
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
      case "POST /api/v2/admin/plugins/installations/{id}/auth-binding/test":
        return Promise.resolve(testResult);
    }
    return Promise.reject(new Error(`unexpected ${op}`));
  }) as never);
});

afterEach(() => {
  cleanup();
  localStorage.clear();
});

function mount() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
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

const providerChoice = (name: RegExp) => screen.getByRole("button", { name });

async function pick(user: ReturnType<typeof userEvent.setup>, name: RegExp) {
  await user.click(providerChoice(name));
}

/** An OpenID Connect install whose manifest lays its fields out in sections. */
function sectionedOidc(overrides: Partial<PluginInstallation> = {}): PluginInstallation {
  return oidcInstallation({
    global_config_schema: [
      {
        key: "connection",
        title: "Provider connection",
        description: "Where the provider is.",
        json_schema: "{}",
        required: true,
        admin_form: {
          fields: [
            { key: "issuer_url", label: "Issuer URL", control: "TEXT", required: true },
            { key: "client_secret", label: "Client secret", control: "PASSWORD", secret: true },
            { key: "provider_logout", label: "Sign out at the provider", control: "SWITCH" },
          ],
          sections: [
            {
              key: "client",
              title: "Connect to the provider",
              collapsible: false,
              collapsed_default: false,
              field_keys: ["issuer_url", "client_secret"],
            },
            {
              key: "logout",
              title: "Sign-out",
              collapsible: true,
              collapsed_default: true,
              field_keys: ["provider_logout"],
            },
          ],
        },
      },
      {
        key: "access",
        title: "Choose who can sign in",
        json_schema: "{}",
        required: false,
        admin_form: {
          fields: [{ key: "admin_groups", label: "Admin groups", control: "TEXTAREA" }],
        },
      },
      {
        key: "display_name",
        title: "Button label",
        json_schema: "{}",
        required: false,
        admin_form: {
          fields: [
            { key: "value", label: "Button label", control: "TEXT", placeholder: "Single sign-on" },
          ],
        },
      },
    ] as never,
    ...overrides,
  });
}

describe("SignInSettings provider choice", () => {
  it("offers to turn the provider off when None is picked", async () => {
    const user = userEvent.setup();
    mount();
    await pick(user, /^None/);
    await user.click(screen.getByRole("button", { name: "Turn off Single sign-on" }));
    const dialog = await screen.findByRole("alertdialog");
    await user.click(within(dialog).getByRole("button", { name: "Turn off" }));
    await waitFor(() =>
      expect(
        opCalls("PUT /api/v2/admin/plugins/installations/{id}/auth-binding")[0]?.options?.body,
      ).toMatchObject({ capability_id: "oidc", enabled: false }),
    );
  });
});

describe("SignInSettings turning a provider on and off", () => {
  it("turns a provider on and moves focus to the result", async () => {
    const user = userEvent.setup();
    state.installations = [
      oidcInstallation({
        auth_bindings: [
          {
            capability_id: "oidc",
            enabled: false,
            display_order: 3,
            auto_provision: false,
            default_login: false,
            callback_url: "https://silo.example.test/api/v2/auth/oauth/5/callback",
            post_logout_redirect_url: "https://silo.example.test/login",
            created_at: STAMP,
            updated_at: STAMP,
          },
        ],
      }),
    ];
    mount();
    await user.click(screen.getByRole("button", { name: "Turn on" }));
    await waitFor(() =>
      expect(opCalls("PUT /api/v2/admin/plugins/installations/{id}/auth-binding")).toHaveLength(1),
    );
    const call = opCalls("PUT /api/v2/admin/plugins/installations/{id}/auth-binding")[0]!;
    expect(call.options?.path).toEqual({ id: "5" });
    expect(call.options?.body).toEqual({
      capability_id: "oidc",
      enabled: true,
      display_order: 3,
      auto_provision: false,
      default_login: false,
    });
    const status = await screen.findByText(/Single sign-on is on/);
    await waitFor(() => expect(document.activeElement).toBe(status));
  });

  it("explains a second provider being refused", async () => {
    const user = userEvent.setup();
    state.installations = [ldapInstallation()];
    failures["PUT /api/v2/admin/plugins/installations/{id}/auth-binding"] = problem(
      "provider_already_enabled",
      409,
    );
    mount();
    await user.click(screen.getByRole("button", { name: "Turn on" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "Another sign-in provider is active",
    );
  });

  it("asks before turning the provider off", async () => {
    const user = userEvent.setup();
    mount();
    const oidc = providerPanel("OpenID Connect");
    await user.click(within(oidc).getByRole("button", { name: "Turn off" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(dialog).toHaveTextContent("won’t be able to sign in until you turn it back on");
    await user.click(within(dialog).getByRole("button", { name: "Turn off" }));
    await waitFor(() =>
      expect(
        opCalls("PUT /api/v2/admin/plugins/installations/{id}/auth-binding")[0]?.options?.body,
      ).toMatchObject({ capability_id: "oidc", enabled: false, auto_provision: true }),
    );
    // Without a saved button label, the capability's name stands in for it.
    expect(await screen.findByText(/Single sign-on is off/)).toBeInTheDocument();
  });

  it("won't turn the provider off while password sign-in is off", async () => {
    const user = userEvent.setup();
    state.values["auth.local_password_login"] = "false";
    mount();
    const oidc = providerPanel("OpenID Connect");
    await user.click(within(oidc).getByRole("button", { name: "Turn off" }));
    const dialog = await screen.findByRole("alertdialog");
    // The server refuses it (sign_in_provider_required); the page says why.
    expect(dialog).toHaveTextContent("Turn password sign-in back on first");
    expect(within(dialog).getByRole("button", { name: "Turn off" })).toBeDisabled();
    expect(opCalls("PUT /api/v2/admin/plugins/installations/{id}/auth-binding")).toHaveLength(0);
  });

  it("keeps Turn on off until required fields are saved", async () => {
    const user = userEvent.setup();
    state.installations = [
      sectionedOidc({
        global_configs: [],
        auth_bindings: [],
      }),
    ];
    mount();
    const oidc = providerPanel("OpenID Connect");
    expect(within(oidc).getByTestId("sign-in-provider-state")).toHaveTextContent("Needs setup");
    expect(within(oidc).getByText(/Needs setup: fill in Issuer URL and save/)).toBeTruthy();
    expect(within(oidc).getByRole("button", { name: "Turn on" })).toBeDisabled();
    await user.type(within(oidc).getByLabelText("Issuer URL"), "https://id.example.test");
    expect(within(oidc).getByText("Save your changes to turn it on.")).toBeInTheDocument();
  });
});

function tailscaleInstallation(overrides: Partial<PluginInstallation> = {}): PluginInstallation {
  return {
    ...oidcInstallation(),
    id: 9,
    plugin_id: "community.network-access.tailscale",
    capabilities: [
      { type: "network_access_provider.v1", id: "tailscale", display_name: "Tailscale" },
      {
        type: "auth_provider.v1",
        id: "tailscale",
        display_name: "Tailscale",
        metadata: { display_name: "Tailscale" },
        sign_in_mode: "network",
      },
    ],
    presentation: { display_name: "Tailscale" },
    global_config_schema: [],
    global_configs: [],
    auth_bindings: [],
    ...overrides,
  } as unknown as PluginInstallation;
}

describe("SignInSettings network sign-in", () => {
  it("turns it on at once, keeping account creation on by default", async () => {
    const user = userEvent.setup();
    state.installations = [oidcInstallation(), tailscaleInstallation()];
    mount();
    expect(screen.getByText("Network sign-in")).toBeInTheDocument();
    const toggle = screen.getByRole("switch", { name: "Sign in with Tailscale" });
    expect(toggle).not.toBeChecked();
    expect(
      within(screen.getByRole("group", { name: "Sign-in provider to show" })).queryByRole(
        "button",
        { name: /Tailscale/ },
      ),
    ).toBeNull();
    await user.click(toggle);
    await waitFor(() =>
      expect(opCalls("PUT /api/v2/admin/plugins/installations/{id}/auth-binding")).toHaveLength(1),
    );
    const call = opCalls("PUT /api/v2/admin/plugins/installations/{id}/auth-binding")[0]!;
    expect(call.options?.path).toEqual({ id: "9" });
    expect(call.options?.body).toEqual({
      capability_id: "tailscale",
      enabled: true,
      display_order: 1,
      auto_provision: true,
      default_login: false,
    });
  });
});

describe("SignInSettings guided setup", () => {
  it("offers a third-party OAuth plugin's callback without prescribing OIDC registration", async () => {
    const plugin = oidcInstallation({ plugin_id: "example.auth.stream" });
    state.installations = [
      {
        ...plugin,
        presentation: {
          ...plugin.presentation!,
          display_name: "Stream sign-in",
          summary: "Sign in with your Stream account.",
        },
      },
    ];
    mount();

    expect(providerChoice(/Stream sign-in/)).toHaveTextContent("Sign in with your Stream account.");
    const panel = within(providerPanel("Stream sign-in"));
    expect(panel.queryByText(/Register Silo at your provider/)).toBeNull();
    await userEvent.setup().click(panel.getByRole("button", { name: "Copy redirect URI" }));
    expect(state.copy).toHaveBeenCalledWith(
      "https://silo.example.test/api/v2/auth/oauth/5/callback",
    );
  });

  it("opens an Advanced section that holds a required field still missing", () => {
    const installation = sectionedOidc({ global_configs: [] });
    const connection = installation.global_config_schema[0]!;
    connection.admin_form!.fields[2]!.required = true;
    state.installations = [installation];
    mount();
    expect(
      within(providerPanel("OpenID Connect")).getByRole("switch", {
        name: "Sign out at the provider",
      }),
    ).toBeInTheDocument();
  });
});

describe("SignInSettings saving provider changes", () => {
  it("stages account creation on first sign-in until the page is saved", async () => {
    const user = userEvent.setup();
    mount();
    const oidc = providerPanel("OpenID Connect");
    const toggle = within(oidc).getByRole("switch", { name: "Create accounts on first sign-in" });
    expect(toggle).toBeChecked();
    await user.click(toggle);
    expect(opCalls("PUT /api/v2/admin/plugins/installations/{id}/auth-binding")).toHaveLength(0);
    expect(screen.getByText("1 unsaved change")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(
        opCalls("PUT /api/v2/admin/plugins/installations/{id}/auth-binding")[0]?.options?.body,
      ).toMatchObject({ enabled: true, auto_provision: false }),
    );
    // Only the provider changed, so the server settings are not saved.
    expect(state.save).not.toHaveBeenCalled();
  });

  it("shows an enabled OAuth binding waiting for its callback URL as pending", () => {
    const installation = oidcInstallation();
    installation.auth_bindings[0]!.callback_pending = true;
    installation.auth_bindings[0]!.callback_url = "";
    state.installations = [installation];

    mount();
    const oidc = providerPanel("OpenID Connect");
    expect(within(oidc).getByTestId("sign-in-provider-state")).toHaveTextContent("Pending");
    expect(
      within(oidc).queryByDisplayValue("https://silo.example.test/api/v2/auth/oauth/5/callback"),
    ).toBeNull();
  });

  it("preserves a managed provider binding and managed config while saving another field", async () => {
    const user = userEvent.setup();
    const installation = oidcInstallation();
    installation.capabilities[0]!.env_managed = ["enabled"];
    installation.env_managed = {
      config_fields: { connection: ["issuer_url", "client_secret"] },
      binding_fields: { oidc: ["enabled"] },
    };
    state.installations = [installation];

    mount();
    const oidc = providerPanel("OpenID Connect");
    expect(within(oidc).getByRole("button", { name: "Turn off" })).toBeDisabled();
    expect(within(oidc).getByLabelText("Issuer URL")).toBeDisabled();
    const secret = within(oidc).getByLabelText("Client secret");
    expect(secret).toBeDisabled();
    expect(secret).toHaveValue("");

    const providerLogout = within(oidc).getByRole("switch", { name: "Sign out at the provider" });
    await user.click(providerLogout);
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(
        opCalls("PUT /api/v2/admin/plugins/installations/{id}/config")[0]?.options?.body,
      ).toEqual({
        key: "connection",
        value: { provider_logout: true },
        clear_secrets: [],
      }),
    );
  });

  it("drops superseded edits and secret clears when the deployment takes and releases fields", async () => {
    const user = userEvent.setup();
    const installation = oidcInstallation();
    state.installations = [installation];
    const view = mount();
    const oidc = providerPanel("OpenID Connect");
    await user.type(within(oidc).getByLabelText("Issuer URL"), "/obsolete");
    await user.click(within(oidc).getByRole("button", { name: "Clear" }));
    await user.click(within(oidc).getByRole("switch", { name: "Sign out at the provider" }));

    const update = structuredClone(installation);
    update.global_configs[0]!.value = {
      ...update.global_configs[0]!.value,
      issuer_url: "https://new.example.test",
    };
    state.installations = [
      {
        ...update,
        env_managed: {
          binding_fields: {},
          config_fields: { connection: ["issuer_url", "client_secret"] },
        },
      },
    ];
    view.rerender(<SignInSettings />);
    state.installations = [update];
    view.rerender(<SignInSettings />);
    expect(within(oidc).getByLabelText("Issuer URL")).toHaveValue("https://new.example.test");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(
        opCalls("PUT /api/v2/admin/plugins/installations/{id}/config")[0]?.options?.body,
      ).toMatchObject({
        value: { issuer_url: "https://new.example.test", provider_logout: true },
        clear_secrets: [],
      }),
    );
  });

  it("saves fields made visible by a deployment update during an edit", async () => {
    const user = userEvent.setup();
    const installation = oidcInstallation();
    installation.global_config_schema[0]!.admin_form!.fields[0]!.show_when = [
      { field: "provider_logout", equals: ["true"] },
    ];
    installation.env_managed = {
      binding_fields: {},
      config_fields: { connection: ["provider_logout"] },
    };
    state.installations = [installation];
    const view = mount();
    const oidc = providerPanel("OpenID Connect");
    expect(within(oidc).queryByLabelText("Issuer URL")).toBeNull();
    await user.type(within(oidc).getByLabelText("Client secret"), "new-secret");

    const updated = structuredClone(installation);
    updated.global_configs[0]!.value = {
      ...updated.global_configs[0]!.value,
      provider_logout: true,
    };
    state.installations = [updated];
    view.rerender(<SignInSettings />);
    const issuer = within(oidc).getByLabelText("Issuer URL");
    await user.clear(issuer);
    await user.type(issuer, "https://updated.example.test");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(
        opCalls("PUT /api/v2/admin/plugins/installations/{id}/config")[0]?.options?.body,
      ).toMatchObject({
        value: { issuer_url: "https://updated.example.test", client_secret: "new-secret" },
      }),
    );
  });

  it("saves edited configuration from the save bar, then the server settings", async () => {
    const user = userEvent.setup();
    state.dirty = new Set(["auth.email_auto_match"]);
    mount();
    const oidc = providerPanel("OpenID Connect");
    const issuer = within(oidc).getByLabelText("Issuer URL");
    await user.clear(issuer);
    await user.type(issuer, "https://id.example.test/new");
    expect(screen.getByText("2 unsaved changes")).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(state.save).toHaveBeenCalledTimes(1));
    const saves = opCalls("PUT /api/v2/admin/plugins/installations/{id}/config");
    expect(saves).toHaveLength(1);
    expect(saves[0]?.options?.body).toMatchObject({
      key: "connection",
      value: expect.objectContaining({ issuer_url: "https://id.example.test/new" }),
      clear_secrets: [],
    });
  });

  it("stops at a provider save that fails and says which provider", async () => {
    const user = userEvent.setup();
    state.dirty = new Set(["auth.email_auto_match"]);
    failures["PUT /api/v2/admin/plugins/installations/{id}/config"] = problem(
      "validation_failed",
      422,
      "issuer_url must use https",
    );
    mount();
    const oidc = providerPanel("OpenID Connect");
    await user.type(within(oidc).getByLabelText("Issuer URL"), "x");
    await user.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByRole("alert")).toHaveTextContent(
      "OpenID Connect Sign-in: issuer_url must use https",
    );
    expect(state.save).not.toHaveBeenCalled();
    expect(screen.getByText("2 unsaved changes")).toBeInTheDocument();
  });

  it("keeps an edit made while its entry was saving", async () => {
    const user = userEvent.setup();
    let finish: (value?: unknown) => void = () => {};
    held["PUT /api/v2/admin/plugins/installations/{id}/config"] = new Promise((resolve) => {
      finish = resolve;
    });
    mount();
    const oidc = providerPanel("OpenID Connect");
    const issuer = within(oidc).getByLabelText("Issuer URL");
    await user.type(issuer, "/a");
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() =>
      expect(opCalls("PUT /api/v2/admin/plugins/installations/{id}/config")).toHaveLength(1),
    );
    expect(within(oidc).getByRole("button", { name: "Turn off" })).toBeDisabled();
    await user.type(issuer, "b");
    finish();
    await waitFor(() => expect(screen.getByRole("button", { name: "Save" })).toBeEnabled());
    expect(within(oidc).getByRole("button", { name: "Turn off" })).toBeEnabled();
    expect(issuer).toHaveValue("https://id.example.test/realms/silo/ab");
    expect(screen.getByText("1 unsaved change")).toBeInTheDocument();
  });

  it("holds the save while a provider is being turned off", async () => {
    const user = userEvent.setup();
    let finish: (value?: unknown) => void = () => {};
    held["PUT /api/v2/admin/plugins/installations/{id}/auth-binding"] = new Promise((resolve) => {
      finish = resolve;
    });
    mount();
    const oidc = providerPanel("OpenID Connect");
    await user.click(
      within(oidc).getByRole("switch", { name: "Create accounts on first sign-in" }),
    );
    await user.click(within(oidc).getByRole("button", { name: "Turn off" }));
    const dialog = await screen.findByRole("alertdialog");
    await user.click(within(dialog).getByRole("button", { name: "Turn off" }));
    await waitFor(() => expect(screen.getByRole("button", { name: "Save" })).toBeDisabled());
    finish();
    await waitFor(() => expect(screen.getByRole("button", { name: "Save" })).toBeEnabled());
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

  it("discards staged provider edits with the server settings", async () => {
    const user = userEvent.setup();
    mount();
    const oidc = providerPanel("OpenID Connect");
    const issuer = within(oidc).getByLabelText("Issuer URL");
    await user.type(issuer, "/extra");
    await user.click(screen.getByRole("button", { name: "Discard" }));
    expect(issuer).toHaveValue("https://id.example.test/realms/silo");
    expect(state.discard).toHaveBeenCalled();
    expect(screen.queryByText(/unsaved change/)).toBeNull();
  });
});

describe("SignInSettings connection test", () => {
  it("runs the connection test and lists every step", async () => {
    const user = userEvent.setup();
    mount();
    const oidc = providerPanel("OpenID Connect");
    await user.click(await within(oidc).findByRole("button", { name: "Test connection" }));
    const result = await within(oidc).findByTestId("sign-in-test-result");
    expect(result).toHaveTextContent("1 of 2 checks failed.");
    const steps = within(result).getAllByRole("listitem");
    expect(steps[0]).toHaveTextContent("Discovery document reachable: passed");
    expect(steps[1]).toHaveTextContent("Client credentials accepted: failed");
    expect(steps[1]).toHaveTextContent("invalid_client");
    const call = opCalls("POST /api/v2/admin/plugins/installations/{id}/auth-binding/test")[0]!;
    expect(call.options?.body).toEqual({ capability_id: "oidc", config: [] });
    await waitFor(() => expect(document.activeElement).toBe(within(result).getByRole("heading")));
  });

  it("tests staged configuration without saving it", async () => {
    const user = userEvent.setup();
    testResult = { ok: true, callback_url: "", steps: [] };
    mount();
    const oidc = providerPanel("OpenID Connect");
    const issuer = within(oidc).getByLabelText("Issuer URL");
    await user.clear(issuer);
    await user.type(issuer, "https://id.example.test/new");
    expect(
      within(oidc).getByText(/Tests your current settings, including unsaved changes/),
    ).toBeInTheDocument();
    await user.click(await within(oidc).findByRole("button", { name: "Test connection" }));
    expect(await within(oidc).findByText("Every check passed.")).toBeInTheDocument();
    const call = opCalls("POST /api/v2/admin/plugins/installations/{id}/auth-binding/test")[0]!;
    expect(call.options?.body).toMatchObject({
      capability_id: "oidc",
      config: [
        {
          key: "connection",
          value: expect.objectContaining({ issuer_url: "https://id.example.test/new" }),
          clear_secrets: [],
        },
      ],
    });
    expect(opCalls("PUT /api/v2/admin/plugins/installations/{id}/config")).toHaveLength(0);
  });

  it("asks for the test's look-up user in the test and never saves it", async () => {
    const user = userEvent.setup();
    testResult = { ok: true, callback_url: "", steps: [] };
    state.installations = [
      ldapInstallation({
        capabilities: [
          {
            type: "auth_provider.v1",
            id: "ldap",
            display_name: "LDAP",
            metadata: {
              connection_test: true,
              connection_test_username_field: "users.test_username",
            },
            sign_in_mode: "credentials",
          },
        ] as never,
        global_config_schema: [
          {
            key: "users",
            title: "Find people",
            json_schema: "{}",
            required: false,
            admin_form: {
              fields: [
                { key: "base_dn", label: "User search base DN", control: "TEXT" },
                { key: "test_username", label: "Test username", control: "TEXT" },
              ],
            },
          },
        ] as never,
        global_configs: [{ key: "users", value: { base_dn: "ou=people,dc=example,dc=test" } }],
      }),
    ];
    mount();
    const ldap = providerPanel("LDAP");
    expect(within(ldap).queryByLabelText("Test username")).toBeNull();
    await user.type(await within(ldap).findByLabelText("Look up a user (optional)"), "nora");
    expect(screen.queryByText(/unsaved change/)).toBeNull();
    await user.click(within(ldap).getByRole("button", { name: "Test connection" }));
    await within(ldap).findByText("Every check passed.");
    const call = opCalls("POST /api/v2/admin/plugins/installations/{id}/auth-binding/test")[0]!;
    expect(call.options?.body).toMatchObject({
      capability_id: "ldap",
      config: [
        {
          key: "users",
          value: { base_dn: "ou=people,dc=example,dc=test", test_username: "nora" },
        },
      ],
    });
  });

  it("shows why a connection test could not run", async () => {
    const user = userEvent.setup();
    failures["POST /api/v2/admin/plugins/installations/{id}/auth-binding/test"] = problem(
      "conflict",
      409,
      "Enable the plugin before testing its connection.",
    );
    mount();
    const oidc = providerPanel("OpenID Connect");
    await user.click(await within(oidc).findByRole("button", { name: "Test connection" }));
    const alert = await within(oidc).findByRole("alert");
    expect(alert).toHaveTextContent("Enable the plugin before testing its connection.");
    await waitFor(() => expect(document.activeElement).toBe(alert));
  });

  it("hides the test when the server or the plugin does not offer it", async () => {
    capabilities = { ...capabilities, connection_test: false };
    mount();
    await waitFor(() =>
      expect(opCalls("GET /api/v2/auth/external-sign-in/capabilities")).toHaveLength(1),
    );
    expect(screen.queryByRole("button", { name: "Test connection" })).toBeNull();
  });
});

describe("SignInSettings password sign-in", () => {
  it("refuses to turn password sign-in off without a break-glass admin", async () => {
    const user = userEvent.setup();
    state.users = [admin({ break_glass: false })];
    mount();
    expect(screen.getByText(/No break-glass admins yet/)).toBeInTheDocument();
    await user.click(screen.getByRole("switch", { name: "Allow password sign-in" }));
    expect(state.setValue).not.toHaveBeenCalled();
    const alert = screen.getByRole("alert");
    expect(alert).toHaveTextContent("Password sign-in can’t be turned off yet");
    await waitFor(() => expect(document.activeElement).toBe(alert));
  });

  it("refuses to turn password sign-in off while no provider is on", async () => {
    const user = userEvent.setup();
    state.installations = [ldapInstallation()];
    mount();
    await user.click(screen.getByRole("switch", { name: "Allow password sign-in" }));
    expect(state.setValue).not.toHaveBeenCalled();
    expect(screen.getByRole("alert")).toHaveTextContent("Turn on a sign-in provider first");
  });

  it("does not count a network sign-in as the provider that is on", async () => {
    const user = userEvent.setup();
    state.installations = [
      ldapInstallation(),
      tailscaleInstallation({
        auth_bindings: [
          {
            capability_id: "tailscale",
            enabled: true,
            display_order: 1,
            auto_provision: true,
            default_login: false,
            created_at: STAMP,
            updated_at: STAMP,
          },
        ],
      }),
    ];
    mount();
    await user.click(screen.getByRole("switch", { name: "Allow password sign-in" }));
    expect(state.setValue).not.toHaveBeenCalled();
    expect(screen.getByRole("alert")).toHaveTextContent("Turn on a sign-in provider first");
  });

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

  it("says when nobody loses sign-in and still asks", async () => {
    const user = userEvent.setup();
    mount();
    await user.click(screen.getByRole("switch", { name: "Allow password sign-in" }));
    const dialog = await screen.findByRole("alertdialog");
    expect(
      await within(dialog).findByText("Every account can still sign in after this."),
    ).toBeInTheDocument();
    expect(state.setValue).not.toHaveBeenCalled();
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    expect(state.setValue).not.toHaveBeenCalled();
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

  it("turns password sign-in back on without asking", async () => {
    const user = userEvent.setup();
    state.values["auth.local_password_login"] = "false";
    mount();
    await user.click(screen.getByRole("switch", { name: "Allow password sign-in" }));
    expect(state.setValue).toHaveBeenCalledWith("auth.local_password_login", "true");
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  it("explains the server refusing the save for want of a break-glass admin", async () => {
    const user = userEvent.setup();
    state.values["auth.local_password_login"] = "false";
    state.dirty = new Set(["auth.local_password_login"]);
    state.save.mockRejectedValue(problem("break_glass_required", 409));
    mount();
    await user.click(screen.getByRole("button", { name: "Save" }));
    await confirmOff(user);
    expect(await screen.findByRole("alert")).toHaveTextContent(breakGlassRequiredText());
  });

  it("shows the server's text when it refuses the save for want of a provider", async () => {
    const user = userEvent.setup();
    state.values["auth.local_password_login"] = "false";
    state.dirty = new Set(["auth.local_password_login"]);
    const refusal = problem("sign_in_provider_required", 409, "No provider people can use");
    state.save.mockRejectedValue(refusal);
    mount();
    await user.click(screen.getByRole("button", { name: "Save" }));
    await confirmOff(user);
    expect(await screen.findByRole("alert")).toHaveTextContent(refusal.message);
  });

  it("refuses to turn password sign-in off while OpenID Connect has no public URL", async () => {
    const user = userEvent.setup();
    state.values["server.public_url"] = "";
    mount();
    await user.click(passwordSwitch());
    expect(screen.queryByRole("alertdialog")).toBeNull();
    expect(screen.getByRole("alert")).toHaveTextContent("Set the server's public URL first");
  });

  it("pages through a group with Show more and keeps the count in the heading", async () => {
    const user = userEvent.setup();
    localOff.email_match = { items: Array.from({ length: 8 }, (_, i) => account(i + 1)), total: 8 };
    mount();
    await user.click(passwordSwitch());
    const dialog = await screen.findByRole("alertdialog");
    const group = await within(dialog).findByRole("region", {
      name: "8 accounts connect by email",
    });
    expect(within(group).getAllByRole("listitem")).toHaveLength(5);
    await user.click(within(group).getByRole("button", { name: "Show 3 more" }));
    await waitFor(() => expect(within(group).getAllByRole("listitem")).toHaveLength(8));
    expect(within(group).queryByRole("button", { name: /Show/ })).toBeNull();
    expect(group).toHaveTextContent("person8");
    expect(
      opCalls("GET /api/v2/admin/sign-in/local-password-off/accounts").map(
        (call) => (call.options as { query?: LocalOffQuery }).query?.cursor,
      ),
    ).toContain("5");
    expect(within(dialog).getByRole("button", { name: "Turn off password sign-in" })).toBeEnabled();
  });

  it("keeps Show more while the read has more, even when the first count is short", async () => {
    const user = userEvent.setup();
    // The first page counted five; three accounts were added before the next.
    localOff.email_match = { items: Array.from({ length: 8 }, (_, i) => account(i + 1)), total: 5 };
    mount();
    await user.click(passwordSwitch());
    const dialog = await screen.findByRole("alertdialog");
    const group = await within(dialog).findByRole("region", {
      name: "5 accounts connect by email",
    });
    expect(within(group).getAllByRole("listitem")).toHaveLength(5);
    localOff.email_match.total = 8;
    await user.click(within(group).getByRole("button", { name: "Show more" }));
    await waitFor(() => expect(within(group).getAllByRole("listitem")).toHaveLength(8));
    expect(within(group).queryByRole("button", { name: /Show/ })).toBeNull();
    // The heading counts from the newest page, as the list does.
    expect(group).toHaveAccessibleName("8 accounts connect by email");
  });

  it("returns focus to the switch when the confirmation is cancelled", async () => {
    const user = userEvent.setup();
    mount();
    await user.click(passwordSwitch());
    const dialog = await screen.findByRole("alertdialog");
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(document.activeElement).toBe(passwordSwitch()));
  });

  it("still lets the owner confirm when the list can't load", async () => {
    const user = userEvent.setup();
    failures["GET /api/v2/admin/sign-in/local-password-off/accounts"] = problem(
      "internal_error",
      500,
    );
    mount();
    await user.click(passwordSwitch());
    const dialog = await screen.findByRole("alertdialog");
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      "Couldn't check which accounts this affects",
    );
    await user.click(within(dialog).getByRole("button", { name: "Turn off password sign-in" }));
    expect(state.setValue).toHaveBeenCalledWith("auth.local_password_login", "false");
  });

  it("takes each group's count from its own response", async () => {
    const user = userEvent.setup();
    // The email-match response saw nobody; the admin-link one, a moment
    // later, sees an account.
    localOff.admin_link = { items: [account(60, "administrator")], total: 1 };
    staleTotals = { email_match: { email_match: 0, admin_link: 0 } };
    mount();
    await user.click(passwordSwitch());
    const dialog = await screen.findByRole("alertdialog");
    expect(
      await within(dialog).findByRole("region", {
        name: "1 account can't sign in until an admin links it",
      }),
    ).toHaveTextContent("person60");
    expect(within(dialog).queryByText("Every account can still sign in after this.")).toBeNull();
  });

  it("reads the blocking list when only one group's response counts a blocking account", async () => {
    const user = userEvent.setup();
    // The admin-link response saw no blocking account; the email-match one,
    // answered at another moment, sees one.
    localOff.blocking = { items: [account(7, "keys_only")], total: 1 };
    staleTotals = { admin_link: { email_match: 0, admin_link: 0, blocking: 0 } };
    mount();
    await user.click(passwordSwitch());
    const dialog = await screen.findByRole("alertdialog");
    expect(await within(dialog).findByText("Only app keys would sign it in")).toBeInTheDocument();
    expect(
      opCalls("GET /api/v2/admin/sign-in/local-password-off/accounts").map(
        (call) => (call.options as { query: LocalOffQuery }).query.group,
      ),
    ).toContain("blocking");
    expect(
      within(dialog).getByRole("button", { name: "Turn off password sign-in" }),
    ).toBeDisabled();
  });

  it("lets the owner confirm when the blocking list fails after one group counted a blocking account", async () => {
    const user = userEvent.setup();
    // The email-match response counted an account that blocked; it was
    // unblocked before the admin-link response, and the blocking read fails.
    localOff.blocking = { items: [], total: 0 };
    staleTotals = { email_match: { email_match: 0, admin_link: 0, blocking: 1 } };
    failingGroups = ["blocking"];
    mount();
    await user.click(passwordSwitch());
    const dialog = await screen.findByRole("alertdialog");
    expect(await within(dialog).findByRole("alert")).toHaveTextContent(
      "Couldn't check which accounts this affects",
    );
    await user.click(within(dialog).getByRole("button", { name: "Turn off password sign-in" }));
    expect(state.setValue).toHaveBeenCalledWith("auth.local_password_login", "false");
  });

  it("does not confirm against the previous answer when reopened", async () => {
    const user = userEvent.setup();
    mount();
    await user.click(passwordSwitch());
    let dialog = await screen.findByRole("alertdialog");
    await within(dialog).findByText("Every account can still sign in after this.");
    await user.click(within(dialog).getByRole("button", { name: "Cancel" }));

    // An account became affected; its answer is still on the way.
    localOff.admin_link = { items: [account(30, "administrator")], total: 1 };
    let answer!: () => void;
    held["GET /api/v2/admin/sign-in/local-password-off/accounts"] = new Promise((resolve) => {
      answer = () =>
        resolve(localOffPage({ group: "admin_link", email_auto_match: "false", limit: 5 }));
    });
    await user.click(passwordSwitch());
    dialog = await screen.findByRole("alertdialog");
    const confirm = within(dialog).getByRole("button", { name: "Turn off password sign-in" });
    expect(confirm).toBeDisabled();
    expect(within(dialog).queryByText("Every account can still sign in after this.")).toBeNull();
    answer();
    expect(
      await within(dialog).findByRole("region", {
        name: "1 account can't sign in until an admin links it",
      }),
    ).toBeInTheDocument();
    expect(confirm).toBeEnabled();
  });

  it.each([
    [
      "a list",
      () => {
        localOff.admin_link = { items: [account(50, "administrator")], total: 1 };
      },
      "person50",
    ],
    [
      // The first opening's cached count would keep confirm disabled behind
      // the load failure, with nothing shown blocking it.
      "a blocking account",
      () => {
        localOff.blocking = { items: [account(51, "keys_only")], total: 1 };
      },
      "Only app keys would sign it in",
    ],
  ])(
    "shows a failed reload as a load failure, not the cached answer (%s)",
    async (_name, seed, cached) => {
      const user = userEvent.setup();
      seed();
      mount();
      await user.click(passwordSwitch());
      let dialog = await screen.findByRole("alertdialog");
      await within(dialog).findByText(cached);
      await user.click(within(dialog).getByRole("button", { name: "Cancel" }));

      failures["GET /api/v2/admin/sign-in/local-password-off/accounts"] = problem(
        "internal_error",
        500,
      );
      await user.click(passwordSwitch());
      dialog = await screen.findByRole("alertdialog");
      expect(await within(dialog).findByRole("alert")).toHaveTextContent(
        "Couldn't check which accounts this affects",
      );
      expect(within(dialog).queryByText(cached)).toBeNull();
      await user.click(within(dialog).getByRole("button", { name: "Turn off password sign-in" }));
      expect(state.setValue).toHaveBeenCalledWith("auth.local_password_login", "false");
    },
  );

  it("keeps the shown accounts when Show more fails, and retries", async () => {
    const user = userEvent.setup();
    localOff.email_match = { items: Array.from({ length: 8 }, (_, i) => account(i + 1)), total: 8 };
    mount();
    await user.click(passwordSwitch());
    const dialog = await screen.findByRole("alertdialog");
    const group = await within(dialog).findByRole("region", {
      name: "8 accounts connect by email",
    });
    failures["GET /api/v2/admin/sign-in/local-password-off/accounts"] = problem(
      "internal_error",
      500,
    );
    await user.click(within(group).getByRole("button", { name: "Show 3 more" }));
    expect(await within(group).findByRole("alert")).toHaveTextContent(
      "Couldn't load more accounts",
    );
    expect(within(group).getAllByRole("listitem")).toHaveLength(5);
    expect(within(dialog).queryByText(/Couldn't check which accounts/)).toBeNull();

    delete failures["GET /api/v2/admin/sign-in/local-password-off/accounts"];
    await user.click(within(group).getByRole("button", { name: "Show 3 more" }));
    await waitFor(() => expect(within(group).getAllByRole("listitem")).toHaveLength(8));
    expect(within(group).queryByRole("alert")).toBeNull();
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

  it("saves at once when nothing changed since the confirmation", async () => {
    const user = userEvent.setup();
    mount();
    await user.click(passwordSwitch());
    await confirmOff(user);
    await user.click(screen.getByRole("button", { name: "Save" }));
    await waitFor(() => expect(state.save).toHaveBeenCalledTimes(1));
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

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

  it("asks again when account creation changed, and warns with the staged value", async () => {
    const user = userEvent.setup();
    localOff.admin_link = { items: [account(40, "administrator")], total: 1 };
    await confirmThenSave(user, async () => {
      const oidc = providerPanel("OpenID Connect");
      await user.click(
        within(oidc).getByRole("switch", { name: "Create accounts on first sign-in" }),
      );
    });
  });

  it("asks again when the active provider changed", async () => {
    const user = userEvent.setup();
    await confirmThenSave(user, () => {
      const on = (installation: PluginInstallation, enabled: boolean) =>
        ({
          ...installation,
          auth_bindings: installation.auth_bindings!.map((binding) => ({ ...binding, enabled })),
        }) as PluginInstallation;
      state.installations = [on(oidcInstallation(), false), on(ldapInstallation(), true)];
    });
  });
});

describe("SignInSettings account matching", () => {
  it("keeps matching that is on even with no plugin installed", () => {
    state.installations = [];
    state.values["auth.email_auto_match"] = "true";
    mount();
    expect(screen.getByRole("switch", { name: "Match existing accounts by email" })).toBeChecked();
  });

  it("keeps matching while the installations are unknown", () => {
    state.installations = undefined;
    state.installationsError = true;
    mount();
    expect(screen.getByRole("switch", { name: "Match existing accounts by email" })).toBeVisible();
  });
});

describe("SignInSettings password rules", () => {
  it("edits the minimum length and the capital and special character rules", async () => {
    const user = userEvent.setup();
    state.values["auth.password_min_length"] = "8";
    state.values["auth.password_require_uppercase"] = "false";
    state.values["auth.password_require_special"] = "true";
    mount();
    expect(state.keys).toEqual(
      expect.arrayContaining([
        "auth.password_min_length",
        "auth.password_require_uppercase",
        "auth.password_require_special",
      ]),
    );

    const minimum = screen.getByLabelText("Minimum password length");
    expect(minimum).toHaveValue(8);
    await user.type(minimum, "2");
    expect(state.setValue).toHaveBeenLastCalledWith("auth.password_min_length", "82");

    expect(screen.getByRole("switch", { name: "Require a special character" })).toBeChecked();
    await user.click(screen.getByRole("switch", { name: "Require a capital letter" }));
    expect(state.setValue).toHaveBeenLastCalledWith("auth.password_require_uppercase", "true");
  });
});

it("offers a retry instead of assuming app sign-in is on after a settings failure", async () => {
  state.loadError = true;
  mount();
  expect(screen.queryByRole("switch", { name: "Sign in with the Silo app" })).toBeNull();
  await userEvent.setup().click(screen.getByRole("button", { name: "Retry" }));
  expect(state.retryLoad).toHaveBeenCalledOnce();
});
