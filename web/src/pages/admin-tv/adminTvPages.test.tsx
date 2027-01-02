// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { createMemoryRouter, RouterProvider } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { stubRadixDom } from "@/pages/adminPage.test-support";

import { channelListServer, emptyRead } from "./adminChannelServer.test-support";
import {
  channelRows,
  reply,
  TEST_AUTHORITY,
  tvChannel,
  tvCollection,
} from "./adminTv.test-support";
import AdminTvChannelEditor from "./AdminTvChannelEditor";
import AdminTvChannels from "./AdminTvChannels";
import AdminTvCollectionDetail from "./AdminTvCollectionDetail";
import AdminTvCollections from "./AdminTvCollections";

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
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useAdminLibraries: () => ({ data: [], isError: false }),
}));
vi.mock("@/hooks/queries/admin/collections", () => ({
  useAdminCollections: () => ({ data: [], isLoading: false }),
}));
vi.mock("@/components/ui/facet-value-picker", () => ({ FacetValuePicker: () => null }));

/** Renders the real routes under a data router, so the unsaved-changes guard is the real one. */
function open(entry: string) {
  const router = createMemoryRouter(
    [
      { path: "/admin/live/channels", element: <AdminTvChannels /> },
      { path: "/admin/live/channels/:id", element: <AdminTvChannelEditor /> },
      { path: "/admin/live/collections", element: <AdminTvCollections /> },
      { path: "/admin/live/collections/:id", element: <AdminTvCollectionDetail /> },
    ],
    { initialEntries: [entry] },
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <RouterProvider router={router} />
    </QueryClientProvider>,
  );
  return router;
}

function calls(op: string) {
  return vi
    .mocked(v2)
    .mock.calls.filter(([key]) => key === op)
    .map(([, options]) => options as unknown as { path?: unknown; body?: unknown });
}

beforeEach(() => {
  stubRadixDom();
  vi.mocked(v2).mockReset();
});
afterEach(cleanup);

it("leaves a deleted channel without asking about the edits that went with it", async () => {
  const remove = "DELETE /api/v2/admin/tv/channels/{channel_id}";
  let deleted = false;
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (op === "GET /api/v2/admin/tv/channels/{channel_id}")
      return reply(options, tvChannel(), { ETag: '"c1"' });
    if (op === "GET /api/v2/admin/tv/channels")
      return channelListServer(deleted ? [] : [tvChannel()]).answer(options);
    if (op.startsWith("GET ")) return emptyRead(op, options);
    if (op !== remove) throw new Error(op);
    deleted = true;
    return reply(options, undefined);
  }) as never);
  const router = open("/admin/live/channels/7");

  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Unsaved name" } });
  fireEvent.click(screen.getByRole("button", { name: "Delete channel" }));
  const confirm = (await screen.findAllByRole("button", { name: "Delete channel" })).find(
    (button) => button.closest("[role=alertdialog]"),
  )!;
  fireEvent.click(confirm);

  await waitFor(() => expect(router.state.location.pathname).toBe("/admin/live/channels"));
  expect(screen.queryByText("Discard unsaved changes?")).toBeNull();
  expect(calls(remove)).toHaveLength(1);
  expect(await screen.findByText("Add your first channel")).toBeVisible();
});

it("offers the reload when a delete finds the channel changed, and deletes after it", async () => {
  const remove = "DELETE /api/v2/admin/tv/channels/{channel_id}";
  let reads = 0;
  let attempts = 0;
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (op === "GET /api/v2/admin/tv/channels/{channel_id}") {
      const etag = reads++ === 0 ? '"c1"' : '"c2"';
      return reply(options, tvChannel({ etag }), { ETag: etag });
    }
    if (op.startsWith("GET ")) return emptyRead(op, options);
    if (op !== remove) throw new Error(op);
    return attempts++ === 0
      ? Promise.reject(v2Problem(412, "precondition_failed", "stale"))
      : reply(options, undefined);
  }) as never);
  const router = open("/admin/live/channels/7");
  const confirmDelete = async () => {
    fireEvent.click(await screen.findByRole("button", { name: "Delete channel" }));
    fireEvent.click(
      (await screen.findAllByRole("button", { name: "Delete channel" })).find((button) =>
        button.closest("[role=alertdialog]"),
      )!,
    );
  };

  await confirmDelete();
  fireEvent.click(await screen.findByRole("button", { name: "Reload latest version" }));
  await waitFor(() => expect(screen.queryByRole("button", { name: /Reload latest/ })).toBeNull());
  expect(screen.queryByRole("alertdialog")).toBeNull();

  await confirmDelete();
  await waitFor(() => expect(router.state.location.pathname).toBe("/admin/live/channels"));
  const sent = calls(remove) as { headers?: Record<string, string> }[];
  expect(sent.map((options) => options.headers?.["If-Match"])).toEqual(['"c1"', '"c2"']);
});

it("leaves a deleted collection without asking about the edits that went with it", async () => {
  const remove = "DELETE /api/v2/admin/tv/collections/{collection_id}";
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (op === "GET /api/v2/admin/tv/collections/{collection_id}")
      return reply(options, tvCollection(), { ETag: '"k1"' });
    if (op.startsWith("GET ")) return emptyRead(op, options);
    if (op !== remove) throw new Error(op);
    return reply(options, undefined);
  }) as never);
  const router = open("/admin/live/collections/3");

  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Unsaved name" } });
  fireEvent.click(screen.getByRole("button", { name: "Delete collection" }));
  const confirm = (await screen.findAllByRole("button", { name: "Delete collection" })).find(
    (button) => button.closest("[role=alertdialog]"),
  )!;
  fireEvent.click(confirm);

  await waitFor(() => expect(router.state.location.pathname).toBe("/admin/live/collections"));
  expect(screen.queryByText("Discard unsaved changes?")).toBeNull();
  expect(await screen.findByText("No collections yet")).toBeVisible();
});

/** The channel list page over three channels; `onDelete` answers each delete by channel id. */
function serveList(onDelete: (id: string) => Promise<unknown>) {
  const remove = "DELETE /api/v2/admin/tv/channels/{channel_id}";
  const left = new Map(
    [
      ["1", "Alpha"],
      ["2", "Bravo"],
      ["3", "Charlie"],
    ].map(([id, name]) => [id!, tvChannel({ id, name, number: id, etag: `"e${id}"` })]),
  );
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (op === "GET /api/v2/admin/tv/channels")
      return channelListServer([...left.values()]).answer(options);
    if (op === "GET /api/v2/admin/tv/settings")
      return reply(options, { enabled: true }, { ETag: '"s1"' });
    if (op.startsWith("GET ")) return emptyRead(op, options);
    if (op !== remove) throw new Error(op);
    const id = (options as { path: { channel_id: string } }).path.channel_id;
    return onDelete(id).then(() => {
      left.delete(id);
    });
  }) as never);
  return remove;
}

async function confirmBulkDelete() {
  fireEvent.click(await screen.findByRole("checkbox", { name: "Select all shown" }));
  fireEvent.click(screen.getByRole("button", { name: "Delete" }));
  return (await screen.findAllByRole("button", { name: "Delete" })).find((button) =>
    button.closest("[role=alertdialog]"),
  )!;
}

it("says how far a bulk delete got when it stops, and keeps the rest selected", async () => {
  const remove = serveList((id) =>
    id === "2" ? Promise.reject(v2Problem(412, "precondition_failed", "stale")) : Promise.resolve(),
  );
  open("/admin/live/channels");
  fireEvent.click(await confirmBulkDelete());

  const stopped = await screen.findByText(/Deleted 1 of 3 channels before stopping/);
  expect(stopped).toHaveTextContent("Bravo was modified elsewhere");
  expect(stopped).not.toHaveTextContent("nothing was changed");
  // It did not go on to the third channel.
  expect(calls(remove)).toHaveLength(2);
  await waitFor(() => expect(screen.queryByText("Alpha")).toBeNull());
  // Bravo, whose selected version is gone, is let go; the one not reached stays.
  expect(screen.getByText("1 selected")).toBeVisible();
  expect(screen.queryByRole("alertdialog")).toBeNull();
});

it("sends each channel of a bulk delete once however often Delete is pressed", async () => {
  let release = () => {};
  const held = new Promise<void>((resolve) => {
    release = resolve;
  });
  const remove = serveList(() => held);
  open("/admin/live/channels");
  const confirm = await confirmBulkDelete();
  fireEvent.click(confirm);
  fireEvent.click(confirm);

  // The dialog stays up with its button off while the deletes run.
  await waitFor(() => expect(confirm).toBeDisabled());
  expect(screen.getByRole("alertdialog")).toBeVisible();
  release();
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  expect(calls(remove).map((options) => options.path)).toEqual([
    { channel_id: "1" },
    { channel_id: "2" },
    { channel_id: "3" },
  ]);
});

it("counts selected channels a search no longer lists, and says when Turn on has nothing to do", async () => {
  const bulk = "PATCH /api/v2/admin/tv/channels/bulk";
  serveList(() => Promise.resolve());
  open("/admin/live/channels");
  fireEvent.click(await screen.findByRole("checkbox", { name: "Select all shown" }));
  fireEvent.change(screen.getByLabelText("Search channels"), { target: { value: "alp" } });

  // The server lists only Alpha now. Bravo and Charlie are still selected, and the page says so.
  expect(await screen.findByText("2 on other pages")).toBeVisible();
  expect(screen.getByText("3 selected")).toBeVisible();
  expect(channelRows()).toHaveLength(1);
  fireEvent.click(screen.getByRole("button", { name: "Delete" }));
  const dialog = await screen.findByRole("alertdialog");
  expect(within(dialog).getByText("2 on other pages")).toBeVisible();
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));

  // Every fixture channel is on already.
  fireEvent.click(screen.getByRole("button", { name: "Enable" }));
  expect(await screen.findByText(/All selected channels are already enabled/)).toBeVisible();
  expect(calls(bulk)).toHaveLength(0);
});

it("sets the guide filter for a new collection, and hands focus back when the dialog is dismissed", async () => {
  const create = "POST /api/v2/admin/tv/collections";
  vi.mocked(v2).mockImplementation(((op: string, options: unknown) => {
    if (op === "GET /api/v2/admin/tv/collections/{collection_id}")
      return reply(options, tvCollection({ id: "9" }), { ETag: '"k1"' });
    if (op.startsWith("GET ")) return emptyRead(op, options);
    if (op !== create) throw new Error(op);
    return reply(options, tvCollection({ id: "9" }));
  }) as never);
  const router = open("/admin/live/collections");

  const opener = await screen.findByRole("button", { name: "New collection" });
  fireEvent.click(opener);
  fireEvent.click(await screen.findByRole("button", { name: /Choose channels/ }));
  expect(await screen.findByRole("radio", { name: "Show by default" })).toBeChecked();
  fireEvent.click(screen.getByRole("button", { name: "Cancel" }));
  await waitFor(() => expect(opener).toHaveFocus());

  fireEvent.click(opener);
  fireEvent.click(await screen.findByRole("button", { name: /Choose channels/ }));
  fireEvent.change(await screen.findByLabelText("Name"), { target: { value: "Late" } });
  fireEvent.click(screen.getByRole("radio", { name: "Granted profiles only" }));
  fireEvent.click(screen.getByRole("button", { name: "Create collection" }));

  await waitFor(() => expect(router.state.location.pathname).toBe("/admin/live/collections/9"));
  expect(calls(create)).toHaveLength(1);
  expect(calls(create)[0]!.body).toEqual({ name: "Late", default_visible: false });
});
