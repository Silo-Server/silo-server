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
import type { AdminUser, UpdateUserRequest } from "@/api/types";
import { V2ProblemError } from "@/api/v2/request";
import { PERMISSION_MARKER_EDIT } from "@/lib/permissions";

import AdminUserDetail from "./AdminUserDetail";
import { POLICY_DEFAULTS } from "@/test/policyDefaults";
import { makeAdminUser, stubRadixDom } from "./adminPage.test-support";

stubRadixDom();

interface UpdateArg {
  editor: { etag: string; user: { id: number } };
  body: UpdateUserRequest;
}

const mocks = vi.hoisted(() => ({
  /** The signed-in account and whether it is the server owner. */
  viewer: { id: 1 } as { id: number } | null,
  viewerIsOwner: false as boolean | undefined,
  available: true,
  update: vi.fn(),
  reads: 0,
  impersonate: vi.fn(),
  transfer: vi.fn(),
  beginImpersonation: vi.fn(),
  /** The account the detail page renders, reset per test. */
  user: null as AdminUser | null,
  userError: null as Error | null,
  /** The account read arrived without a strong ETag (a proxy stripped it). */
  noEditor: false,
  refetchUser: vi.fn(),
  identities: [] as unknown[],
  live: [] as unknown[],
  setSignIn: vi.fn(),
}));

const base = makeAdminUser();
const adminUser = makeAdminUser({
  effective_policy: { ...base.effective_policy, download_transcode_allowed: false },
});

vi.mock("@/api/v2/adminUsers", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/adminUsers")>()),
  getAdminUser: async () => ({
    user: mocks.user!,
    etag: `"read-${++mocks.reads}"`,
    profileContext: (await import("@/api/client")).captureProfileRequestContext()!,
  }),
}));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminPolicyDefaults: () => ({ data: POLICY_DEFAULTS }),
  useViewerIsOwner: () => mocks.viewerIsOwner ?? false,
  useAdminUsers: () => ({
    dataUpdatedAt: 1,
    data:
      mocks.viewer && mocks.viewerIsOwner !== undefined
        ? [{ id: mocks.viewer.id, is_owner: mocks.viewerIsOwner }]
        : undefined,
  }),
  useTransferOwnership: () => ({ mutate: mocks.transfer, isPending: false }),
  useAdminUserCapabilities: () => ({
    data: {
      available: mocks.available,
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
    data: mocks.user ?? undefined,
    editor:
      mocks.user && !mocks.noEditor
        ? { user: mocks.user, etag: '"cached"', profileContext: captureProfileRequestContext() }
        : undefined,
    isLoading: false,
    isFetching: false,
    error: mocks.userError,
    refetch: mocks.refetchUser,
  }),
  useUpdateUser: () => ({ mutateAsync: mocks.update, isPending: false }),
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
  useAdminUserLiveSessions: () => ({ data: mocks.live, isError: false }),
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
  useUpdateAdminUserSignIn: () => ({ mutate: mocks.setSignIn, isPending: false }),
  useExternalSignInCapabilities: () => ({
    data: { available: true, admin_identities: true, break_glass: true, provider_recheck: true },
  }),
  useAdminUserIdentities: () => ({ data: mocks.identities, isLoading: false, isError: false }),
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
  useAuth: () => ({ beginImpersonation: mocks.beginImpersonation, user: mocks.viewer }),
}));
// The other tabs have their own tests.
vi.mock("./admin-users/detail/overview/OverviewTab", () => ({
  OverviewTab: () => <p>Overview content</p>,
}));
vi.mock("@/hooks/queries/admin/ips", () => ({ useUserIPs: () => ({ data: [] }) }));
vi.mock("./admin-users/detail/downloads/DownloadsTab", () => ({
  DownloadsTab: () => <p>Downloads content</p>,
}));

let router: ReturnType<typeof createMemoryRouter>;

function renderUserDetail(path = "/admin/users/7") {
  router = createMemoryRouter(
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
}
const search = () => router.state.location.search;
type Ui = ReturnType<typeof userEvent.setup>;

async function openMenu(ui: Ui) {
  await ui.click(screen.getByRole("button", { name: "More actions" }));
  return screen.findByRole("menu");
}
function menuItems(menu: HTMLElement) {
  return within(menu)
    .getAllByRole("menuitem")
    .map((item) => item.textContent);
}
/** The value side of an Access & limits row. */
function rowValue(label: string): string {
  const node = screen.getByText(label, { selector: "div" });
  return node.closest("[class*='justify-between']")?.lastElementChild?.textContent ?? "";
}

beforeEach(() => {
  setAccessToken("account");
  setProfileId("owner");
  setProfileToken(null);
  mocks.update.mockReset().mockResolvedValue(undefined);
  mocks.reads = 0;
  mocks.impersonate.mockReset();
  mocks.transfer.mockReset();
  mocks.beginImpersonation.mockReset();
  mocks.user = adminUser;
  mocks.viewer = { id: 1 };
  mocks.viewerIsOwner = false;
  mocks.available = true;
  mocks.userError = null;
  mocks.noEditor = false;
  mocks.refetchUser.mockReset().mockResolvedValue(undefined);
  mocks.identities = [];
  mocks.live = [];
  mocks.setSignIn.mockReset();
});

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

function userProblem(status: number) {
  return new V2ProblemError("getAdminUser", {
    type: `https://silo.example/problems/${status === 404 ? "not_found" : "internal_error"}`,
    title: status === 404 ? "Not Found" : "Internal Server Error",
    status,
    detail: status === 404 ? "User not found" : "Users are unavailable",
    instance: "/api/v2/admin/users/7",
  });
}

function changedElsewhere() {
  return new V2ProblemError("updateAdminUser", {
    type: "https://silo.example/problems/precondition_failed",
    title: "Changed",
    status: 412,
    detail: "Changed",
    instance: "/api/v2/admin/users/7",
  });
}

describe("page states", () => {
  it("keeps showing a loaded account when a background read fails", () => {
    mocks.userError = userProblem(500);
    renderUserDetail();
    expect(screen.getByRole("heading", { level: 1, name: "taylor" })).toBeInTheDocument();
    expect(screen.queryByText("User not found")).not.toBeInTheDocument();
  });

  it("lets a 404 from a background read replace a loaded account", () => {
    mocks.userError = userProblem(404);
    renderUserDetail();
    expect(screen.getByRole("heading", { level: 1, name: "User not found" })).toBeInTheDocument();
  });

  it("says why the account can't be changed when its read had no strong ETag", () => {
    mocks.noEditor = true;
    renderUserDetail("/admin/users/7?tab=access");
    expect(screen.getByRole("heading", { level: 1, name: "taylor" })).toBeInTheDocument();
    expect(screen.getByRole("status")).toHaveTextContent("without a strong ETag");
    expect(screen.getByRole("button", { name: "Edit Playback & streaming" })).toBeDisabled();
  });

  it("disables every action while user administration is unavailable", () => {
    mocks.available = false;
    renderUserDetail("/admin/users/7?tab=access");
    expect(screen.getByRole("status")).toHaveTextContent("User administration is unavailable.");
    expect(screen.getByRole("button", { name: "View as user" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Reset password" })).toBeDisabled();
    expect(screen.getByRole("button", { name: "Edit Playback & streaming" })).toBeDisabled();
  });
});

describe("header", () => {
  it("explains why an admin cannot turn their own password sign-in back on", () => {
    mocks.user = { ...adminUser, role: "admin", password_login: false, break_glass: true };
    mocks.viewer = { id: adminUser.id };
    renderUserDetail("/admin/users/7?tab=sign-in");

    expect(screen.queryAllByRole("button", { name: /^Set (a )?password$/ })).toHaveLength(0);
    expect(screen.getByText(/can't act as break-glass/)).toBeInTheDocument();
    expect(
      screen.getByText("Ask the server owner to set a Silo password for your account."),
    ).toBeInTheDocument();
  });

  it("lets the owner set their own password before the users list resolves", () => {
    mocks.user = { ...adminUser, role: "admin", is_owner: true, password_login: false };
    mocks.viewer = { id: adminUser.id };
    mocks.viewerIsOwner = undefined;
    renderUserDetail("/admin/users/7?tab=sign-in");

    expect(screen.getByRole("button", { name: "Set password" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Set a password" })).toBeEnabled();
    expect(screen.getByRole("switch", { name: "Break-glass account" })).toBeEnabled();
  });

  it.each([true, false])("rechecks a transfer when the list reports owner = %s", (isOwner) => {
    mocks.user = { ...adminUser, role: "admin", is_owner: !isOwner, password_login: false };
    mocks.viewer = { id: adminUser.id };
    mocks.viewerIsOwner = isOwner;
    renderUserDetail("/admin/users/7?tab=sign-in");

    expect(mocks.refetchUser).toHaveBeenCalledTimes(1);
  });

  it("suspends owner actions and restores a password draft when the list is stale", async () => {
    const ui = userEvent.setup();
    mocks.user = { ...adminUser, role: "admin", is_owner: true, password_login: false };
    mocks.viewer = { id: adminUser.id };
    mocks.viewerIsOwner = undefined;
    const path = "/admin/users/7?tab=sign-in";
    renderUserDetail(path);
    await ui.click(screen.getByRole("button", { name: "Set a password" }));
    await ui.type(await screen.findByLabelText("New password"), "draft");

    mocks.viewerIsOwner = false;
    let confirm!: () => void;
    mocks.refetchUser.mockReturnValueOnce(
      new Promise<void>((resolve) => {
        confirm = resolve;
      }),
    );
    await act(() => router.navigate(path, { replace: true }));

    expect(screen.queryByRole("dialog")).toBeNull();
    expect(screen.queryAllByRole("button", { name: /^Set (a )?password$/ })).toHaveLength(0);
    expect(screen.queryByRole("switch", { name: "Break-glass account" })).toBeNull();
    await act(async () => confirm());
    expect(await screen.findByLabelText("New password")).toHaveValue("draft");
    await ui.click(screen.getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByRole("button", { name: "Set password" })).toBeEnabled();
    expect(screen.getByRole("button", { name: "Set a password" })).toBeEnabled();
    expect(screen.getByRole("switch", { name: "Break-glass account" })).toBeEnabled();
  });

  it("offers a retry if the server cannot confirm a disputed owner", () => {
    mocks.user = { ...adminUser, role: "admin", is_owner: true, password_login: false };
    mocks.viewer = { id: adminUser.id };
    mocks.userError = userProblem(503);
    renderUserDetail("/admin/users/7?tab=sign-in");

    expect(screen.getByRole("heading", { name: "Couldn't load this user" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Set a password" })).toBeNull();
  });

  it("suspends the settings picker while checking ownership and restores its search", async () => {
    const ui = userEvent.setup();
    mocks.user = { ...adminUser, role: "admin" };
    mocks.viewer = { id: adminUser.id };
    const path = "/admin/users/7?tab=preferences";
    renderUserDetail(path);
    await ui.click(screen.getByRole("button", { name: "Add a setting for this profile" }));
    await ui.type(await screen.findByRole("searchbox", { name: "Search settings" }), "audio");

    mocks.viewerIsOwner = true;
    let confirm!: () => void;
    mocks.refetchUser.mockReturnValueOnce(
      new Promise<void>((resolve) => {
        confirm = resolve;
      }),
    );
    await act(() => router.navigate(path, { replace: true }));
    expect(screen.queryByRole("searchbox", { name: "Search settings" })).toBeNull();
    await act(async () => confirm());
    expect(await screen.findByRole("searchbox", { name: "Search settings" })).toHaveValue("audio");
  });

  it("moves focus from the history period menu to retry without losing the filter", async () => {
    const ui = userEvent.setup();
    mocks.user = { ...adminUser, role: "admin" };
    mocks.viewer = { id: adminUser.id };
    const path = "/admin/users/7?tab=activity";
    renderUserDetail(path);
    const period = screen.getByRole("combobox", { name: "Period" });
    await ui.click(period);
    await ui.click(await screen.findByRole("option", { name: "Last 7 days" }));
    await ui.click(period);
    expect(await screen.findByRole("listbox")).toBeInTheDocument();

    mocks.viewerIsOwner = true;
    mocks.userError = userProblem(503);
    await act(() => router.navigate(path, { replace: true }));
    expect(screen.queryByRole("listbox")).toBeNull();
    const retry = await screen.findByRole("button", { name: "Try again" });
    await waitFor(() => expect(retry).toHaveFocus());

    mocks.refetchUser.mockImplementationOnce(() => {
      mocks.user = { ...mocks.user!, is_owner: true };
      mocks.userError = null;
      return router.navigate(path, { replace: true });
    });
    await ui.keyboard("{Enter}");
    await screen.findByRole("listbox");
    await ui.keyboard("{Escape}");
    expect(period).toHaveTextContent("Last 7 days");
  });

  it("keeps the retry button clear of an open unlink confirmation", async () => {
    const ui = userEvent.setup();
    mocks.user = { ...adminUser, role: "admin" };
    mocks.viewer = { id: adminUser.id };
    mocks.identities = [{ id: "4", provider_name: "Company SSO", username: "taylor" }];
    const path = "/admin/users/7?tab=sign-in";
    renderUserDetail(path);
    await ui.click(screen.getByRole("button", { name: "Unlink Company SSO (taylor)" }));
    expect(await screen.findByRole("alertdialog")).toBeInTheDocument();

    mocks.viewerIsOwner = true;
    mocks.userError = userProblem(503);
    await act(() => router.navigate(path, { replace: true }));
    expect(await screen.findByRole("button", { name: "Try again" })).toBeEnabled();
    expect(screen.queryByRole("alertdialog")).toBeNull();
  });

  it("lets the admin retry an ownership check without losing an open identity form", async () => {
    const ui = userEvent.setup();
    mocks.user = { ...adminUser, role: "admin", password_login: false };
    mocks.viewer = { id: adminUser.id };
    const path = "/admin/users/7?tab=sign-in";
    renderUserDetail(path);
    await ui.click(screen.getByRole("button", { name: "Connect identity" }));
    await ui.type(await screen.findByLabelText("Subject"), "test-subject");

    mocks.viewerIsOwner = true;
    mocks.userError = userProblem(503);
    await act(() => router.navigate(path, { replace: true }));
    const retry = await screen.findByRole("button", { name: "Try again" });
    expect(screen.queryByRole("dialog")).toBeNull();
    await waitFor(() => expect(retry).toHaveFocus());

    mocks.refetchUser.mockImplementationOnce(() => {
      mocks.user = { ...mocks.user!, is_owner: true };
      mocks.userError = null;
      return router.navigate(path, { replace: true });
    });
    await ui.click(retry);
    expect(await screen.findByLabelText("Subject")).toHaveValue("test-subject");
  });

  it("sets a password for an account without password sign-in from its Sign-in tab", async () => {
    const ui = userEvent.setup();
    mocks.user = { ...adminUser, password_login: false };
    renderUserDetail();
    // A reset link needs password sign-in on; a set password turns it back on.
    expect(screen.queryByRole("button", { name: /reset password/i })).toBeNull();
    // The header button opens the Sign-in tab with its Set password dialog.
    await ui.click(screen.getByRole("button", { name: "Set password" }));
    let dialog = await screen.findByRole("dialog", { name: "Set a password" });
    expect(search()).toBe("?tab=sign-in");
    // Canceling closes it on the Sign-in tab, whose own button opens it again.
    await ui.click(within(dialog).getByRole("button", { name: "Cancel" }));
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(screen.getByRole("tab", { name: "Sign-in" })).toHaveAttribute("aria-selected", "true");
    await ui.click(await screen.findByRole("button", { name: "Set a password" }));
    dialog = await screen.findByRole("dialog", { name: "Set a password" });
    await ui.type(within(dialog).getByLabelText("New password"), "recovered-pass");
    await ui.click(within(dialog).getByRole("button", { name: "Set password" }));
    expect(mocks.setSignIn).toHaveBeenCalledWith(
      { userId: 7, body: { password: "recovered-pass", require_password_change: true } },
      expect.anything(),
    );
  });

  it.each([
    { role: "admin" as const, enabled: true },
    { role: "user" as const, enabled: false },
  ])("keeps View as user disabled for an ineligible account: %o", (eligibility) => {
    mocks.user = { ...adminUser, ...eligibility };
    renderUserDetail();
    expect(screen.getByRole("button", { name: "View as user" })).toBeDisabled();
  });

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
  it("reports a changed account instead of disabling it", async () => {
    const ui = userEvent.setup();
    mocks.update.mockRejectedValue(changedElsewhere());
    renderUserDetail();
    await ui.click(within(await openMenu(ui)).getByRole("menuitem", { name: /Disable account/ }));
    await ui.click(
      within(await screen.findByRole("alertdialog")).getByRole("button", {
        name: "Disable account",
      }),
    );
    expect(await screen.findByRole("alert")).toHaveTextContent("The account changed. Try again.");
  });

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

describe("server owner", () => {
  it("keeps another admin from changing the owner's account", () => {
    mocks.user = { ...adminUser, role: "admin", is_owner: true };
    mocks.viewer = { id: 99 };
    renderUserDetail("/admin/users/7?tab=access");
    // The header badge and the Role row both name the owner.
    expect(screen.getAllByText("Owner")).toHaveLength(2);
    expect(rowValue("Role")).toBe("Owner");
    expect(
      screen.getByText("This is the server owner. Only the owner can change this account."),
    ).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "View as user" })).toBeDisabled();
    expect(screen.queryByRole("button", { name: /Reset password/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "More actions" })).toBeNull();
    expect(screen.queryByRole("button", { name: /^Edit / })).toBeNull();
    expect(screen.getAllByText("View only")).toHaveLength(5);
  });

  it("keeps an admin other than the owner from changing another admin", () => {
    mocks.user = { ...adminUser, role: "admin" };
    mocks.viewer = { id: 99 };
    renderUserDetail();
    expect(
      screen.getByText("Only the server owner can change another admin account. You can view it."),
    ).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: /Reset password/ })).toBeNull();
    expect(screen.queryByRole("button", { name: "More actions" })).toBeNull();
  });

  it("lets the owner make another enabled admin the owner", async () => {
    const ui = userEvent.setup();
    mocks.user = { ...adminUser, role: "admin" };
    mocks.viewerIsOwner = true;
    renderUserDetail();
    const menu = await openMenu(ui);
    expect(menuItems(menu)).toEqual([
      "Make ownerowner only",
      "Disable accountkeeps data",
      "Delete account…",
    ]);
    await ui.click(within(menu).getByRole("menuitem", { name: /Make owner/ }));
    await ui.click(
      within(await screen.findByRole("alertdialog")).getByRole("button", { name: "Make owner" }),
    );
    expect(mocks.transfer).toHaveBeenCalledWith(
      expect.objectContaining({ id: adminUser.id }),
      expect.anything(),
    );
    // Confirming closes the dialog, so a stale confirmation cannot send a
    // second transfer.
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  });

  it("offers ownership only for an enabled admin", async () => {
    const ui = userEvent.setup();
    mocks.viewerIsOwner = true;
    mocks.user = { ...adminUser, role: "user" };
    renderUserDetail();
    expect(menuItems(await openMenu(ui))).not.toContain("Make ownerowner only");
    cleanup();
    mocks.user = { ...adminUser, role: "admin", enabled: false };
    renderUserDetail();
    expect(menuItems(await openMenu(ui))).toEqual(["Enable account", "Delete account…"]);
  });

  it("offers no Delete or Disable on the viewer's own account", () => {
    mocks.user = { ...adminUser, role: "admin" };
    mocks.viewer = { id: adminUser.id };
    renderUserDetail("/admin/users/7?tab=access");
    expect(screen.queryByRole("button", { name: "More actions" })).toBeNull();
    expect(screen.getByRole("button", { name: "Edit Sign-in & role" })).toBeEnabled();
  });

  it("lets the owner view as another admin", () => {
    mocks.user = { ...adminUser, role: "admin" };
    mocks.viewerIsOwner = true;
    renderUserDetail();
    expect(screen.getByRole("button", { name: "View as user" })).toBeEnabled();
  });
});

describe("unsaved changes", () => {
  async function dirtyPlayback(ui: Ui) {
    renderUserDetail("/admin/users/7?tab=access");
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
    return playback;
  }

  it("asks before switching tabs, and Keep editing stays", async () => {
    const ui = userEvent.setup();
    const playback = await dirtyPlayback(ui);
    await ui.click(screen.getByRole("tab", { name: "Overview" }));
    const dialog = await screen.findByRole("alertdialog", { name: "Leave without saving?" });
    expect(dialog).toHaveTextContent("You have 1 unsaved change in Playback & streaming.");
    await ui.click(within(dialog).getByRole("button", { name: "Keep editing" }));
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(search()).toBe("?tab=access");
    expect(within(playback).getByRole("spinbutton", { name: "Simultaneous streams" })).toHaveValue(
      2,
    );
  });

  it("saves the draft, then moves on", async () => {
    const ui = userEvent.setup();
    await dirtyPlayback(ui);
    await ui.click(screen.getByRole("tab", { name: "Overview" }));
    await ui.click(
      within(await screen.findByRole("alertdialog")).getByRole("button", {
        name: "Save and continue",
      }),
    );
    await waitFor(() => expect(search()).toBe(""));
    expect(mocks.update).toHaveBeenCalledTimes(1);
    expect((mocks.update.mock.calls[0]![0] as UpdateArg).body).toEqual({ max_streams: 2 });
    expect((mocks.update.mock.calls[0]![0] as UpdateArg).editor.etag).toBe('"cached"');
  });

  it("stays when the save is refused, with the conflict in the card", async () => {
    const ui = userEvent.setup();
    mocks.update.mockRejectedValue(changedElsewhere());
    const playback = await dirtyPlayback(ui);
    await ui.click(screen.getByRole("tab", { name: "Overview" }));
    await ui.click(
      within(await screen.findByRole("alertdialog")).getByRole("button", {
        name: "Save and continue",
      }),
    );
    expect(
      await within(playback).findByText(/Another admin changed this account after you started/),
    ).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(search()).toBe("?tab=access");
  });

  it("stays when a card's draft can't be saved, with the reason in the card", async () => {
    const ui = userEvent.setup();
    mocks.user = { ...adminUser, max_profiles: 6 };
    renderUserDetail("/admin/users/7?tab=access");
    await ui.click(screen.getByRole("button", { name: "Edit Sign-in & role" }));
    const signIn = screen.getByRole("region", { name: "Sign-in & role" });
    const username = within(signIn).getByRole("textbox", { name: "Username" });
    await ui.clear(username);
    await ui.type(username, "jordan");
    const limit = within(signIn).getByRole("spinbutton", { name: "Profiles allowed" });
    await ui.clear(limit);
    await ui.type(limit, "0");
    await ui.click(screen.getByRole("tab", { name: "Overview" }));
    await ui.click(
      within(await screen.findByRole("alertdialog")).getByRole("button", {
        name: "Save and continue",
      }),
    );
    expect(
      await within(signIn).findByText("Allow at least 1 profile, or choose Default."),
    ).toBeInTheDocument();
    await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
    expect(search()).toBe("?tab=access");
    expect(mocks.update).not.toHaveBeenCalled();
    expect(limit).toHaveValue(0);
  });
});
