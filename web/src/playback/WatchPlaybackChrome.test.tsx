import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, waitFor } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import type { FileVersion, ItemDetail, WatchDetail } from "@/api/types";
import { catalogKeys, itemKeys } from "@/hooks/queries/keys";
import { createWatchRouteRequest } from "@/pages/watchRouteHelpers";
import type { PlaybackExitState } from "@/player/types";
import { WatchPlaybackHost } from "./WatchPlaybackChrome";
import {
  WatchPlaybackControllerContext,
  type WatchPlaybackControllerValue,
} from "./watchPlaybackContext";
import { createEmptyPlaybackState } from "./watchPlaybackReducer";

const player = vi.hoisted(() => ({
  onExit: undefined as ((state?: PlaybackExitState) => Promise<void>) | undefined,
}));

vi.mock("@/player/components/WatchPage", () => ({
  WatchPage: (props: { onExit: typeof player.onExit }) => {
    player.onExit = props.onExit;
    return null;
  },
}));
vi.mock("@/hooks/useAuth", () => {
  const useAuth = () => ({ user: null, profile: null });
  return { useAuth, useOptionalAuth: useAuth };
});

afterEach(() => {
  player.onExit = undefined;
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

it.each([
  // The server has 35 seconds into file 42 as 155 of the whole item's 240.
  { name: "reads a part's place again", files: split, fileId: 42, position: 155, reread: true },
  { name: "shows a single file's place", files: single, fileId: 61, position: 35, reread: false },
])("leaving the player $name", async ({ files, fileId, position, reread }) => {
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
  const itemKey = catalogKeys.itemDetail("movie-1");
  client.setQueryData(itemKey, detail as unknown as ItemDetail);
  client.setQueryData(itemKeys.watchDetail("movie-1", fileId), detail as unknown as WatchDetail);
  const controller = {
    state: {
      ...createEmptyPlaybackState(),
      request: createWatchRouteRequest({ contentId: "movie-1", fileId }),
      mode: "foreground",
    },
    clearPendingReturnNavigation: vi.fn(),
    exitPlayback: vi.fn(),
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
  await waitFor(() => expect(player.onExit).toBeDefined());
  await act(async () =>
    player.onExit?.({ positionSeconds: 35, durationSeconds: 240, lastFileId: fileId }),
  );

  expect(client.getQueryData<ItemDetail>(itemKey)?.user_data).toMatchObject({
    position_seconds: position,
    duration_seconds: 240,
  });
  expect(client.getQueryState(itemKey)?.isInvalidated).toBe(reread);
});
