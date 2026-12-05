import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { adminSubtitleListScope } from "@/api/v2/adminSubtitles";
import { render as renderDOM, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { MarkerProviderConfig, PluginInstallation } from "@/api/types";

import ProvidersSettings from "./ProvidersSettings";
import { fakeSettingsForm } from "./settingsForm.test-support";

const mocks = vi.hoisted(() => ({
  checkConnection: vi.fn(),
  toastError: vi.fn(),
  toastInfo: vi.fn(),
  toastSuccess: vi.fn(),
  updateProvider: vi.fn(),
  testProvider: vi.fn(),
  updateSettings: vi.fn(),
  updateMarkerProvider: vi.fn(),
  validateMarkerProvider: vi.fn(),
}));

function render(ui: React.ReactElement) {
  return renderDOM(<MemoryRouter>{ui}</MemoryRouter>);
}

function markerProvider(overrides: Partial<MarkerProviderConfig> = {}): MarkerProviderConfig {
  return {
    provider: "plugin:6:introdb",
    display_name: "TheIntroDB",
    source_type: "plugin",
    plugin_id: "silo.theintrodb",
    plugin_installation_id: "6",
    capability_id: "introdb",
    is_submitter: true,
    fetch_enabled: true,
    fetch_priority: 10,
    fetch_min_confidence: 0,
    contribute_enabled: false,
    contribute_auto_local: false,
    contribute_min_confidence: 0.95,
    default_contribute_enabled: false,
    ...overrides,
  };
}

let markerProviders: MarkerProviderConfig[] = [];
let pluginInstallations: Partial<PluginInstallation>[] | undefined = [];
let installationsError = false;
const refetchInstallations = vi.fn();

vi.mock("@/hooks/queries/admin/markers", () => ({
  useMarkerProviders: () => ({ data: { providers: markerProviders }, isLoading: false }),
  useUpdateMarkerProvider: () => ({ mutate: mocks.updateMarkerProvider, isPending: false }),
  useValidateMarkerProvider: () => ({ mutate: mocks.validateMarkerProvider, isPending: false }),
}));

vi.mock("@/hooks/queries/admin/plugins", () => ({
  useAdminPluginInstallations: () => ({
    data: pluginInstallations,
    isLoading: false,
    isError: installationsError,
    refetch: refetchInstallations,
  }),
}));

let sensitiveConfigured: string[] = ["mdblist.api_key"];
let settingsValues: Record<string, string> = {};
const setValueMock = vi.fn();

const useSettingsFormMock = vi.fn((_options?: { keys: string[] }) =>
  fakeSettingsForm(settingsValues, {
    setValue: setValueMock,
    sensitiveConfigured,
    buildConnectionCheckRequest: vi.fn(() => ({ values: {}, dirty_keys: [] })),
  }),
);

const reportUnsavedMock = vi.fn();
vi.mock("@/hooks/useUnsavedChanges", () => ({
  useReportUnsavedChanges: (dirty: boolean) => reportUnsavedMock(dirty),
}));

vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: (options: { keys: string[] }) => useSettingsFormMock(options),
}));

vi.mock("@/hooks/useRestartKeys", () => ({
  useRestartKeys: () => new Set<string>(),
}));

vi.mock("@/hooks/queries/admin/settings", () => ({
  useUpdateServerSettings: () => ({ mutateAsync: mocks.updateSettings, isPending: false }),
  useCheckAdminSettingsConnection: () => ({
    mutateAsync: mocks.checkConnection,
    isPending: false,
  }),
}));

vi.mock("@/hooks/queries/admin/subtitles", () => ({
  useSubtitleProviders: () => ({
    scope: adminSubtitleListScope(),
    data: {
      providers: [
        {
          provider_name: "subdl",
          enabled: false,
          has_api_key: false,
          has_credentials: false,
          updated_at: "",
        },
        {
          provider_name: "opensubtitles",
          enabled: true,
          has_api_key: false,
          has_credentials: true,
          updated_at: "",
        },
        {
          provider_name: "subsource",
          enabled: false,
          has_api_key: true,
          has_credentials: false,
          updated_at: "",
        },
      ],
    },
    isLoading: false,
  }),
  useUpdateSubtitleProvider: () => ({ mutate: mocks.updateProvider, isPending: false }),
  useTestSubtitleProvider: () => ({ mutate: mocks.testProvider, isPending: false }),
}));

vi.mock("sonner", () => ({
  toast: {
    error: mocks.toastError,
    info: mocks.toastInfo,
    success: mocks.toastSuccess,
  },
}));

afterEach(() => vi.unstubAllGlobals());
describe("ProvidersSettings", () => {
  beforeEach(() => {
    localStorage.clear();
    setAccessToken("admin");
    setProfileId("owner");
    setProfileToken(null);
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>().mockImplementation(async (input) => {
        const provider = String(input).split("/").pop();
        return new Response(
          JSON.stringify({
            provider_name: provider,
            enabled: provider === "opensubtitles",
            has_api_key: provider === "subsource",
            has_credentials: provider === "opensubtitles",
          }),
          { headers: { "Content-Type": "application/json", ETag: '"captured"' } },
        );
      }),
    );
    sensitiveConfigured = ["mdblist.api_key"];
    settingsValues = {};
    setValueMock.mockReset();
    markerProviders = [];
    pluginInstallations = [];
    installationsError = false;
    refetchInstallations.mockReset();
    for (const mock of Object.values(mocks)) mock.mockReset();
  });

  it("reports a credential draft to the unsaved-changes registry", async () => {
    const user = userEvent.setup();
    render(<ProvidersSettings />);
    reportUnsavedMock.mockClear();

    await user.click(
      within(screen.getByRole("group", { name: "OpenSubtitles" })).getByRole("button", {
        name: /Manage|Connect|Set up/,
      }),
    );
    await user.type(screen.getByLabelText(/Username/i), "user");

    // Tile drafts live outside useSettingsForm; the navigation guard and the
    // reload prompt only see them through this report.
    expect(reportUnsavedMock).toHaveBeenLastCalledWith(true);
  });

  it("retains subtitle draft after uncertain save and requires explicit reload", async () => {
    const user = userEvent.setup();
    mocks.updateProvider.mockImplementation((_vars, options) =>
      options.onError(new Error("lost response")),
    );
    render(<ProvidersSettings />);
    await user.click(
      within(screen.getByRole("group", { name: "SubDL" })).getByRole("button", { name: "Connect" }),
    );
    const panel = screen.getByRole("group", { name: "SubDL" });
    await user.type(within(panel).getByLabelText("API key"), "retained-secret");
    await user.click(within(panel).getByRole("button", { name: "Save" }));
    expect(mocks.updateProvider).toHaveBeenCalledWith(
      {
        editor: expect.objectContaining({
          etag: '"captured"',
          intent: expect.objectContaining({ provider: "subdl" }),
        }),
        // SubDL had no key, so its first one switches it on.
        config: { enabled: true, api_key: "retained-secret" },
      },
      expect.anything(),
    );
    expect(within(panel).getByLabelText("API key")).toHaveValue("retained-secret");
    expect(within(panel).getByText(/Save wasn’t confirmed/)).toBeInTheDocument();
    expect(within(panel).getByRole("button", { name: "Save" })).toBeDisabled();
    expect(mocks.updateProvider).toHaveBeenCalledTimes(1);
    await user.click(
      within(panel).getByRole("button", { name: "Reload saved settings (discard changes)" }),
    );
    await waitFor(() => expect(within(panel).getByRole("button", { name: "Save" })).toBeEnabled());
    expect(within(panel).getByLabelText("API key")).toHaveValue("");
    expect(globalThis.fetch).toHaveBeenCalledTimes(2);
  });

  it("switches a subtitle provider on with its first credentials", async () => {
    const user = userEvent.setup();
    render(<ProvidersSettings />);
    await user.click(
      within(screen.getByRole("group", { name: "SubDL" })).getByRole("button", { name: "Connect" }),
    );
    const panel = within(screen.getByRole("group", { name: "SubDL" }));
    await waitFor(() => expect(panel.getByRole("switch", { name: "Enable SubDL" })).toBeEnabled());
    expect(panel.getByRole("switch", { name: "Enable SubDL" })).not.toBeChecked();

    await user.type(panel.getByLabelText("API key"), "first-key");
    // The switch shows what Save will do before it does it.
    expect(panel.getByRole("switch", { name: "Enable SubDL" })).toBeChecked();
    await user.click(panel.getByRole("button", { name: "Save" }));

    expect(mocks.updateProvider).toHaveBeenCalledWith(
      expect.objectContaining({ config: { enabled: true, api_key: "first-key" } }),
      expect.anything(),
    );
  });

  it("shows the saved account after connecting OpenSubtitles and keeps the tile usable", async () => {
    let saved = false;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>().mockImplementation(
        async () =>
          new Response(
            JSON.stringify({
              provider_name: "opensubtitles",
              enabled: saved,
              has_api_key: false,
              has_credentials: saved,
            }),
            {
              headers: {
                "Content-Type": "application/json",
                ETag: saved ? '"after"' : '"before"',
              },
            },
          ),
      ),
    );
    mocks.updateProvider.mockImplementation((_vars, options) => {
      saved = true;
      options.onSuccess({
        saved_revision: "2",
        local_apply: "applied",
        local_applied_revision: "2",
      });
    });
    const user = userEvent.setup();
    render(<ProvidersSettings />);
    const panel = within(screen.getByRole("group", { name: "OpenSubtitles" }));
    await user.click(panel.getByRole("button", { name: /Manage|Connect/ }));
    await waitFor(() => expect(panel.getByLabelText("Username")).toBeEnabled());

    // A browser must not fill the admin's Silo login into the provider account.
    expect(panel.getByLabelText("Username")).toHaveAttribute("autocomplete", "off");
    expect(panel.getByLabelText("Password")).toHaveAttribute("autocomplete", "new-password");

    await user.type(panel.getByLabelText("Username"), "subs-user");
    await user.type(panel.getByLabelText("Password"), "subs-pass");
    await user.click(panel.getByRole("button", { name: "Save" }));

    // The tile reloads what was saved: the account is stored, the provider is
    // on, and the next Save carries the new validator instead of a stale one.
    await waitFor(() => expect(panel.getByRole("button", { name: "Save" })).toBeEnabled());
    expect(panel.getByText(/Settings saved and applied/)).toBeInTheDocument();
    expect(panel.getByLabelText("Username")).toBeEnabled();
    expect(panel.getByLabelText("Password")).toHaveAttribute("placeholder", "••••••••••••");
    expect(panel.getByRole("switch", { name: "Enable OpenSubtitles" })).toBeChecked();
    expect(panel.getByRole("switch", { name: "Enable OpenSubtitles" })).toBeEnabled();

    // Test with nothing typed asks the server to use the stored account.
    await user.click(panel.getByRole("button", { name: "Test connection" }));
    expect(mocks.testProvider).toHaveBeenCalledWith(
      { provider: "opensubtitles", config: { enabled: true, username: "", password: "" } },
      expect.anything(),
    );

    await user.type(panel.getByLabelText("Password"), "rotated");
    await user.type(panel.getByLabelText("Username"), "subs-user");
    await user.click(panel.getByRole("button", { name: "Save" }));
    expect(mocks.updateProvider).toHaveBeenLastCalledWith(
      expect.objectContaining({ editor: expect.objectContaining({ etag: '"after"' }) }),
      expect.anything(),
    );
  });

  it("keeps reporting a confirmed save when the reload after it fails", async () => {
    let reads = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>().mockImplementation(async () => {
        reads += 1;
        if (reads === 2) return new Response("upstream down", { status: 502 });
        return new Response(
          JSON.stringify({
            provider_name: "subdl",
            enabled: reads > 2,
            has_api_key: reads > 2,
            has_credentials: false,
          }),
          { headers: { "Content-Type": "application/json", ETag: `"v${reads}"` } },
        );
      }),
    );
    mocks.updateProvider.mockImplementation((_vars, options) =>
      options.onSuccess({
        saved_revision: "2",
        local_apply: "applied",
        local_applied_revision: "2",
      }),
    );
    const user = userEvent.setup();
    render(<ProvidersSettings />);
    const panel = within(screen.getByRole("group", { name: "SubDL" }));
    await user.click(panel.getByRole("button", { name: "Connect" }));
    await waitFor(() => expect(panel.getByLabelText("API key")).toBeEnabled());
    await user.type(panel.getByLabelText("API key"), "first-key");
    await user.click(panel.getByRole("button", { name: "Save" }));

    await waitFor(() =>
      expect(panel.getByText(/Couldn’t load saved settings/)).toBeInTheDocument(),
    );
    expect(panel.getByText(/Settings saved and applied/)).toBeInTheDocument();
    expect(panel.getByRole("button", { name: "Save" })).toBeDisabled();

    await user.click(
      panel.getByRole("button", { name: "Reload saved settings (discard changes)" }),
    );
    await waitFor(() => expect(panel.getByRole("button", { name: "Save" })).toBeEnabled());
    expect(panel.getByRole("switch", { name: "Enable SubDL" })).toBeChecked();
  });

  it("shows what was saved, not the state before it, while the reload after a save runs", async () => {
    let releaseReload = () => {};
    let reads = 0;
    vi.stubGlobal(
      "fetch",
      vi.fn<typeof fetch>().mockImplementation(async () => {
        reads += 1;
        if (reads === 2) await new Promise<void>((resolve) => (releaseReload = resolve));
        return new Response(
          JSON.stringify({
            provider_name: "subdl",
            enabled: reads > 1,
            has_api_key: reads > 1,
            has_credentials: false,
          }),
          { headers: { "Content-Type": "application/json", ETag: `"v${reads}"` } },
        );
      }),
    );
    mocks.updateProvider.mockImplementation((_vars, options) =>
      options.onSuccess({
        saved_revision: "2",
        local_apply: "applied",
        local_applied_revision: "2",
      }),
    );
    const user = userEvent.setup();
    render(<ProvidersSettings />);
    const panel = within(screen.getByRole("group", { name: "SubDL" }));
    await user.click(panel.getByRole("button", { name: "Connect" }));
    await waitFor(() => expect(panel.getByLabelText("API key")).toBeEnabled());
    await user.type(panel.getByLabelText("API key"), "first-key");
    await user.click(panel.getByRole("button", { name: "Save" }));

    await waitFor(() => expect(panel.getByText("Loading saved settings…")).toBeInTheDocument());
    expect(panel.getByRole("switch", { name: "Enable SubDL" })).toBeChecked();
    // The saved key is no longer a draft, so leaving the page doesn't warn.
    expect(panel.getByLabelText("API key")).toHaveValue("");
    expect(panel.getByLabelText("API key")).toHaveAttribute("placeholder", "••••••••••••");

    releaseReload();
    await waitFor(() => expect(panel.getByRole("button", { name: "Save" })).toBeEnabled());
    expect(panel.getByRole("switch", { name: "Enable SubDL" })).toBeChecked();
  });

  it("keeps a first-connected provider off when the admin switched it off", async () => {
    const user = userEvent.setup();
    render(<ProvidersSettings />);
    await user.click(
      within(screen.getByRole("group", { name: "SubDL" })).getByRole("button", { name: "Connect" }),
    );
    const panel = within(screen.getByRole("group", { name: "SubDL" }));
    await waitFor(() => expect(panel.getByRole("switch", { name: "Enable SubDL" })).toBeEnabled());

    await user.type(panel.getByLabelText("API key"), "first-key");
    await user.click(panel.getByRole("switch", { name: "Enable SubDL" }));
    await user.click(panel.getByRole("button", { name: "Save" }));

    expect(mocks.updateProvider).toHaveBeenCalledWith(
      expect.objectContaining({ config: { enabled: false, api_key: "first-key" } }),
      expect.anything(),
    );
  });

  it("leaves a configured provider that is off alone when its key is replaced", async () => {
    const user = userEvent.setup();
    render(<ProvidersSettings />);
    await user.click(
      within(screen.getByRole("group", { name: "SubSource" })).getByRole("button", {
        name: "Manage",
      }),
    );
    const panel = within(screen.getByRole("group", { name: "SubSource" }));
    await waitFor(() =>
      expect(panel.getByRole("switch", { name: "Enable SubSource" })).toBeEnabled(),
    );

    await user.type(panel.getByLabelText("API key"), "rotated-key");
    expect(panel.getByRole("switch", { name: "Enable SubSource" })).not.toBeChecked();
    await user.click(panel.getByRole("button", { name: "Save" }));

    expect(mocks.updateProvider).toHaveBeenCalledWith(
      expect.objectContaining({ config: { enabled: false, api_key: "rotated-key" } }),
      expect.anything(),
    );
  });

  it("shows subtitle saved with local failure without claiming immediate removal", async () => {
    const user = userEvent.setup();
    mocks.updateProvider.mockImplementation((_vars, options) =>
      options.onSuccess({ saved_revision: "5", local_apply: "failed" }),
    );
    render(<ProvidersSettings />);
    await user.click(
      within(screen.getByRole("group", { name: "SubSource" })).getByRole("button", {
        name: "Manage",
      }),
    );
    const panel = screen.getByRole("group", { name: "SubSource" });
    await user.click(within(panel).getByRole("button", { name: "Disconnect" }));
    expect(
      screen.getByText(/Silo shows whether this server applied the change/),
    ).toBeInTheDocument();
    await user.click(screen.getByRole("button", { name: "Clear and turn off" }));
    expect(mocks.updateProvider).toHaveBeenCalledWith(
      {
        editor: expect.objectContaining({ etag: '"captured"' }),
        config: { enabled: false, clear_credentials: true },
      },
      expect.anything(),
    );
    // The outcome stays up while the tile reloads what was saved.
    await waitFor(() => expect(within(panel).getByRole("button", { name: "Save" })).toBeEnabled());
    expect(within(panel).getByText(/Settings saved, but not applied/)).toBeInTheDocument();
  });

  it("does not enable the subtitle editor when authority changes during canonical load", async () => {
    let finish!: (r: Response) => void;
    vi.stubGlobal(
      "fetch",
      vi.fn().mockImplementation(
        () =>
          new Promise((resolve) => {
            finish = resolve;
          }),
      ),
    );
    const user = userEvent.setup();
    render(<ProvidersSettings />);
    await user.click(
      within(screen.getByRole("group", { name: "SubDL" })).getByRole("button", { name: "Connect" }),
    );
    setProfileToken("changed");
    finish(
      new Response(
        JSON.stringify({
          provider_name: "subdl",
          enabled: false,
          has_api_key: false,
          has_credentials: false,
        }),
        { headers: { "Content-Type": "application/json", ETag: '"v4"' } },
      ),
    );
    await waitFor(() =>
      expect(screen.getByText(/Couldn’t load saved settings/)).toBeInTheDocument(),
    );
    expect(
      within(screen.getByRole("group", { name: "SubDL" })).getByRole("button", { name: "Save" }),
    ).toBeDisabled();
    expect(mocks.updateProvider).not.toHaveBeenCalled();
  });

  it.each([
    ["Minimum confidence for automatic sharing", "contribute_min_confidence", 0],
    ["Minimum confidence for automatic sharing", "contribute_min_confidence", 92.5],
    ["Minimum confidence to use markers", "fetch_min_confidence", 30],
  ])("saves %s at %s %s percent in the API's 0–1 range", async (label, key, percent) => {
    const user = userEvent.setup();
    markerProviders = [markerProvider({ contribute_enabled: true, contribute_auto_local: true })];
    render(<ProvidersSettings />);
    const tile = within(screen.getByRole("group", { name: "TheIntroDB" }));
    await user.click(tile.getByRole("button", { name: "Manage" }));
    await user.click(tile.getByRole("button", { name: /^Advanced/ }));

    const confidence = tile.getByLabelText(label);
    await user.clear(confidence);
    await user.type(confidence, String(percent));
    await user.click(tile.getByRole("button", { name: "Save" }));

    expect(mocks.updateMarkerProvider).toHaveBeenCalledWith({
      provider: "plugin:6:introdb",
      patch: { [key]: percent / 100 },
    });
  });

  it.each([0.9500000000000001])(
    "keeps custom confidence %s clean and unsent when another setting changes",
    async (savedConfidence) => {
      const user = userEvent.setup();
      markerProviders = [markerProvider({ contribute_min_confidence: savedConfidence })];
      reportUnsavedMock.mockClear();
      render(<ProvidersSettings />);
      const tile = within(screen.getByRole("group", { name: "TheIntroDB" }));
      await user.click(tile.getByRole("button", { name: "Manage" }));
      await user.click(tile.getByRole("button", { name: /^Advanced/ }));

      expect(tile.getByRole("button", { name: "Save" })).toBeDisabled();
      expect(reportUnsavedMock.mock.calls.every(([dirty]) => dirty === false)).toBe(true);

      await user.clear(tile.getByLabelText("Provider priority"));
      await user.type(tile.getByLabelText("Provider priority"), "5");
      await user.click(tile.getByRole("button", { name: "Save" }));

      expect(mocks.updateMarkerProvider).toHaveBeenCalledWith(
        expect.objectContaining({ patch: { fetch_priority: 5 } }),
      );
    },
  );

  it.each(["", "-1", "101", "1e999"])("rejects invalid confidence %j", async (value) => {
    const user = userEvent.setup();
    markerProviders = [markerProvider({ contribute_enabled: true, contribute_auto_local: true })];
    render(<ProvidersSettings />);
    const tile = within(screen.getByRole("group", { name: "TheIntroDB" }));
    await user.click(tile.getByRole("button", { name: "Manage" }));
    await user.click(tile.getByRole("button", { name: /^Advanced/ }));

    const confidence = tile.getByLabelText("Minimum confidence for automatic sharing");
    await user.clear(confidence);
    if (value) await user.type(confidence, value);

    expect(confidence).toHaveAttribute("aria-invalid", "true");
    expect(tile.getByRole("button", { name: "Save" })).toBeDisabled();
    expect(mocks.updateMarkerProvider).not.toHaveBeenCalled();
  });

  it("enables sharing controls in order and retains confidence when sharing is turned off", async () => {
    const user = userEvent.setup();
    markerProviders = [markerProvider({ contribute_min_confidence: 0.947 })];
    render(<ProvidersSettings />);
    const tile = within(screen.getByRole("group", { name: "TheIntroDB" }));
    await user.click(tile.getByRole("button", { name: "Manage" }));
    await user.click(tile.getByRole("button", { name: /^Advanced/ }));

    const sharing = tile.getByRole("switch", { name: "Allow sharing markers with this provider" });
    const automatic = tile.getByRole("switch", {
      name: "Automatically share detected intros and credits",
    });
    const confidence = tile.getByLabelText("Minimum confidence for automatic sharing");
    expect(automatic).toBeDisabled();
    expect(confidence).toBeEnabled();
    expect(confidence).toHaveValue(94.7);

    await user.click(sharing);
    expect(automatic).toBeEnabled();
    expect(confidence).toBeEnabled();
    await user.click(automatic);
    expect(confidence).toBeEnabled();
    await user.click(sharing);
    expect(automatic).not.toBeChecked();
    expect(automatic).toBeDisabled();
    expect(confidence).toBeEnabled();
    expect(confidence).toHaveValue(94.7);
    expect(tile.getByRole("button", { name: "Save" })).toBeDisabled();
  });

  it("keeps invalid drafts editable when lookup and sharing are turned off", async () => {
    const user = userEvent.setup();
    markerProviders = [markerProvider({ contribute_enabled: true, contribute_auto_local: true })];
    render(<ProvidersSettings />);
    const tile = within(screen.getByRole("group", { name: "TheIntroDB" }));
    await user.click(tile.getByRole("button", { name: "Manage" }));
    await user.click(tile.getByRole("button", { name: /^Advanced/ }));
    const priority = tile.getByLabelText("Provider priority");
    const confidence = tile.getByLabelText("Minimum confidence for automatic sharing");
    await user.clear(priority);
    await user.clear(confidence);
    await user.click(tile.getByRole("switch", { name: "Get markers from this provider" }));
    await user.click(
      tile.getByRole("switch", { name: "Allow sharing markers with this provider" }),
    );

    expect(priority).toBeEnabled();
    expect(confidence).toBeEnabled();
    expect(tile.getByRole("button", { name: "Save" })).toBeDisabled();
    await user.type(priority, "10");
    await user.type(confidence, "95");
    await user.click(tile.getByRole("button", { name: "Save" }));
    expect(mocks.updateMarkerProvider).toHaveBeenCalledWith(
      expect.objectContaining({
        patch: { fetch_enabled: false, contribute_enabled: false, contribute_auto_local: false },
      }),
    );
  });

  it("disables sharing for providers that do not accept contributions", async () => {
    const user = userEvent.setup();
    markerProviders = [markerProvider({ is_submitter: false })];
    render(<ProvidersSettings />);
    const tile = within(screen.getByRole("group", { name: "TheIntroDB" }));
    await user.click(tile.getByRole("button", { name: "Manage" }));
    await user.click(tile.getByRole("button", { name: /^Advanced/ }));

    expect(
      tile.getByRole("switch", { name: "Allow sharing markers with this provider" }),
    ).toBeDisabled();
    expect(
      tile.getByRole("switch", { name: "Automatically share detected intros and credits" }),
    ).toBeDisabled();
    expect(tile.getByLabelText("Minimum confidence for automatic sharing")).toBeDisabled();
    expect(tile.queryByRole("button", { name: "Test connection" })).not.toBeInTheDocument();
  });

  it("does not label an enabled watch plugin as connected until its required config is set", () => {
    const schema = [{ key: "account", title: "Account", json_schema: "{}", required: true }];
    pluginInstallations = [
      {
        id: 7,
        plugin_id: "silo-plugin-watchsync-anilist",
        enabled: true,
        capabilities: [{ type: "watch_sync_provider.v1", id: "anilist", display_name: "AniList" }],
        global_config_schema: schema,
        global_configs: [],
      },
      {
        id: 9,
        plugin_id: "silo-plugin-watchsync-serializd",
        enabled: true,
        capabilities: [
          { type: "watch_sync_provider.v1", id: "serializd", display_name: "Serializd" },
        ],
        global_config_schema: schema,
        global_configs: [{ key: "account", value: {}, configured_secrets: ["api_key"] }],
      },
    ];

    render(<ProvidersSettings />);

    // Enabled but keyless: the plugin cannot serve a request, so the tile must
    // not read as set up.
    const watch = screen.getByRole("group", { name: "Watch providers" });
    const anilist = within(watch).getByRole("group", { name: "AniList" });
    expect(anilist).toHaveAttribute("data-state", "not_connected");
    expect(within(anilist).getByText("Needs setup")).toBeInTheDocument();

    const serializd = within(watch).getByRole("group", { name: "Serializd" });
    expect(serializd).toHaveAttribute("data-state", "connected");
    expect(within(serializd).getByText("Enabled")).toBeInTheDocument();
  });
});
