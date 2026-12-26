// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, render, screen, waitFor, within } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import type { ProfileRequestContextSnapshot } from "@/api/client";
import type { AccessGroup, AdminUser, Library, UpdateUserRequest } from "@/api/types";
import type { AdminUserEditor } from "@/api/v2/adminUsers";
import { V2ProblemError } from "@/api/v2/request";
import { PERMISSION_MARKER_EDIT, PERMISSION_METADATA_CURATION } from "@/lib/permissions";

import { CardEditingProvider } from "../cardEditing";
import { AccessTab } from "./AccessTab";
import { stubRadixDom } from "../adminUserTab.test-support";
import { POLICY_DEFAULTS } from "@/test/policyDefaults";

const mocks = vi.hoisted(() => ({
  update: vi.fn(),
  reads: 0,
  user: null as AdminUser | null,
}));

const CONTEXT = { profileId: "owner" } as unknown as ProfileRequestContextSnapshot;

vi.mock("@/api/v2/adminUsers", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/adminUsers")>()),
  getAdminUser: async () => ({
    user: mocks.user!,
    etag: `"read-${++mocks.reads}"`,
    profileContext: CONTEXT,
  }),
}));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminPolicyDefaults: () => ({ data: POLICY_DEFAULTS }),
  useViewerIsOwner: () => false,
  useAdminUserCapabilities: () => ({
    data: { available: true, account_downloads: true, request_usage: false },
  }),
  useUpdateUser: () => ({ mutateAsync: mocks.update, isPending: false }),
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
vi.mock("@/hooks/queries/admin/history", () => ({
  useAdminUserProfiles: () => ({ data: [{ id: "p1", name: "Main" }] }),
}));
vi.mock("@/hooks/queries/admin/userActivity", () => ({
  useAdminUserRequestUsage: () => ({ data: undefined }),
}));
vi.mock("@/hooks/queries/admin/requests", () => ({
  useRequestSettings: () => ({
    data: {
      requests_enabled: true,
      global_max_requests: 50,
      global_window_days: 7,
      global_auto_approval_enabled: true,
      force_dual_quality: false,
      updated_at: "2026-01-01T00:00:00Z",
    },
    isError: false,
    refetch: vi.fn(),
  }),
  useRequestUserLimit: () => ({
    data: { user_id: 7, limit_mode: "inherit", approval_mode: "inherit", etag: '"limit"' },
    isError: false,
    isLoading: false,
    refetch: vi.fn(),
  }),
  useRequestGroupLimit: (groupId?: number | null) => ({
    data: groupId
      ? { group_id: groupId, limit_mode: "inherit", approval_mode: "manual", etag: '"g"' }
      : undefined,
    isError: false,
    refetch: vi.fn(),
  }),
  useUpdateRequestUserLimit: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));

const GROUPS: AccessGroup[] = [
  {
    id: 3,
    name: "Kids",
    description: "",
    library_ids: null,
    max_playback_quality: "",
    download_allowed: true,
    download_transcode_allowed: true,
    transcode_allowed: true,
    audio_transcode_allowed: true,
    max_streams: 0,
    conditional_live_streams: -1,
    max_transcodes: 0,
    max_remote_stream_bitrate_kbps: 0,
    max_local_stream_bitrate_kbps: 0,
    max_profiles: 5,
    allowed_permissions: null,
    requests_allowed: true,
    is_default: false,
    member_count: 0,
    created_at: "2026-07-01T12:00:00Z",
    updated_at: "2026-07-01T12:00:00Z",
  },
  {
    id: 5,
    name: "Guests",
    description: "",
    library_ids: [],
    max_playback_quality: "1080p",
    download_allowed: false,
    download_transcode_allowed: false,
    transcode_allowed: false,
    audio_transcode_allowed: true,
    max_streams: 1,
    conditional_live_streams: -1,
    max_transcodes: 0,
    max_remote_stream_bitrate_kbps: 8000,
    max_local_stream_bitrate_kbps: 0,
    max_profiles: 2,
    allowed_permissions: [PERMISSION_MARKER_EDIT],
    requests_allowed: false,
    is_default: false,
    member_count: 0,
    created_at: "2026-07-01T12:00:00Z",
    updated_at: "2026-07-01T12:00:00Z",
  },
];
vi.mock("@/hooks/queries/admin/accessGroups", () => ({
  useAccessGroups: () => ({ data: GROUPS }),
}));
const LIBRARIES = [
  { id: 1, name: "Movies", enabled: true, type: "movies" },
  { id: 2, name: "TV", enabled: true, type: "series" },
] as Library[];
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => ({ data: LIBRARIES }),
}));

const USER: AdminUser = {
  id: 7,
  username: "taylor",
  email: "taylor@example.test",
  role: "user",
  permissions: [],
  enabled: true,
  library_ids: null,
  access_group_id: null,
  max_playback_quality: null,
  max_streams: null,
  reserved_live_streams: 0,
  conditional_live_streams: null,
  live_stream_priority: 50,
  max_transcodes: null,
  max_remote_stream_bitrate_kbps: null,
  max_local_stream_bitrate_kbps: null,
  transcode_allowed: null,
  audio_transcode_allowed: null,
  max_profiles: null,
  download_allowed: null,
  download_transcode_allowed: null,
  requests_allowed: null,
  password_login: true,
  password_change_required: false,
  is_owner: false,
  break_glass: false,
  local_password_allowed: true,
  effective_policy: {
    library_ids: null,
    max_playback_quality: "",
    max_streams: 0,
    conditional_live_streams: -1,
    max_transcodes: 0,
    max_remote_stream_bitrate_kbps: 0,
    max_local_stream_bitrate_kbps: 0,
    max_profiles: 4,
    transcode_allowed: true,
    audio_transcode_allowed: true,
    download_allowed: true,
    download_transcode_allowed: false,
    requests_allowed: true,
    permissions: [],
  },
  created_at: "2026-07-01T12:00:00Z",
  updated_at: "2026-07-01T12:00:00Z",
};

function mount(user: AdminUser = USER) {
  mocks.user = user;
  const editor: AdminUserEditor = { user, etag: '"cached"', profileContext: CONTEXT };
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <CardEditingProvider>
          <AccessTab user={user} editor={editor} manageable policyManageable available />
        </CardEditingProvider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
}

type Ui = ReturnType<typeof userEvent.setup>;

function card(title: string): HTMLElement {
  return screen.getByRole("region", { name: title });
}
async function edit(ui: Ui, title: string) {
  await ui.click(screen.getByRole("button", { name: `Edit ${title}` }));
  return card(title);
}
function segment(scope: HTMLElement, label: string) {
  return within(scope).getByRole("group", { name: label });
}
async function customize(ui: Ui, scope: HTMLElement, label: string) {
  await ui.click(within(segment(scope, label)).getByRole("button", { name: "Custom" }));
}
function lastBody(): UpdateUserRequest {
  const call = mocks.update.mock.calls.at(-1)?.[0] as { body: UpdateUserRequest } | undefined;
  if (!call) throw new Error("no save");
  return call.body;
}
/** Saves the card, waits for the PUT (the `times`-th one, when given), and returns its body. */
async function save(ui: Ui, scope: HTMLElement, times?: number) {
  await ui.click(within(scope).getByRole("button", { name: "Save" }));
  await waitFor(() =>
    times === undefined
      ? expect(mocks.update).toHaveBeenCalled()
      : expect(mocks.update).toHaveBeenCalledTimes(times),
  );
  return lastBody();
}

const conflict = () =>
  new V2ProblemError("updateAdminUser", {
    type: "https://silo.example/problems/precondition_failed",
    title: "Changed",
    status: 412,
    detail: "The user changed",
    instance: "/api/v2/admin/users/7",
  });

beforeEach(() => {
  stubRadixDom();
  mocks.update.mockReset().mockResolvedValue(undefined);
  mocks.reads = 0;
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

describe("card editing", () => {
  it("saves all three live stream allowances", async () => {
    const ui = userEvent.setup();
    mount();
    const playback = await edit(ui, "Playback & streaming");
    await customize(ui, playback, "Standard live streams");
    await ui.click(within(playback).getByRole("combobox", { name: "Standard live streams" }));
    await ui.click(await screen.findByRole("option", { name: "Up to" }));
    for (const [name, value] of [
      ["Standard live streams", "3"],
      ["Reserved live streams", "1"],
      ["Live stream priority", "80"],
    ] as const) {
      const field = within(playback).getByRole("spinbutton", { name });
      await ui.clear(field);
      await ui.type(field, value);
    }
    expect(await save(ui, playback)).toEqual({
      conditional_live_streams: 3,
      reserved_live_streams: 1,
      live_stream_priority: 80,
    });
  });

  it("keeps the draft after a 412 and waits for Reload and review", async () => {
    const ui = userEvent.setup();
    mocks.update.mockRejectedValueOnce(conflict()).mockResolvedValue(undefined);
    mount();
    const signIn = await edit(ui, "Sign-in & role");
    const username = within(signIn).getByLabelText("Username");
    await ui.clear(username);
    await ui.type(username, "My draft");
    await ui.click(within(signIn).getByRole("button", { name: "Save" }));

    expect(
      await within(signIn).findByText(
        "Another admin changed this account after you started. Your edits are kept.",
      ),
    ).toBeInTheDocument();
    expect(username).toHaveValue("My draft");
    expect(within(signIn).getByRole("button", { name: "Save" })).toBeDisabled();

    // Meanwhile another admin changed the email, a field this draft never touched.
    mocks.user = { ...USER, email: "other-admin@example.test" };
    await ui.click(within(signIn).getByRole("button", { name: "Reload and review" }));
    await waitFor(() => expect(within(signIn).getByRole("button", { name: "Save" })).toBeEnabled());
    expect(username).toHaveValue("My draft");
    // The untouched field follows the newer account instead of reverting it.
    expect(within(signIn).getByLabelText("Email")).toHaveValue("other-admin@example.test");
    expect(within(signIn).getByText("1 unsaved change · Username")).toBeInTheDocument();
    await save(ui, signIn, 2);
    expect(mocks.update.mock.calls[0]![0].editor.etag).toBe('"cached"');
    expect(mocks.update.mock.calls[1]![0]).toMatchObject({
      editor: { etag: '"read-1"' },
      body: { username: "My draft" },
    });
    expect(lastBody()).toEqual({ username: "My draft" });
  });
});

describe("Library access", () => {
  it("rebases permission switches onto a reloaded account", async () => {
    const ui = userEvent.setup();
    mocks.update.mockRejectedValueOnce(conflict()).mockResolvedValue(undefined);
    mount();
    const library = await edit(ui, "Library access");
    await ui.click(within(library).getByRole("switch", { name: "Marker editing" }));
    await ui.click(within(library).getByRole("button", { name: "Save" }));
    await within(library).findByText(/Another admin changed this account/);

    mocks.user = { ...USER, permissions: [PERMISSION_METADATA_CURATION] };
    await ui.click(within(library).getByRole("button", { name: "Reload and review" }));
    await waitFor(() =>
      expect(within(library).getByRole("button", { name: "Save" })).toBeEnabled(),
    );
    expect(within(library).getByRole("switch", { name: "Metadata curation" })).toBeChecked();
    expect(await save(ui, library, 2)).toEqual({
      permissions: [PERMISSION_MARKER_EDIT, PERMISSION_METADATA_CURATION].sort(),
    });
  });

  it("switches library_ids between the group's set and a chosen list", async () => {
    const ui = userEvent.setup();
    mount({ ...USER, access_group_id: 3 });
    const library = await edit(ui, "Library access");
    const inherit = within(library).getByRole("radio", { name: /Use the group's libraries/ });
    expect(inherit).toBeChecked();
    await ui.click(within(library).getByRole("radio", { name: "Choose for this account" }));
    // Starts from what the account sees now: every library.
    expect(within(library).getByRole("checkbox", { name: "Movies" })).toBeChecked();
    await ui.click(within(library).getByRole("checkbox", { name: "TV" }));
    expect(within(library).getByText("1 unsaved change · Libraries")).toBeInTheDocument();
    expect(await save(ui, library, 1)).toEqual({ library_ids: [1] });

    cleanup();
    mocks.update.mockClear();
    mount({
      ...USER,
      library_ids: [2],
      effective_policy: { ...USER.effective_policy, library_ids: [2] },
    });
    const again = await edit(ui, "Library access");
    await ui.click(within(again).getByRole("radio", { name: /Use the server default/ }));
    expect(await save(ui, again, 1)).toEqual({ library_ids: null });
  });
});

describe("sources and inherited values", () => {
  it("treats a cleared limit box as unsaved rather than as unlimited", async () => {
    const ui = userEvent.setup();
    mount();
    const playback = await edit(ui, "Playback & streaming");
    await customize(ui, playback, "Total streams");
    const streams = within(playback).getByRole("spinbutton", { name: "Total streams" });
    await ui.clear(streams);
    expect(
      within(playback).getByText("Enter a whole number, or switch back to Default."),
    ).toBeInTheDocument();
    expect(within(playback).getByRole("button", { name: "Save" })).toBeDisabled();
    await ui.type(streams, "3");
    expect(await save(ui, playback)).toEqual({ max_streams: 3 });
  });

  it("says what the total leaves of video transcoding, by default and with no limit of its own", async () => {
    const ui = userEvent.setup();
    mount({
      ...USER,
      max_streams: 2,
      effective_policy: { ...USER.effective_policy, max_streams: 2 },
    });
    const playback = await edit(ui, "Playback & streaming");
    expect(
      within(segment(playback, "Video transcoding")).getByRole("button", {
        name: "Default · Up to 2 at a time",
      }),
    ).toBeVisible();
    await customize(ui, playback, "Video transcoding");
    expect(
      within(playback).getByText("Total streams is 2, so no more than that can play."),
    ).toBeVisible();
    // What is saved is what was chosen, not what the total leaves of it.
    expect(await save(ui, playback)).toEqual({ transcode_allowed: true, max_transcodes: 0 });
  });
});

describe("Playback view description", () => {
  it("does not claim every limit is inherited while the account reserves live streams", async () => {
    mount({ ...USER, access_group_id: 3, reserved_live_streams: 2 });
    const playback = await screen.findByRole("region", { name: "Playback & streaming" });
    expect(
      within(playback).getByText("1 limit set for this account; the rest follow Kids."),
    ).toBeInTheDocument();
    expect(within(playback).queryByText("Every limit follows Kids.")).not.toBeInTheDocument();
  });

  it("does not claim every limit is inherited with a non-default live stream priority", async () => {
    mount({ ...USER, live_stream_priority: 40 });
    const playback = await screen.findByRole("region", { name: "Playback & streaming" });
    expect(
      within(playback).getByText(
        "1 limit set for this account; the rest follow the server default.",
      ),
    ).toBeInTheDocument();
    expect(
      within(playback).queryByText("Every limit follows the server default."),
    ).not.toBeInTheDocument();
  });

  it("keeps the inherited sentence for a plain account", async () => {
    mount();
    const playback = await screen.findByRole("region", { name: "Playback & streaming" });
    expect(
      within(playback).getByText("Every limit follows the server default."),
    ).toBeInTheDocument();
  });
});
