// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import { v2 } from "@/api/v2/request";
import { tvKeys } from "@/hooks/queries/tvKeys";
import { stubRadixDom } from "@/pages/adminPage.test-support";
import { renderTvPage, reply, TEST_AUTHORITY } from "@/pages/admin-tv/adminTv.test-support";
import PersonalChannelDialog from "./PersonalChannelDialog";

vi.mock("@/api/v2/request", async (original) => ({
  ...(await original<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => TEST_AUTHORITY,
  isCapturedProfileAuthorityActive: () => active.current,
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "owner" } }),
}));
vi.mock("@/hooks/useTVTimeZone", () => ({ useTVTimeZone: () => ({ timeZone: "UTC" }) }));

const active = vi.hoisted(() => ({ current: true }));
const root = "/api/v2/tv/personal-channels";
const preview = `POST ${root}/preview`;
const create = `POST ${root}`;
const update = `PUT ${root}/{id}`;
const bulk = `POST ${root}/bulk-create`;
const onSaved = vi.fn();
const common = { onClose: vi.fn(), onSaved };
const page = { has_more: false };
const collection = { id: "7", personal: true, title: "Seven" };
const channel = {
  id: "pc_home",
  name: "After Hours",
  build_state: "ready",
  schedule_rule: {
    ordering: "shuffle",
    seed: 22,
    sources: { library_collection_ids: ["7"], personal_collection_ids: ["7"], match: "all" },
    episodes: { skip_specials: true, mentions: ["red, green"] },
  },
};
const options = [
  { kind: "personal_collection", id: "7", label: "Seven", collection_type: "manual" },
  { kind: "library_collection", id: "7", label: "Server Seven", collection_type: "smart" },
  { kind: "library_collection", id: "sync", label: "Synced selection", collection_type: "synced" },
  { kind: "genre", value: "Drama", label: "Drama" },
  { kind: "genre", value: "Comedy", label: "Comedy" },
];
interface Item {
  request_id: string;
  name: string;
}
interface TestOptions {
  body?: { dry_run?: boolean; items?: Item[] };
  query?: { kind?: string };
}
const calls = (op: string) =>
  vi
    .mocked(v2)
    .mock.calls.filter(([key]) => key === op)
    .map(([, request]) => request as TestOptions);
beforeEach(() => {
  stubRadixDom();
  vi.clearAllMocks();
  active.current = true;
  vi.mocked(v2).mockImplementation((async (op: string, request: TestOptions): Promise<unknown> => {
    if (op === `GET ${root}/options`)
      return { items: options.filter((item) => item.kind === request.query?.kind), page };
    if (op === "GET /api/v2/tv/capabilities")
      return {
        state: "available",
        allowed: true,
        personal_channels: {
          can_create: true,
          can_preview: true,
          can_bulk_create: true,
          max_batch_size: 50,
          remaining: 10,
        },
      };
    if (op === `GET ${root}/{id}`) return reply(request, channel, { ETag: '"r4"' });
    if (op === preview)
      return {
        title_count: 1,
        slots: [
          { title: "Crossing", start_at: "2026-12-01T10:00:00Z", end_at: "2026-12-01T11:00:00Z" },
        ],
      };
    if (op === create) {
      if (calls(create).length === 1) throw new Error("Lost response");
      return channel;
    }
    if (op === update) throw v2Problem(412, "precondition_failed", "Stale version");
    if (op === bulk) {
      const { dry_run, items } = request.body!;
      return {
        dry_run,
        remaining: 10,
        items: items!.map(({ name, request_id }) =>
          dry_run
            ? {
                request_id,
                title_count: 1,
                movie_count: 1,
                series_count: 0,
                existing_channel_id: name === "Comedy" ? channel.id : undefined,
              }
            : { request_id, channel },
        ),
      };
    }
    return {};
  }) as never);
});

afterEach(() => {
  cleanup();
  expect(
    vi
      .mocked(v2)
      .mock.calls.map(([op]) => op)
      .filter((op) => op.includes("/admin/")),
  ).toEqual([]);
});

function openEditor(
  seed?: typeof collection,
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } }),
) {
  render(
    <QueryClientProvider client={client}>
      <PersonalChannelDialog {...common} collection={seed} />
    </QueryClientProvider>,
  );
  return async (bulkOnly = false) => {
    // A refetch can land on an older replica that still allows Live.
    act(() => {
      client.setQueryData(tvKeys.capabilities(TEST_AUTHORITY.profileId), {
        state: "available",
        allowed: true,
        personal_channels: bulkOnly ? { can_create: true, can_bulk_create: false } : undefined,
      });
    });
    await waitFor(() => expect(screen.queryByLabelText("Name")).toBeNull());
    const retry = await screen.findByRole("button", { name: "Retry" });
    expect(screen.queryByRole("button", { name: /Make a channel|Create 1 channel/ })).toBeNull();
    fireEvent.click(retry);
  };
}

it("keeps a seeded draft and its preview identity through a lost response and a replica without personal channels", async () => {
  const loseCapability = openEditor(collection);
  await screen.findByText("Crossing");
  const submit = screen.getByRole("button", { name: "Make a channel" });
  fireEvent.click(submit);
  await screen.findByRole("alert");
  expect(screen.getByLabelText("Name")).toBeDisabled();
  await loseCapability();
  expect(await screen.findByLabelText("Name")).toBeDisabled();
  vi.mocked(v2).mockRejectedValueOnce(v2Problem(429, "rate_limited", "Try later"));
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await screen.findByText("Try later");
  expect(screen.getByLabelText("Name")).toBeDisabled();
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await waitFor(() => expect(onSaved).toHaveBeenCalledWith(channel.id));
  const body = calls(preview)[0]!.body;
  expect(body).toMatchObject({
    request_id: expect.any(String),
    name: "Seven",
    schedule_rule: {
      seed: expect.any(Number),
      ordering: "shuffle_shows",
      sources: { personal_collection_ids: ["7"] },
    },
  });
  expect(calls(create).map((request) => request.body)).toEqual([body, body, body]);
  expect(body).not.toHaveProperty("schedule_rule.sources.library_collection_ids");
});

it("uses the owner's validator and keeps both source namespaces and the local draft on conflict", async () => {
  renderTvPage(<PersonalChannelDialog {...common} channelId={channel.id} />);
  const name = await screen.findByDisplayValue(channel.name);
  await screen.findByText("Crossing");
  fireEvent.change(name, { target: { value: "Local draft" } });
  const save = screen.getByRole("button", { name: "Save" });
  fireEvent.click(save);
  await waitFor(() => expect(calls(update)).toHaveLength(1));
  expect(calls(preview)[0]).toMatchObject({
    headers: { "If-Match": '"r4"' },
    body: { channel_id: channel.id },
  });
  expect(calls(update)[0]).toMatchObject({
    path: { id: channel.id },
    headers: { "If-Match": '"r4"' },
    body: { name: "Local draft", schedule_rule: channel.schedule_rule },
  });
  expect(calls(update)[0]?.body).not.toHaveProperty("request_id");
  // API clients may omit rotation to repeat one fixed shuffle. Renaming
  // such a channel must not silently turn on a new shuffle every round.
  expect(calls(update)[0]?.body).not.toHaveProperty("schedule_rule.rotation");
  await screen.findByRole("button", { name: "Reload" });
  expect(name).toHaveValue("Local draft");
  expect(save).toBeDisabled();
  expect(onSaved).not.toHaveBeenCalled();
});

it("saves a channel without its deleted library, and asks for another once none is left", async () => {
  const fallback = vi.mocked(v2).getMockImplementation()!;
  const named = (...library_ids: string[]) => {
    vi.mocked(v2).mockImplementation((async (op: string, request: TestOptions) => {
      if (op === `GET ${root}/options` && request.query?.kind === "library")
        return { items: [{ kind: "library", id: "3", label: "Films" }], page };
      if (op === `GET ${root}/{id}`)
        return reply(
          request,
          {
            ...channel,
            schedule_rule: { ordering: "added", seed: 22, filter: { library_ids } },
          },
          { ETag: '"r4"' },
        );
      return fallback(op as never, request as never);
    }) as never);
    renderTvPage(<PersonalChannelDialog {...common} channelId={channel.id} />);
  };
  named("3", "9");
  expect(await screen.findByText(/It keeps playing from the others/)).toBeVisible();
  const save = screen.getByRole("button", { name: "Save" });
  await waitFor(() => expect(save).toBeEnabled());
  fireEvent.click(save);
  await waitFor(() => expect(calls(update)).toHaveLength(1));
  expect(calls(update)[0]?.body).toMatchObject({
    schedule_rule: { filter: { library_ids: ["3"] } },
  });
  cleanup();
  named("9");
  expect(await screen.findByText(/Choose which libraries it should play from now/)).toBeVisible();
  expect(screen.getByRole("button", { name: "Save" })).toBeDisabled();
});

it("reviews genre counts and commits only selected rows with the same request IDs and no numbering", async () => {
  const client = new QueryClient();
  const loseCapability = openEditor(undefined, client);
  fireEvent.click(await screen.findByRole("button", { name: /One channel per genre/ }));
  expect(await screen.findByRole("checkbox", { name: "Create Drama" })).toBeChecked();
  expect(screen.getByRole("checkbox", { name: "Create Comedy" })).not.toBeChecked();
  fireEvent.click(screen.getByRole("checkbox", { name: "Create Comedy" }));
  await loseCapability(true);
  expect(await screen.findByRole("checkbox", { name: "Create Comedy" })).toBeChecked();
  fireEvent.click(screen.getByRole("checkbox", { name: "Create Comedy" }));
  vi.mocked(v2).mockRejectedValueOnce(new TypeError("Lost response"));
  fireEvent.click(screen.getByRole("button", { name: /Create 1 channel/ }));
  await screen.findByRole("alert");
  expect(screen.getByRole("checkbox", { name: "Create Comedy" })).toBeDisabled();
  // The first commit may have filled the last place before its reply was lost.
  act(() => {
    client.setQueryData(["tv", "owner", "personalGenres", 50], { items: [], rows: [], limit: 0 });
  });
  fireEvent.click(screen.getByRole("button", { name: "Retry" }));
  await waitFor(() => expect(onSaved).toHaveBeenCalledWith(channel.id));
  const dry = calls(bulk)[0];
  const saved = calls(bulk).at(-1);
  expect(calls(bulk).at(-2)!.body).toEqual(saved!.body);
  expect(saved!.body).toEqual({
    dry_run: false,
    items: dry!.body!.items!.filter((item) => item.name === "Drama"),
  });
  expect(saved!.body!.items![0]).not.toHaveProperty("auto_number");
});

it("keeps the list draft on Back and refuses collection order after adding a second source", async () => {
  renderTvPage(<PersonalChannelDialog {...common} />);
  const choose = async () =>
    fireEvent.click(await screen.findByRole("button", { name: /Synced list/ }));
  await choose();
  const list = await screen.findByRole("button", { name: /Synced selection/ });
  expect(screen.queryByRole("button", { name: /Server Seven/ })).toBeNull();
  fireEvent.click(list);
  fireEvent.change(screen.getByLabelText("Name"), { target: { value: "Mixed list" } });
  fireEvent.click(await screen.findByRole("radio", { name: /Collection order/ }));
  fireEvent.click(screen.getByRole("button", { name: "Back" }));
  await choose();
  expect(await screen.findByDisplayValue("Mixed list")).toBeVisible();
  expect(await screen.findByRole("radio", { name: /Collection order/ })).toBeChecked();
  const submit = screen.getByRole("button", { name: "Make a channel" });
  await waitFor(() => expect(submit).toBeEnabled());
  fireEvent.click(screen.getByRole("button", { name: "All" }));
  fireEvent.click(await screen.findByRole("button", { name: /Server Seven/ }));
  expect(submit).toBeDisabled();
  expect(calls(create)).toHaveLength(0);
});

it("ignores a successful retry completed after leaving the active profile", async () => {
  renderTvPage(<PersonalChannelDialog {...common} collection={collection} />);
  await screen.findByText("Crossing");
  const submit = screen.getByRole("button", { name: "Make a channel" });
  fireEvent.click(submit);
  await screen.findByRole("alert");
  await act(async () => {
    fireEvent.click(submit);
    active.current = false;
  });
  expect(calls(create)).toHaveLength(2);
  expect(onSaved).not.toHaveBeenCalled();
});
