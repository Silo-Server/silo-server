import { QueryClient, QueryClientProvider, QueryObserver } from "@tanstack/react-query";
import { act, cleanup, render, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId } from "@/api/client";
import type { FileVersion, ItemDetail, WatchDetail } from "@/api/types";
import { catalogKeys, itemKeys } from "@/hooks/queries/keys";
import { createWatchRouteRequest } from "@/pages/watchRouteHelpers";
import type { WatchPageProps } from "@/player/types";
import { WatchPlaybackHost } from "./WatchPlaybackChrome";
import {
  WatchPlaybackControllerContext,
  type WatchPlaybackControllerValue,
} from "./watchPlaybackContext";
import { createEmptyPlaybackState } from "./watchPlaybackReducer";

const player = vi.hoisted(() => ({
  current: undefined as Pick<WatchPageProps, "onExit" | "onMinimize"> | undefined,
}));

vi.mock("@/player/components/WatchPage", () => ({
  WatchPage: (props: WatchPageProps) => {
    player.current = props;
    return null;
  },
}));
vi.mock("@/hooks/useAuth", () => {
  const useAuth = () => ({ user: null, profile: null });
  return { useAuth, useOptionalAuth: useAuth };
});

afterEach(() => {
  player.current = undefined;
  setAccessToken(null);
  setProfileId(null);
  vi.unstubAllGlobals();
});

function version(file_id: number, library_id: number, duration: number, part?: number) {
  return {
    file_id,
    library_id,
    duration,
    presentation_part_index: part,
    presentation_part_total: part && 2,
  } as Partial<FileVersion> as FileVersion;
}

// Library 1 holds 120 second parts and library 2 holds 180 second copies, so
// the listed durations are not the ones the server placed file 42 by.
const [a1, a2, b1, b2] = [
  version(41, 1, 120, 1),
  version(42, 1, 120, 2),
  version(51, 2, 180, 1),
  version(52, 2, 180, 2),
];
const whole = version(61, 1, 240);
const split = {
  versions: [a1, a2, b1, b2],
  playback_variants: [
    {
      variant_id: "split",
      part_count: 2,
      total_duration: 360,
      parts: [
        { part_index: 1, total_duration: 180, versions: [a1, b1] },
        { part_index: 2, total_duration: 180, versions: [a2, b2] },
      ],
    },
  ],
};
const single = {
  versions: [whole],
  playback_variants: [
    {
      variant_id: "whole",
      part_count: 1,
      total_duration: 240,
      parts: [{ part_index: 1, total_duration: 240, versions: [whole] }],
    },
  ],
};

const itemKey = catalogKeys.itemDetail("movie-1");

async function openPlayer(files: typeof split | typeof single, fileId: number) {
  vi.stubGlobal(
    "fetch",
    vi.fn(() => new Promise(() => {})),
  );
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const detail = {
    content_id: "movie-1",
    type: "movie",
    title: "Movie",
    subtitles: [],
    ...files,
    user_data: { played: false, position_seconds: 155, duration_seconds: 240 },
  };
  client.setQueryData(itemKeys.watchDetail("movie-1", fileId), detail as unknown as WatchDetail);
  const minimizePlayback = vi.fn();
  const controller = {
    state: {
      ...createEmptyPlaybackState(),
      request: createWatchRouteRequest({ contentId: "movie-1", fileId }),
      mode: "foreground",
    },
    clearPendingReturnNavigation: vi.fn(),
    exitPlayback: vi.fn(),
    minimizePlayback,
    setPictureInPictureActive: vi.fn(),
    updatePlaybackSnapshot: vi.fn(),
    setTransportControls: vi.fn(),
  } as unknown as WatchPlaybackControllerValue;

  render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <WatchPlaybackControllerContext.Provider value={controller}>
          <WatchPlaybackHost />
        </WatchPlaybackControllerContext.Provider>
      </MemoryRouter>
    </QueryClientProvider>,
  );
  await waitFor(() => expect(player.current).toBeDefined());
  const exitState = { positionSeconds: 35, durationSeconds: 240, lastFileId: fileId };
  const leave = (by: "onExit" | "onMinimize", lateReport?: Promise<void>) =>
    act(async () =>
      by === "onExit"
        ? player.current?.onExit(exitState)
        : player.current?.onMinimize?.(exitState, lateReport),
    );
  return { client, detail, leave, minimizePlayback };
}

/** Shows an item page, whose reads answer with `read`'s position. */
function showItem(client: QueryClient, contentId: string, read: () => number | Promise<number>) {
  const queryKey = catalogKeys.itemDetail(contentId);
  const queryFn = vi.fn(async () => ({
    content_id: contentId,
    user_data: { position_seconds: await read() },
  }));
  new QueryObserver(client, { queryKey, queryFn }).subscribe(() => {});
  const position = () =>
    client.getQueryData<{ user_data: { position_seconds: number } }>(queryKey)?.user_data
      .position_seconds;
  return { queryFn, position };
}

it.each([
  // The server has 35 seconds into file 42 as 155 of the whole item's 240.
  { name: "reads a part's place again", files: split, fileId: 42, position: 155, reread: true },
  { name: "shows a single file's place", files: single, fileId: 61, position: 35, reread: false },
])("leaving the player $name", async ({ files, fileId, position, reread }) => {
  for (const by of ["onExit", "onMinimize"] as const) {
    const { client, detail, leave } = await openPlayer(files, fileId);
    client.setQueryData(itemKey, detail as unknown as ItemDetail);
    await leave(by);

    expect(client.getQueryData<ItemDetail>(itemKey)?.user_data, by).toMatchObject({
      position_seconds: position,
      duration_seconds: 240,
    });
    expect(client.getQueryState(itemKey)?.isInvalidated, by).toBe(reread);
    cleanup();
    player.current = undefined;
  }
});

it("minimizing a part starts a first read of the item over", async () => {
  const { client, leave } = await openPlayer(split, 42);
  let answerFirst: (position: number) => void = () => {};
  const read = vi
    .fn<() => number | Promise<number>>(() => 155)
    .mockImplementationOnce(() => new Promise<number>((resolve) => (answerFirst = resolve)));
  const item = showItem(client, "movie-1", read);
  await leave("onMinimize");
  await act(async () => answerFirst(90));

  await waitFor(() => expect(item.position()).toBe(155));
});

it.each([
  { name: "reads a part's place again after a late report", profile: "profile-1", position: 155 },
  { name: "leaves another profile's page alone", profile: "profile-2", position: 90 },
])("minimizing $name", async ({ profile, position }) => {
  setAccessToken("token");
  setProfileId("profile-1");
  const { client, leave, minimizePlayback } = await openPlayer(split, 42);
  let saved = 90;
  const item = showItem(client, "movie-1", () => saved);
  const other = showItem(client, "movie-2", () => 10);
  await waitFor(() => expect(item.position()).toBe(90));

  // The page reads the item while the report is still on its way.
  let settleReport: () => void = () => {};
  await leave("onMinimize", new Promise<void>((resolve) => (settleReport = resolve)));
  expect(minimizePlayback).toHaveBeenCalledOnce();
  await waitFor(() => expect(item.queryFn).toHaveBeenCalledTimes(2));
  expect(item.position()).toBe(90);

  saved = 155;
  setProfileId(profile);
  await act(async () => settleReport());
  await waitFor(() => expect(client.isFetching({ queryKey: itemKey })).toBe(0));
  expect(item.position()).toBe(position);
  expect(other.queryFn).toHaveBeenCalledOnce();
});
