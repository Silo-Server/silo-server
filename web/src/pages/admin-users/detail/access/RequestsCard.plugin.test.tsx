import { useQueryClient } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";
import type { AdminUser } from "@/api/types";
import {
  json,
  problem,
  RequestTestApp,
  requestServer,
} from "@/components/requests/requestSystem.test-support";
import { adminKeys } from "@/hooks/queries/keys";
import { POLICY_DEFAULTS } from "@/test/policyDefaults";
import { stubRadixDom } from "../adminUserTab.test-support";
import { CardEditingProvider } from "../cardEditing";
import { AccessTab } from "./AccessTab";

vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminPolicyDefaults: () => ({ data: POLICY_DEFAULTS }),
  useViewerIsOwner: () => true,
  useAdminUserCapabilities: () => ({
    data: { available: true, account_downloads: true, request_usage: false },
  }),
  useUpdateUser: () => ({ mutateAsync: vi.fn(), isPending: false }),
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
vi.mock("@/hooks/queries/admin/history", () => ({ useAdminUserProfiles: () => ({ data: [] }) }));
vi.mock("@/hooks/queries/admin/userActivity", () => ({
  useAdminUserRequestUsage: () => ({ data: undefined }),
}));
vi.mock("@/hooks/queries/admin/accessGroups", () => ({ useAccessGroups: () => ({ data: [] }) }));
vi.mock("@/hooks/queries/admin/libraries", () => ({ useAdminLibraries: () => ({ data: [] }) }));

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

const plugin = { plugin_id: "a.plugin", capability_id: "requests" };
const PERMISSIONS = "/admin/request-permissions/a.plugin/requests";
const tagged = (etag: string) => ({ ETag: `"${etag}"` });
const extra = (level: string) => ({
  permission: "extra",
  media_type: "movie",
  level,
  limit_mode: "inherit",
  max_requests: null,
  window_days: null,
});

beforeEach(() => stubRadixDom());
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

const system = () =>
  json(
    { active: plugin, share_requester_email: false, ready: true, available: [] },
    200,
    tagged("system"),
  );

function serve(routes: Parameters<typeof requestServer>[0]) {
  return requestServer({
    "GET /admin/request-settings": () =>
      json(
        {
          requests_enabled: true,
          global_max_requests: 50,
          global_window_days: 7,
          global_auto_approval_enabled: true,
          force_dual_quality: false,
          updated_at: "2026-01-01T00:00:00Z",
        },
        200,
        tagged("settings"),
      ),
    "GET /admin/request-users/7/limit": () =>
      json({ user_id: 7, limit_mode: "inherit", approval_mode: "inherit" }, 200, tagged("limit")),
    "GET /admin/request-system": system,
    [`GET ${PERMISSIONS}`]: () =>
      json(
        {
          ...plugin,
          media_types: ["movie"],
          permissions: [
            {
              key: "extra",
              shared: false,
              name: "Extra",
              description: "",
              media_types: ["movie"],
              suggested: "off",
            },
          ],
          suggestions_accepted: true,
        },
        200,
        tagged("catalog"),
      ),
    [`GET ${PERMISSIONS}/settings/server`]: () => json({ settings: [] }, 200, tagged("server")),
    [`GET ${PERMISSIONS}/settings/users/7`]: () =>
      json({ settings: [extra("allowed")] }, 200, tagged("own")),
    ...routes,
  });
}

function ReadSystemAgain() {
  const client = useQueryClient();
  return (
    <button onClick={() => void client.invalidateQueries({ queryKey: adminKeys.requestSystem() })}>
      Read the system again
    </button>
  );
}

function open() {
  const editor = { user: USER, etag: '"user"', profileContext: { profileId: "owner" } } as never;
  render(
    <RequestTestApp>
      <CardEditingProvider>
        <AccessTab user={USER} editor={editor} manageable policyManageable available />
      </CardEditingProvider>
      <ReadSystemAgain />
    </RequestTestApp>,
  );
}

const card = () => screen.getByRole("region", { name: "Requests" });

it("starts a second edit from what is saved by then, not from the first one's start", async () => {
  let stored = "allowed";
  let limit: object = { user_id: 7, limit_mode: "inherit", approval_mode: "inherit" };
  const server = serve({
    "GET /admin/request-users/7/limit": () => json(limit, 200, tagged("limit")),
    "PUT /admin/request-users/7/limit": (body) => {
      limit = { user_id: 7, ...(body as object) };
      return json(limit, 200, tagged("limit-2"));
    },
    [`GET ${PERMISSIONS}/settings/users/7`]: () =>
      json({ settings: [extra(stored)] }, 200, tagged(stored)),
    [`PUT ${PERMISSIONS}/settings/users/7`]: (body) => json(body, 200, tagged("saved")),
  });
  open();
  const edit = () => screen.getByRole("button", { name: "Edit Requests" });
  const save = () => fireEvent.click(within(card()).getByRole("button", { name: "Save" }));
  await within(card()).findByText("Allowed");

  // One administrator changes the approval; another turns the permission off meanwhile.
  fireEvent.click(edit());
  stored = "off";
  fireEvent.keyDown(within(card()).getAllByRole("combobox")[0]!, { key: "ArrowDown" });
  fireEvent.click((await screen.findAllByRole("option")).at(-1)!);
  save();
  await waitFor(() => expect(server.sent("PUT /admin/request-users/7/limit")).toHaveLength(1));
  await within(card()).findByText("Off");
  await waitFor(() => expect(edit()).toBeEnabled());

  fireEvent.click(edit());
  expect(await within(card()).findByRole("combobox", { name: "Access" })).toHaveTextContent("Off");
  expect(card().querySelector('[data-changed="true"]')).toBeNull();
  save();
  await act(async () => {});
  expect(server.sent(`PUT ${PERMISSIONS}/settings/users/7`)).toEqual([]);
});

it("says when it can't tell which system runs requests, and asks again on retry", async () => {
  let answer = () => problem("internal", 500);
  const server = serve({ "GET /admin/request-system": () => answer() });
  open();
  const alert = await within(card()).findByRole("alert");
  answer = system;
  fireEvent.click(within(alert).getByRole("button", { name: "Retry" }));
  expect(await within(card()).findByText("Allowed")).toBeInTheDocument();
  expect(within(card()).queryByRole("alert")).toBeNull();
  // Nothing was read about the permissions of a system nobody named.
  expect(server.calls.filter((call) => call.route.includes("undefined"))).toEqual([]);
});

it("lets go of permission edits when another plugin takes over", async () => {
  const SECOND = PERMISSIONS.replace("a.plugin", "b.plugin");
  let running = plugin;
  serve({
    "GET /admin/request-system": () =>
      json(
        { active: running, share_requester_email: false, ready: true, available: [] },
        200,
        tagged("system"),
      ),
    [`GET ${SECOND}`]: () =>
      json(
        {
          ...plugin,
          plugin_id: "b.plugin",
          media_types: ["movie"],
          permissions: [],
          suggestions_accepted: true,
        },
        200,
        tagged("second"),
      ),
    [`GET ${SECOND}/settings/server`]: () => json({ settings: [] }, 200, tagged("server")),
    [`GET ${SECOND}/settings/users/7`]: () => json({ settings: [] }, 200, tagged("own")),
  });
  open();
  await within(card()).findByText("Allowed");
  fireEvent.click(screen.getByRole("button", { name: "Edit Requests" }));
  fireEvent.keyDown(await within(card()).findByRole("combobox", { name: "Access" }), {
    key: "ArrowDown",
  });
  fireEvent.click(await screen.findByRole("option", { name: "Off" }));
  expect(card().querySelector('[data-changed="true"]')).not.toBeNull();

  running = { ...plugin, plugin_id: "b.plugin" };
  fireEvent.click(screen.getByText("Read the system again"));
  await waitFor(() =>
    expect(within(card()).queryByRole("combobox", { name: "Access" })).toBeNull(),
  );
  expect(card().querySelector('[data-changed="true"]')).toBeNull();
  expect(within(card()).getByRole("button", { name: "Save" })).toBeDisabled();
});
