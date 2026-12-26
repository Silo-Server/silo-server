// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor, within } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import type { AdminTvStreams } from "@/api/v2/adminTvLive";
import { v2Problem } from "@/api/v2/problems.test-support";

import { StreamsPanel } from "./StreamsPanel";

const state = vi.hoisted(() => ({
  streams: undefined as unknown,
  stop: vi.fn(async (_id: string) => {}),
  refetch: vi.fn(),
  /** What reading a channel by its id fails with. */
  unread: {} as Record<string, unknown>,
}));

vi.mock("./liveQueries", () => ({
  useAdminTvStreams: () => ({ data: state.streams, isError: false, refetch: state.refetch }),
  useAdminTvSources: () => ({ data: [{ id: "src-1", name: "Antenna" }] }),
  adminTvLiveKeys: { streams: () => ["tv", "live", "streams"] },
}));
vi.mock("@/api/v2/adminTv", async (original) => ({
  ...(await original<typeof import("@/api/v2/adminTv")>()),
  getAdminTvChannel: async (id: string) => {
    if (state.unread[id]) throw state.unread[id];
    return channelNamed(id);
  },
}));
const channelNamed = (id: string) => ({
  value: {
    name:
      id === "ch-a"
        ? "News One"
        : id === "ch-b"
          ? "Sports Two"
          : id === "ch-d"
            ? "Movies Four"
            : "Weather",
  },
});

vi.mock("@/api/v2/adminTvLive", () => ({ stopAdminTvStream: state.stop }));
vi.mock("@/hooks/queries/admin/users", () => ({
  useAdminUsers: () => ({
    data: [
      { id: 7, username: "jordan" },
      { id: 8, username: "sam" },
    ],
  }),
}));

const viewer = (session: string, ingest: string, user: string) => ({
  session_id: session,
  channel_id: "ch-a",
  ingest_id: ingest,
  user_id: user,
  profile_id: "default",
  state: "ready",
  paused: false,
  timeshift_window_seconds: 0,
  started_at: "2026-12-10T09:00:00Z",
  watched_seconds: 60,
});

const ingest = (id: string, channel: string) => ({
  id,
  channel_id: channel,
  source_id: "src-1",
  state: "ready",
  started_at: "2026-12-10T09:00:00Z",
  transcoding: false,
  owner_id: "owner-1",
});

beforeEach(() => {
  state.streams = {
    ingests: [ingest("in-1", "ch-a"), ingest("in-2", "ch-b"), ingest("in-4", "ch-d")],
    viewers: [
      viewer("s1", "in-1", "7"),
      viewer("s2", "in-1", "8"),
      viewer("s3", "in-2", "7"),
      viewer("s4", "in-4", "8"),
    ],
    resting: [
      {
        channel_id: "ch-c",
        source_id: "src-1",
        reason: "repeating_clip",
        failures: 1,
        since: "2026-12-10T09:00:00Z",
        until: "2026-12-10T09:00:30Z",
      },
    ],
    scratch_bytes: 0,
    scratch_budget_bytes: 0,
  } as unknown as AdminTvStreams;
  state.unread = {};
  state.stop.mockReset();
  state.stop.mockResolvedValue(undefined);
  state.refetch.mockReset();
});
afterEach(cleanup);

function ui() {
  return (
    <QueryClientProvider
      client={new QueryClient({ defaultOptions: { queries: { retry: false } } })}
    >
      <MemoryRouter>
        <StreamsPanel headingId="streams" />
      </MemoryRouter>
    </QueryClientProvider>
  );
}

it("calls a channel deleted only when the server says it is gone", async () => {
  const streams = state.streams as AdminTvStreams;
  state.streams = {
    ...streams,
    viewers: streams.viewers.map((entry) =>
      entry.ingest_id === "in-1" ? { ...entry, channel_name: "News One" } : entry,
    ),
  };
  state.unread = {
    "ch-a": v2Problem(503, "unavailable", "Try again."),
    "ch-b": v2Problem(503, "unavailable", "Try again."),
    "ch-d": v2Problem(404, "not_found", "No such channel."),
  };
  render(ui());
  expect(await screen.findByRole("button", { name: "Stop Deleted channel" })).toBeTruthy();
  // Named by who watches it, or by no name while it cannot be read.
  expect(screen.getByRole("button", { name: "Stop News One" })).toBeTruthy();
  expect(screen.getByRole("button", { name: "Stop Channel" })).toBeTruthy();
});

it("stops a stream one person watches at once", async () => {
  render(ui());
  fireEvent.click(await screen.findByRole("button", { name: "Stop Sports Two" }));
  await waitFor(() => expect(state.stop).toHaveBeenCalledWith("in-2"));
  expect(screen.queryByRole("alertdialog")).toBeNull();
});

it("asks first when more than one person watches, saying who will be told", async () => {
  render(ui());
  fireEvent.click(await screen.findByRole("button", { name: "Stop News One" }));
  const dialog = await screen.findByRole("alertdialog");
  expect(within(dialog).getByText(/2 viewers are watching News One/)).toBeTruthy();
  expect(state.stop).not.toHaveBeenCalled();
  fireEvent.click(within(dialog).getByRole("button", { name: "Stop stream" }));
  await waitFor(() => expect(state.stop).toHaveBeenCalledWith("in-1"));
});

it("says when a stream could not be stopped", async () => {
  state.stop.mockRejectedValue(new Error("boom"));
  render(ui());
  fireEvent.click(await screen.findByRole("button", { name: "Stop Sports Two" }));
  expect(await screen.findByText("Could not stop the stream. Try again.")).toBeTruthy();
});

it("names a channel resting because its source sends a repeating clip, and what that usually means", async () => {
  render(ui());
  expect(await screen.findByText("Cooldown after failure")).toBeTruthy();
  expect(
    await screen.findByText(/Weather \(until .*\): source is sending a repeating placeholder clip/),
  ).toBeTruthy();
});

/** A stop the test answers when it chooses. */
function heldStop() {
  const answers = new Map<string, { resolve: () => void; reject: (e: unknown) => void }>();
  state.stop.mockImplementation(
    (id: string) =>
      new Promise<void>((resolve, reject) => {
        answers.set(id, { resolve, reject });
      }),
  );
  return answers;
}

it("keeps the confirmation open while the stop is on its way, then gives focus back", async () => {
  const answers = heldStop();
  render(ui());
  const button = await screen.findByRole("button", { name: "Stop News One" });
  button.focus();
  fireEvent.click(button);
  const dialog = await screen.findByRole("alertdialog");
  fireEvent.click(within(dialog).getByRole("button", { name: "Stop stream" }));
  await waitFor(() => expect(state.stop).toHaveBeenCalledWith("in-1"));
  // On its way: the dialog stays, its button busy.
  expect(screen.getByRole("alertdialog")).toBeTruthy();
  expect(
    (
      within(screen.getByRole("alertdialog")).getByRole("button", {
        name: "Stop stream",
      }) as HTMLButtonElement
    ).disabled,
  ).toBe(true);
  answers.get("in-1")!.resolve();
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  await waitFor(() =>
    expect(document.activeElement).toBe(screen.getByRole("button", { name: "Stop News One" })),
  );
  expect(state.refetch).toHaveBeenCalled();
});

it("keeps each stream's stop to itself", async () => {
  const answers = heldStop();
  render(ui());
  const sports = await screen.findByRole("button", { name: "Stop Sports Two" });
  const movies = await screen.findByRole("button", { name: "Stop Movies Four" });
  fireEvent.click(sports);
  fireEvent.click(movies);
  await waitFor(() => expect(state.stop).toHaveBeenCalledTimes(2));
  expect((sports as HTMLButtonElement).disabled).toBe(true);
  expect((movies as HTMLButtonElement).disabled).toBe(true);
  answers.get("in-4")!.resolve();
  await waitFor(() => expect((movies as HTMLButtonElement).disabled).toBe(false));
  expect((sports as HTMLButtonElement).disabled).toBe(true);
  fireEvent.click(sports);
  expect(state.stop).toHaveBeenCalledTimes(2);
});

it("reads the list again when a stop fails, as when the stream already ended", async () => {
  state.stop.mockRejectedValue(new Error("not found"));
  render(ui());
  fireEvent.click(await screen.findByRole("button", { name: "Stop Sports Two" }));
  await waitFor(() => expect(state.refetch).toHaveBeenCalled());
});

/** The list read again, a moment later, without the stream `id`, as once it has stopped. */
function refetchWithout(id: string) {
  state.refetch.mockImplementation(async () => {
    await new Promise((resolve) => setTimeout(resolve, 30));
    const streams = state.streams as AdminTvStreams;
    state.streams = {
      ...streams,
      ingests: streams.ingests.filter((ingest) => ingest.id !== id),
      viewers: streams.viewers.filter((viewer) => viewer.ingest_id !== id),
    };
    return { data: state.streams };
  });
}

it("gives focus to the list once the list read again no longer has the stopped stream", async () => {
  refetchWithout("in-1");
  render(ui());
  const button = await screen.findByRole("button", { name: "Stop News One" });
  button.focus();
  fireEvent.click(button);
  const dialog = await screen.findByRole("alertdialog");
  fireEvent.click(within(dialog).getByRole("button", { name: "Stop stream" }));
  await waitFor(() => expect(screen.queryByRole("alertdialog")).toBeNull());
  await waitFor(() => expect(document.activeElement?.getAttribute("tabindex")).toBe("-1"));
  expect(screen.queryByRole("button", { name: "Stop News One" })).toBeNull();
  expect(
    within(document.activeElement as HTMLElement).getByRole("button", { name: "Stop Sports Two" }),
  ).toBeTruthy();
});

it("says nothing failed when a stop finds the stream had already ended", async () => {
  state.stop.mockRejectedValue(new Error("not found"));
  refetchWithout("in-2");
  render(ui());
  fireEvent.click(await screen.findByRole("button", { name: "Stop Sports Two" }));
  await waitFor(() => expect(state.refetch).toHaveBeenCalled());
  await waitFor(() => expect(screen.queryByRole("button", { name: "Stop Sports Two" })).toBeNull());
  expect(screen.queryByText("Could not stop the stream. Try again.")).toBeNull();
});

it("says that a channel rests because it was too slow to convert, and who can still watch it", async () => {
  const rest = {
    source_id: "src-1",
    reason: "too_slow",
    failures: 1,
    since: "2026-12-10T09:00:00Z",
    until: "2026-12-10T09:00:30Z",
  };
  const streams = state.streams as AdminTvStreams;
  state.streams = {
    ...streams,
    resting: [
      { ...rest, channel_id: "ch-a", output: "common" },
      { ...rest, channel_id: "ch-c" },
    ],
  };
  render(ui());
  const slow = "server couldn’t transcode fast enough.";
  // Its other output plays on: the source's HEVC, for players that take it.
  expect(await screen.findByText(/^News One \(until /)).toHaveTextContent(
    `${slow} HEVC clients can still direct play.`,
  );
  const only = await screen.findByText(/^Weather \(until /);
  expect(only).toHaveTextContent(slow);
  expect(only).not.toHaveTextContent("HEVC");
});
