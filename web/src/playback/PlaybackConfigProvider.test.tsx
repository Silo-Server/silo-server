import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { fireEvent, render, waitFor } from "@testing-library/react";
import { afterEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setProfileToken } from "@/api/client";
import { useAudiobookPlayback } from "@/pages/audiobooks/player/useAudiobookPlayback";
import { PlaybackConfigProvider } from "./PlaybackConfigProvider";

vi.mock("@/player/hooks/usePlaybackRealtime", () => ({
  usePlaybackRealtime: () => ({ connectionState: "connected" }),
}));

const files = [{ id: 1, path: "book.m4b", duration_seconds: 600, chapters: [] }];

const capabilities = {
  state: "available",
  allowed: true,
  installation_id: "installation",
  protocol_versions: [3],
  features: [],
};

const decision = {
  protocol_version: 3,
  server_features: [],
  outcome: "playable",
  session_id: "session-1",
  playback_plan: {
    plan_id: "plan-1",
    plan_attempt_key: "v3:1",
    session_id: "session-1",
    stream: { url: "/stream/session-1" },
    timeline: { timeline_offset_seconds: 0, player_start_seconds: 42, can_seek_anywhere: true },
    requested_media_file_id: "1",
    effective_media_file_id: "1",
    source: { media_file_id: "1" },
  },
};

function answer(method: string, path: string): unknown {
  if (path.endsWith("/playback/capabilities")) return capabilities;
  if (path.endsWith("/playback/start")) return decision;
  if (path.endsWith("/sync/progress")) return { items: [] };
  if (method === "DELETE") return { outcome: "stopped" };
  return {};
}

afterEach(() => {
  setAccessToken(null);
  setProfileId(null);
  setProfileToken(null);
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

it("reports and stops an audiobook as its own profile after another one is chosen", async () => {
  const sent: { request: string; profile?: string; proof?: string }[] = [];
  vi.spyOn(HTMLMediaElement.prototype, "canPlayType").mockReturnValue("probably");
  vi.stubGlobal(
    "fetch",
    vi.fn(async (input: RequestInfo | URL, init: RequestInit = {}) => {
      const method = init.method ?? "GET";
      const path = String(input);
      const headers = init.headers as Record<string, string>;
      sent.push({
        request: `${method} ${path}`,
        profile: headers["X-Profile-Id"],
        proof: headers["X-Profile-Token"],
      });
      return new Response(JSON.stringify(answer(method, path)), {
        headers: { "Content-Type": "application/json" },
      });
    }),
  );
  setAccessToken("account");
  setProfileId("profile-a");
  setProfileToken("proof-a");
  const client = new QueryClient();
  function Player() {
    const { audioRef, streamUrl } = useAudiobookPlayback({
      contentId: "book",
      files,
      initialPositionSeconds: 42,
    });
    return <audio ref={audioRef} src={streamUrl || undefined} />;
  }
  const player = () => (
    <QueryClientProvider client={client}>
      <PlaybackConfigProvider>
        <Player />
      </PlaybackConfigProvider>
    </QueryClientProvider>
  );
  const { container, rerender, unmount } = render(player());
  const audio = container.querySelector("audio")!;
  await waitFor(() => expect(audio.src).not.toBe(""));
  fireEvent.play(audio);
  fireEvent.playing(audio);
  await waitFor(() =>
    expect(sent.at(-1)?.request).toBe("POST /api/v2/playback/session-1/progress"),
  );

  // Saving a new PIN replaces the proof, and the player sends nothing before the switch.
  setProfileToken("proof-a-new");
  rerender(player());

  // Choosing a profile stores it before React unmounts the player.
  const beforeSwitch = sent.length;
  setProfileId("profile-b");
  setProfileToken("proof-b");
  unmount();

  const own = { profile: "profile-a", proof: "proof-a-new" };
  await waitFor(() => expect(sent.slice(beforeSwitch)).toHaveLength(3));
  expect(sent.slice(beforeSwitch)).toEqual(
    expect.arrayContaining([
      { request: "POST /api/v2/sync/progress", ...own },
      { request: "POST /api/v2/playback/session-1/progress", ...own },
      { request: "DELETE /api/v2/playback/session-1", ...own },
    ]),
  );
  // The query client outlives the player, so it must not keep the credentials.
  const kept = client.getMutationCache().getAll();
  expect(kept).toHaveLength(1);
  expect(JSON.stringify(kept.map((mutation) => mutation.state))).not.toMatch(/proof-a|account/);
});
