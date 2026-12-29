// @vitest-environment jsdom
import { cleanup, fireEvent, screen, waitFor } from "@testing-library/react";
import { Route, Routes } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";
import LiveTvSettings from "@/pages/admin-settings/LiveTvSettings";
import { ProfileTvAccessDialog } from "@/pages/admin-users/detail/profiles/ProfileTvAccessDialog";

import { lineupReads } from "./adminChannelServer.test-support";
import {
  renderTvPage,
  reply,
  TEST_AUTHORITY,
  tvChannel,
  tvCollection,
} from "./adminTv.test-support";
import AdminTvCollectionDetail from "./AdminTvCollectionDetail";
import { LiveOffNotice } from "./live/LiveNotices";

vi.mock("sonner", () => ({ toast: { error: vi.fn(), success: vi.fn() } }));
vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => TEST_AUTHORITY,
  isCapturedProfileAuthorityActive: () => true,
}));
vi.mock("@/hooks/useAuth", () => ({ useAuth: () => ({ user: { id: 1 } }) }));
// The guard needs a data router; these tests never navigate away.
vi.mock("@/components/UnsavedChangesGuard", () => ({ UnsavedChangesGuard: () => null }));

const page = (items: unknown[]) => ({ items, page: { has_more: false } });

/** The reads a page makes beside the ones a test is about: no grants, no accounts. */
const BACKGROUND: Record<string, (options: unknown) => unknown> = {
  "GET /api/v2/admin/tv/collections/{collection_id}/profiles": (options) =>
    reply(options, { collection_id: "3", profiles: [] }),
  "GET /api/v2/admin/users": (options) => reply(options, page([])),
};

function serve(answers: Record<string, (options: unknown) => unknown>) {
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    const answer = answers[op] ?? BACKGROUND[op];
    if (!answer) throw new Error(`unexpected ${op}`);
    return answer(options);
  }) as never);
}

function sentAll(op: string) {
  return vi
    .mocked(v2)
    .mock.calls.filter(([key]) => key === op)
    .map(([, options]) => options as { body?: unknown; headers?: Record<string, string> });
}

function sent(op: string) {
  const call = vi.mocked(v2).mock.calls.find(([key]) => key === op);
  return call?.[1] as { body?: unknown; headers?: Record<string, string> } | undefined;
}

beforeEach(() => {
  vi.mocked(v2).mockReset();
  stubRadixDom();
});
afterEach(cleanup);

it("saves a reordered collection as its whole channel list", async () => {
  const put = "PUT /api/v2/admin/tv/collections/{collection_id}/contents";
  const collection = tvCollection({ channel_ids: ["1", "2", "3"] });
  serve({
    "GET /api/v2/admin/tv/collections/{collection_id}": (options) =>
      reply(options, collection, { ETag: '"k1"' }),
    ...lineupReads(() => [
      tvChannel({ id: "1", name: "Alpha" }),
      tvChannel({ id: "2", name: "Bravo" }),
      tvChannel({ id: "3", name: "Charlie" }),
    ]),
    [put]: (options) =>
      reply(options, { ...collection, channel_ids: ["1", "3", "2"] }, { ETag: '"k2"' }),
  });
  renderTvPage(
    <AdminTvCollectionDetail />,
    "/admin/live/collections/:id",
    "/admin/live/collections/3",
  );

  fireEvent.click(await screen.findByRole("button", { name: "Move Charlie up" }));
  expect(screen.getByText("Charlie moved to position 2 of 3")).toBeInTheDocument();
  fireEvent.click(screen.getByRole("button", { name: "Save" }));

  await waitFor(() => expect(sent(put)).toBeDefined());
  expect(sent(put)).toMatchObject({
    body: { channel_ids: ["1", "3", "2"] },
    headers: { "If-Match": '"k1"' },
  });
});

it.each(["discarded", "typed back"])(
  "drops a failed save's error once the edit is %s",
  async (how) => {
    serve({
      "GET /api/v2/admin/tv/collections/{collection_id}": (options) =>
        reply(options, tvCollection(), { ETag: '"k1"' }),
      ...lineupReads(() => []),
      "PATCH /api/v2/admin/tv/collections/{collection_id}": () =>
        Promise.reject(v2Problem(500, "internal_error", "The save broke.")),
    });
    renderTvPage(
      <AdminTvCollectionDetail />,
      "/admin/live/collections/:id",
      "/admin/live/collections/3",
    );

    fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Desk" } });
    fireEvent.click(screen.getByRole("button", { name: "Save" }));
    expect(await screen.findByText("The save broke.")).toBeVisible();
    if (how === "discarded") fireEvent.click(screen.getByRole("button", { name: "Discard" }));
    else fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Kids" } });

    // Nothing is left to save, so nothing offers to save it again.
    expect(screen.getByLabelText("Name")).toHaveValue("Kids");
    expect(screen.queryByText("The save broke.")).toBeNull();
    expect(screen.queryByRole("region", { name: "Save collection" })).toBeNull();
  },
);

it("checks only the selected profile and protects its unsaved TV permissions on close", async () => {
  const path = "/api/v2/admin/tv/access/users/{user_id}/profiles/{profile_id}";
  const explain = "GET /api/v2/admin/tv/access/explain";
  const subject = { kind: "profile", user_id: "5", profile_id: "p2", name: "Sam", child: true };
  let fails = true;
  serve({
    [`GET ${path}`]: (options) =>
      reply(
        options,
        {
          subject,
          mode: "restricted",
          allowances: [
            {
              target: { kind: "collection", collection_id: "3" },
              collection_name: "Kids",
              channels: 8,
            },
          ],
        },
        { ETag: '"g1"' },
      ),
    [explain]: (options) =>
      reply(options, {
        mode: "restricted",
        user: { name: "Lee" },
        profile: subject,
        allowed: true,
        channels: 8,
        allowances: [],
      }),
    [`PUT ${path}`]: (options) =>
      fails
        ? Promise.reject(v2Problem(503, "dependency_unavailable", "Try later."))
        : reply(options, { subject, mode: "restricted", allowances: [] }, { ETag: '"g2"' }),
  });
  const onClose = vi.fn();
  renderTvPage(
    <ProfileTvAccessDialog userId={5} profile={{ id: "p2", name: "Sam" }} onClose={onClose} />,
  );
  const remove = await screen.findByRole("button", { name: "Remove Collection: Kids" });
  expect(sentAll(explain)).toHaveLength(0);
  fireEvent.click(screen.getByRole("button", { name: "Check access" }));
  expect(await screen.findByText(/Can access Live \(8 channels\)/)).toBeVisible();
  expect(sent(explain)).toMatchObject({ query: { user_id: "5", profile_id: "p2" } });
  // The removal cannot be saved: closing asks about it before it is lost.
  fireEvent.click(remove);
  expect(await screen.findByText("Try later.")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Close" }));
  expect(await screen.findByRole("alertdialog")).toBeVisible();
  expect(onClose).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  fails = false;
  fireEvent.click(await screen.findByRole("button", { name: "Save permissions" }));
  await waitFor(() => expect(sentAll(`PUT ${path}`)).toHaveLength(2));
  expect(sent(`PUT ${path}`)).toMatchObject({
    path: { user_id: "5", profile_id: "p2" },
    body: { allowances: [] },
    headers: { "If-Match": '"g1"' },
  });
});

/** A collection page whose channel list another admin changes before the first save lands. */
function serveContestedCollection(theirIds: string[], channelsAfter: string[]) {
  const put = "PUT /api/v2/admin/tv/collections/{collection_id}/contents";
  const names: Record<string, string> = { "1": "Alpha", "2": "Bravo", "3": "Charlie" };
  let reads = 0;
  let writes = 0;
  serve({
    "GET /api/v2/admin/tv/collections/{collection_id}": (options) =>
      reads++ === 0
        ? reply(options, tvCollection({ channel_ids: ["1", "2", "3"] }), { ETag: '"k1"' })
        : reply(options, tvCollection({ channel_ids: theirIds }), { ETag: '"k2"' }),
    // The lineup as it is once the collection has been read again.
    ...lineupReads(() =>
      (reads > 1 ? channelsAfter : ["1", "2", "3"]).map((id) =>
        tvChannel({ id, name: names[id]! }),
      ),
    ),
    [put]: (options) =>
      writes++ === 0
        ? Promise.reject(v2Problem(412, "precondition_failed", "stale"))
        : reply(
            options,
            tvCollection({
              channel_ids: (options as { body: { channel_ids: string[] } }).body.channel_ids,
            }),
            { ETag: '"k3"' },
          ),
  });
  return put;
}

const listed = () =>
  screen
    .getAllByRole("button", { name: /^Remove / })
    .map((button) => button.getAttribute("aria-label")!.replace("Remove ", ""));

it("shows the other admin's channel list after a conflict and puts this one back only on request", async () => {
  const put = serveContestedCollection(["3", "2", "1"], ["1", "2", "3"]);
  renderTvPage(
    <AdminTvCollectionDetail />,
    "/admin/live/collections/:id",
    "/admin/live/collections/3",
  );

  fireEvent.click(await screen.findByRole("button", { name: "Remove Bravo" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  fireEvent.click(await screen.findByRole("button", { name: "Reload latest version" }));

  // Their list, not a merge of the two, and nothing to save yet.
  await screen.findByText(/The latest version is shown below/);
  expect(listed()).toEqual(["Charlie", "Bravo", "Alpha"]);
  expect(screen.queryByRole("button", { name: "Save" })).toBeNull();

  fireEvent.click(screen.getByRole("button", { name: "Use my list" }));
  expect(listed()).toEqual(["Alpha", "Charlie"]);
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(sentAll(put)).toHaveLength(2));
  expect(sentAll(put)[1]).toMatchObject({
    body: { channel_ids: ["1", "3"] },
    headers: { "If-Match": '"k2"' },
  });
});

it("marks a listed channel that was deleted elsewhere and will not save the list with it", async () => {
  // The other admin deleted Bravo, which took it out of the collection; this
  // admin's unsaved order still names it.
  const put = serveContestedCollection(["1", "3"], ["1", "3"]);
  renderTvPage(
    <AdminTvCollectionDetail />,
    "/admin/live/collections/:id",
    "/admin/live/collections/3",
  );

  fireEvent.click(await screen.findByRole("button", { name: "Move Charlie up" }));
  fireEvent.click(screen.getByRole("button", { name: "Move Charlie up" }));
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  fireEvent.click(await screen.findByRole("button", { name: "Reload latest version" }));
  fireEvent.click(await screen.findByRole("button", { name: "Use my list" }));

  expect(await screen.findByText(/1 channel was deleted/)).toBeVisible();
  expect(screen.getByText("Deleted channel 2")).toBeVisible();
  expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();

  fireEvent.click(screen.getByRole("button", { name: "Remove deleted channels" }));
  expect(screen.queryByText(/was deleted/)).toBeNull();
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(sentAll(put)).toHaveLength(2));
  expect(sentAll(put)[1]).toMatchObject({ body: { channel_ids: ["3", "1"] } });
});

it("enables live sources from the settings link on a new server and saves each switch independently", async () => {
  const patch = "PATCH /api/v2/admin/tv/settings";
  const settings = {
    enabled: false,
    live_enabled: false,
    scratch_max_bytes: 16 * 2 ** 30,
    timeshift_window_seconds: 1800,
  };
  serve({
    "GET /api/v2/admin/tv/settings": (options) => reply(options, settings, { ETag: '"s1"' }),
    [patch]: (options) =>
      reply(options, { ...settings, enabled: true, live_enabled: true }, { ETag: '"s2"' }),
  });
  renderTvPage(
    <Routes>
      <Route path="/admin/live/sources" element={<LiveOffNotice />} />
      <Route path="/admin/settings/live-tv" element={<LiveTvSettings />} />
    </Routes>,
    "/*",
    "/admin/live/sources",
  );
  fireEvent.click(await screen.findByRole("link", { name: "Enable it in settings" }));
  const tv = await screen.findByRole("switch", { name: "Enable Live" });
  const live = screen.getByRole("switch", { name: "Enable live sources" });
  expect(tv).not.toBeChecked();
  expect(live).not.toBeChecked();
  fireEvent.click(tv);
  expect(live).not.toBeChecked();
  fireEvent.click(live);
  expect(sent(patch)).toBeUndefined();
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: "Save" })).toBeNull());
  expect(sent(patch)?.body).toEqual({ enabled: true, live_enabled: true });
  expect(sent(patch)?.headers).toEqual({ "If-Match": '"s1"' });

  fireEvent.click(live);
  expect(tv).toBeChecked();
  fireEvent.click(screen.getByRole("button", { name: "Save" }));
  await waitFor(() => expect(sentAll(patch)).toHaveLength(2));
  expect(sentAll(patch)[1]?.body).toEqual({ live_enabled: false });
  expect(sentAll(patch)[1]?.headers).toEqual({ "If-Match": '"s2"' });
});
