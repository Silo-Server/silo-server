// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createMemoryRouter, RouterProvider } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import {
  captureProfileRequestContext,
  setAccessToken,
  setProfileId,
  setProfileToken,
} from "@/api/client";
import { PERMISSION_MARKER_EDIT } from "@/lib/permissions";

import AdminUserDetail from "./AdminUserDetail";
import { POLICY_DEFAULTS } from "@/test/policyDefaults";
import { makeAdminUser, stubRadixDom } from "./adminPage.test-support";

stubRadixDom();

const mocks = vi.hoisted(() => ({
  impersonate: vi.fn(),
  beginImpersonation: vi.fn(),
}));

const base = makeAdminUser();
const adminUser = makeAdminUser({
  effective_policy: { ...base.effective_policy, download_transcode_allowed: false },
});

vi.mock("@/api/v2/adminUsers", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/adminUsers")>()),
  getAdminUser: async () => ({
    user: adminUser,
    etag: '"read-1"',
    profileContext: (await import("@/api/client")).captureProfileRequestContext()!,
  }),
}));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminPolicyDefaults: () => ({ data: POLICY_DEFAULTS }),
  useViewerIsOwner: () => false,
  useAdminUsers: () => ({ dataUpdatedAt: 1, data: [{ id: 1, is_owner: false }] }),
  useTransferOwnership: () => ({ mutate: vi.fn(), isPending: false }),
  useAdminUserCapabilities: () => ({
    data: {
      available: true,
      default_profile: true,
      ownership_transfer: true,
      password_reset_email: true,
      password_reset_link: true,
      account_downloads: false,
      request_usage: false,
      watch_summary: false,
      account_devices: false,
    },
  }),
  useAdminUser: () => ({
    data: adminUser,
    editor: { user: adminUser, etag: '"cached"', profileContext: captureProfileRequestContext() },
    isLoading: false,
    isFetching: false,
    error: null,
    refetch: vi.fn(),
  }),
  useUpdateUser: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useDeleteUser: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useImpersonateUser: () => ({ mutateAsync: mocks.impersonate, reset: vi.fn(), isPending: false }),
  useIssuePasswordReset: () => ({ mutateAsync: vi.fn(), isPending: false }),
  useUpdateAdminUserSetting: () => ({ isPending: false }),
  useDeleteAdminUserSetting: () => ({ isPending: false }),
  useDeleteAllAdminUserDeviceSettingsForDevice: () => ({ isPending: false }),
  useAdminUserSettings: () => ({ data: [], isLoading: false, isError: false }),
  useAdminUserDeviceSettings: () => ({ data: [], isLoading: false, isError: false }),
  useAdminUserSettingCounts: () => ({ account: 0, device: 0, isLoading: false, isError: false }),
}));
vi.mock("@/hooks/queries/admin/userActivity", () => ({
  useAdminUserLiveSessions: () => ({ data: [], isError: false }),
  useAdminUserDevices: () => ({ data: [] }),
  useAdminUserWatchHistory: () => ({ data: [] }),
  useAdminUserWatchSummary: () => ({ data: undefined }),
  useAdminUserDownloadSummary: () => ({ data: undefined }),
  useAdminUserRequestUsage: () => ({ data: undefined }),
  useAdminUserProfileActivity: () => ({ data: undefined }),
}));
vi.mock("@/hooks/queries/admin/accessGroups", () => ({
  useAccessGroups: () => ({
    data: [
      {
        id: 5,
        name: "Guests",
        description: "",
        library_ids: [],
        max_playback_quality: "720p",
        download_allowed: false,
        download_transcode_allowed: false,
        transcode_allowed: false,
        audio_transcode_allowed: true,
        watch_party_guests_allowed: true,
        max_streams: 1,
        max_transcodes: 0,
        max_remote_stream_bitrate_kbps: 8000,
        max_local_stream_bitrate_kbps: 0,
        max_profiles: 5,
        allowed_permissions: [PERMISSION_MARKER_EDIT],
        requests_allowed: false,
        is_default: false,
        member_count: 0,
        created_at: "2026-07-01T12:00:00Z",
        updated_at: "2026-07-01T12:00:00Z",
      },
    ],
  }),
}));
vi.mock("@/hooks/queries/admin/libraries", () => ({ useAdminLibraries: () => ({ data: [] }) }));
vi.mock("@/hooks/queries/admin/history", () => ({
  useAdminUserProfiles: () => ({
    data: [
      { id: "p1", name: "Main" },
      { id: "p2", name: "Kids" },
    ],
  }),
}));
vi.mock("@/hooks/queries/admin/requests", () => ({
  useRequestSettings: () => ({
    data: {
      requests_enabled: true,
      global_max_requests: 50,
      global_window_days: 7,
      global_auto_approval_enabled: true,
    },
    isError: false,
    refetch: vi.fn(),
  }),
  useRequestUserLimit: () => ({
    data: { user_id: 7, limit_mode: "inherit", approval_mode: "inherit", etag: '"l"' },
    isError: false,
    refetch: vi.fn(),
  }),
  useRequestGroupLimit: () => ({ data: undefined, isError: false, refetch: vi.fn() }),
  useUpdateRequestUserLimit: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/queries/admin/externalSignIn", () => ({
  useUpdateAdminUserSignIn: () => ({ mutate: vi.fn(), isPending: false }),
  useExternalSignInCapabilities: () => ({
    data: { available: true, admin_identities: true, break_glass: true, provider_recheck: true },
  }),
  useAdminUserIdentities: () => ({ data: [], isLoading: false, isError: false }),
  useUnlinkAdminUserIdentity: () => ({ mutate: vi.fn(), isPending: false }),
  useLinkAdminUserIdentity: () => ({ mutate: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/queries/admin/plugins", () => ({
  useAdminPluginInstallations: () => ({ data: [], isLoading: false }),
}));
vi.mock("@/hooks/queries/admin/settings", () => ({
  useAdminSettingValue: () => ({ data: "true" }),
  useAdminServerSettings: () => ({ data: undefined }),
}));
vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ beginImpersonation: mocks.beginImpersonation, user: { id: 1 } }),
}));
// The other tabs have their own tests.
vi.mock("./admin-users/detail/overview/OverviewTab", () => ({
  OverviewTab: () => <p>Overview content</p>,
}));
vi.mock("@/hooks/queries/admin/ips", () => ({ useUserIPs: () => ({ data: [] }) }));
vi.mock("./admin-users/detail/downloads/DownloadsTab", () => ({
  DownloadsTab: () => <p>Downloads content</p>,
}));

function renderUserDetail(path = "/admin/users/7") {
  const router = createMemoryRouter(
    [
      { path: "/admin/users/:id", element: <AdminUserDetail /> },
      { path: "/admin/users", element: <p>All accounts</p> },
    ],
    { initialEntries: [path] },
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return router;
}
type Ui = ReturnType<typeof userEvent.setup>;

async function openMenu(ui: Ui) {
  await ui.click(screen.getByRole("button", { name: "More actions" }));
  return screen.findByRole("menu");
}

beforeEach(() => {
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
  mocks.impersonate.mockReset();
  mocks.beginImpersonation.mockReset();
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("header", () => {
  it("does not install an impersonation session after the captured profile changes", async () => {
    const ui = userEvent.setup();
    let finish!: (value: unknown) => void;
    mocks.impersonate.mockImplementation(
      () =>
        new Promise((resolve) => {
          finish = resolve;
        }),
    );
    renderUserDetail();
    await ui.click(screen.getByRole("button", { name: "View as user" }));
    await ui.click(
      within(screen.getByRole("alertdialog")).getByRole("button", { name: "View as user" }),
    );
    const captured = mocks.impersonate.mock.calls[0]![0].profileContext;
    setProfileId("different-profile");
    await act(async () => finish({ session: {}, profileContext: captured }));
    await screen.findByText(/account or server changed/);
    expect(mocks.beginImpersonation).not.toHaveBeenCalled();
    expect(mocks.impersonate).toHaveBeenCalledTimes(1);
  });
});

describe("more actions", () => {
  it("confirms a delete by name and counts the profiles", async () => {
    const ui = userEvent.setup();
    renderUserDetail();
    await ui.click(within(await openMenu(ui)).getByRole("menuitem", { name: "Delete account…" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Delete taylor?" });
    expect(dialog).toHaveTextContent("its 2 profiles, watch history, and saved preferences");
    expect(within(dialog).getByRole("button", { name: "Delete account" })).toBeDisabled();
    expect(within(dialog).getByRole("button", { name: "Disable instead" })).toBeInTheDocument();
  });
});

describe("unsaved card changes", () => {
  it("asks before switching tabs, and Keep editing stays", async () => {
    const ui = userEvent.setup();
    const router = renderUserDetail("/admin/users/7?tab=access");
    await ui.click(screen.getByRole("button", { name: "Edit Playback & streaming" }));
    const playback = screen.getByRole("region", { name: "Playback & streaming" });
    await ui.click(
      within(within(playback).getByRole("group", { name: "Simultaneous streams" })).getByRole(
        "button",
        { name: "Custom" },
      ),
    );
    const streams = within(playback).getByRole("spinbutton", { name: "Simultaneous streams" });
    await ui.clear(streams);
    await ui.type(streams, "2");

    await ui.click(screen.getByRole("tab", { name: "Overview" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Leave without saving?" });
    await ui.click(within(dialog).getByRole("button", { name: "Keep editing" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(router.state.location.search).toBe("?tab=access");
    expect(within(playback).getByRole("spinbutton", { name: "Simultaneous streams" })).toHaveValue(
      2,
    );
  });
});
