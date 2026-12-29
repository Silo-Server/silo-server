import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { adminSubtitleListScope } from "@/api/v2/adminSubtitles";
import { render as renderDOM, screen, within, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import ProvidersSettings from "./ProvidersSettings";
import { fakeSettingsForm } from "./settingsForm.test-support";

const mocks = vi.hoisted(() => ({ updateProvider: vi.fn(), updateSettings: vi.fn() }));

function render(ui: React.ReactElement) {
  return renderDOM(<MemoryRouter>{ui}</MemoryRouter>);
}

vi.mock("@/hooks/queries/admin/markers", () => ({
  useMarkerProviders: () => ({ data: { providers: [] }, isLoading: false }),
  useUpdateMarkerProvider: () => ({ mutate: vi.fn(), isPending: false }),
  useValidateMarkerProvider: () => ({ mutate: vi.fn(), isPending: false }),
}));

vi.mock("@/hooks/queries/admin/plugins", () => ({
  useAdminPluginInstallations: () => ({
    data: [],
    isLoading: false,
    isError: false,
    refetch: vi.fn(),
  }),
}));

vi.mock("@/hooks/useSettingsForm", () => ({
  useSettingsForm: () => fakeSettingsForm({}, { sensitiveConfigured: ["mdblist.api_key"] }),
}));

vi.mock("@/hooks/useRestartKeys", () => ({
  useRestartKeys: () => new Set<string>(),
}));

vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminServerSettings: () => ({ data: { "markers.share_by_default": "true" } }),
  useUpdateServerSettings: () => ({
    mutate: mocks.updateSettings,
    mutateAsync: vi.fn(),
    isPending: false,
  }),
  useCheckAdminSettingsConnection: () => ({
    mutateAsync: vi.fn(),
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
  useTestSubtitleProvider: () => ({ mutate: vi.fn(), isPending: false }),
}));

vi.mock("sonner", () => ({
  toast: {
    error: vi.fn(),
    info: vi.fn(),
    success: vi.fn(),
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
    mocks.updateProvider.mockReset();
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

  // Saving "false" clears sharing choices that turning it back on can't restore.
  it("asks before turning off marker sharing by default", async () => {
    const user = userEvent.setup();
    render(<ProvidersSettings />);
    const toggle = screen.getByRole("switch", { name: "Let new marker plugins share by default" });
    await user.click(toggle);
    await user.click(screen.getByRole("button", { name: "Cancel" }));
    expect(mocks.updateSettings).not.toHaveBeenCalled();
    await user.click(toggle);
    await user.click(screen.getByRole("button", { name: "Turn off" }));
    expect(mocks.updateSettings.mock.calls).toEqual([[{ "markers.share_by_default": "false" }]]);
  });
});
