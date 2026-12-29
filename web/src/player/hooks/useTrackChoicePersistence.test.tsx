import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { beforeEach, describe, expect, it, vi } from "vitest";
import { PlayerConfigProvider, type PlayerConfig } from "../context/PlayerConfigContext";
import type { PlayerAudioTrack, PlayerSubtitleInfo } from "../types";
import { settleTrackPreferenceWrites } from "../utils/trackPreferenceWrites";
import { useTrackChoicePersistence } from "./useTrackChoicePersistence";

const writes = vi.hoisted(() => ({ sent: [] as string[] }));
vi.mock("../player-v2", async (importOriginal) => ({
  ...(await importOriginal<typeof import("../player-v2")>()),
  playerV2: async (_config: unknown, operation: string) => {
    writes.sent.push(operation);
    return undefined;
  },
}));

const config: PlayerConfig = {
  apiBaseUrl: "/api/v2",
  getAccessToken: () => "token",
  getProfileId: () => "profile-1",
  getProfileToken: () => null,
  getDeviceHeaders: () => ({}),
};
const audioTracks: PlayerAudioTrack[] = [{ language: "en" }, { language: "de" }];
const subtitleTracks = [
  { index: 3, language: "de", url: "/subtitles/3.vtt" },
] as unknown as PlayerSubtitleInfo[];

function pickTracks(enabled: boolean) {
  const queryClient = new QueryClient();
  const wrapper = ({ children }: { children: ReactNode }) => (
    <QueryClientProvider client={queryClient}>
      <PlayerConfigProvider config={config}>{children}</PlayerConfigProvider>
    </QueryClientProvider>
  );
  const { result } = renderHook(
    () => useTrackChoicePersistence({ seriesId: "series-1", audioTracks, subtitleTracks, enabled }),
    { wrapper },
  );
  act(() => {
    result.current.saveAudioChoice(1);
    result.current.saveSubtitleChoice(3);
    result.current.saveSubtitleChoice(null);
  });
}

beforeEach(() => {
  writes.sent = [];
});

describe("useTrackChoicePersistence", () => {
  it("saves a library title's audio and subtitle picks for the series", async () => {
    pickTracks(true);

    await waitFor(() =>
      expect(writes.sent).toEqual(
        expect.arrayContaining([
          "PUT /api/v2/audio-prefs/{series_id}",
          "PUT /api/v2/subtitle-prefs/{series_id}",
        ]),
      ),
    );
  });

  it("saves nothing for a pick made while a TV channel plays", async () => {
    pickTracks(false);

    // Every write that was queued has gone out by now; none was.
    await settleTrackPreferenceWrites();
    expect(writes.sent).toEqual([]);
  });
});
