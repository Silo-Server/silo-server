// @vitest-environment jsdom
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, cleanup, renderHook, waitFor } from "@testing-library/react";
import type { ReactNode } from "react";
import { afterEach, beforeEach, expect, it, vi } from "vitest";

import { V2ProblemError } from "@/api/v2/request";
import type { TVLiveSession, TVLiveSessionStart } from "@/api/v2/tvLive";
import type { PlayerConfig } from "@/player/context/PlayerConfigContext";

import started from "../../../contracts/api/v2/fixtures/tv_live_session_started.json";
import { browser } from "@/lib/tv/liveHevc.test-support";
import { limitProblem } from "@/lib/tv/liveSession.test-support";

import { useLiveSession } from "./useLiveSession";

const api = vi.hoisted(() => ({
  token: "token-1",
  version: 1,
  starts: [] as { accessToken?: string; profileId?: string }[],
  /** What each start said the player takes. */
  said: [] as unknown[],
  /** The server's word on HEVC, and how often it was asked. */
  liveHevc: true as boolean | undefined,
  /** The server's word on a quick start. */
  quickStart: undefined as boolean | undefined,
  /** What the next start is answered with, and how long each read of a session may be held. */
  answersWith: {} as Partial<TVLiveSession>,
  waits: [] as (number | undefined)[],
  capabilityReads: 0,
  /** What the next start is refused with. */
  refuse: null as unknown,
  stops: [] as { id: string; accessToken?: string; profileId?: string; keepalive?: boolean }[],
}));
// The player's own suites, which may run in the same VM, have hls.js stood in for.
vi.mock("@/components/tv/liveHls", async (original) => ({
  ...(await original<typeof import("@/components/tv/liveHls")>()),
  loadHls: async () => undefined,
}));
vi.mock("@/api/client", async (original) => ({
  ...(await original<typeof import("@/api/client")>()),
  captureProfileRequestContext: () => ({
    accessToken: api.token,
    authContextVersion: api.version,
    serverOrigin: "",
    profileId: api.token === "token-1" ? "profile-1" : "profile-later",
    profileToken: null,
  }),
}));
vi.mock("@/api/v2/tvLive", async (original) => ({
  ...(await original<typeof import("@/api/v2/tvLive")>()),
  startTVLiveSession: async (
    _channel: string,
    body: TVLiveSessionStart,
    call: { profileContext?: { accessToken: string; profileId: string } },
  ) => {
    api.said.push(body.client_capabilities);
    if (api.refuse) {
      const error = api.refuse;
      api.refuse = null;
      throw error;
    }
    api.starts.push({
      accessToken: call.profileContext?.accessToken,
      profileId: call.profileContext?.profileId,
    });
    const codec = body.client_capabilities.video_codecs ? "hevc" : "h264";
    return {
      ...(started as TVLiveSession),
      id: `session-${api.starts.length}`,
      playback: { video: { codec } } as TVLiveSession["playback"],
      ...api.answersWith,
    };
  },
  readTVLiveSession: async (id: string, waitSeconds?: number) => {
    api.waits.push(waitSeconds);
    return { ...(started as TVLiveSession), id, state: "ready" };
  },
  stopTVLiveSession: async (
    id: string,
    call: { profileContext?: { accessToken: string; profileId: string }; keepalive?: boolean },
  ) => {
    api.stops.push({
      id,
      accessToken: call.profileContext?.accessToken,
      profileId: call.profileContext?.profileId,
      keepalive: call.keepalive,
    });
  },
}));
vi.mock("@/api/v2/tv", async (original) => ({
  ...(await original<typeof import("@/api/v2/tv")>()),
  readTVCapabilities: async () => {
    api.capabilityReads += 1;
    return { live_hevc: api.liveHevc, live_quick_start: api.quickStart };
  },
}));
vi.mock("@/player/start-v2", () => ({
  playbackCapabilitiesV2: async () => ({ installation_id: "install-1" }),
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: { id: "profile-1" } }),
}));

const wrapper = ({ children }: { children: ReactNode }) => (
  <QueryClientProvider client={new QueryClient()}>{children}</QueryClientProvider>
);
const config = {} as PlayerConfig;
const pageEvent = (type: "pagehide" | "pageshow", persisted: boolean) =>
  act(() => {
    window.dispatchEvent(Object.assign(new Event(type), { persisted }));
  });

beforeEach(() => {
  api.token = "token-1";
  api.version = 1;
  api.starts.length = 0;
  api.stops.length = 0;
  api.said.length = 0;
  api.liveHevc = true;
  api.quickStart = undefined;
  api.answersWith = {};
  api.waits.length = 0;
  api.capabilityReads = 0;
});
afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
});

it("sends each request with the access token of that moment, as the profile that started the session", async () => {
  const hook = renderHook(() => useLiveSession("ch-a", config), { wrapper });
  await waitFor(() => expect(hook.result.current.state.status).toBe("playing"));
  expect(api.starts[0]).toEqual({ accessToken: "token-1", profileId: "profile-1" });

  // The access token was renewed since, as it is every few hours.
  api.token = "token-2";
  hook.unmount();
  expect(api.stops).toEqual([
    { id: "session-1", accessToken: "token-2", profileId: "profile-1", keepalive: false },
  ]);
});

it("stops the session when the page is hidden for good, in a request that can outlive it", async () => {
  const hook = renderHook(() => useLiveSession("ch-a", config), { wrapper });
  await waitFor(() => expect(hook.result.current.state.status).toBe("playing"));
  pageEvent("pagehide", false);
  expect(api.stops).toMatchObject([{ id: "session-1", keepalive: true }]);
});

it("stops the session when the page is kept for back and forward, and starts again on return", async () => {
  const hook = renderHook(() => useLiveSession("ch-a", config), { wrapper });
  await waitFor(() => expect(hook.result.current.state.status).toBe("playing"));
  pageEvent("pagehide", true);
  expect(api.stops).toMatchObject([{ id: "session-1", keepalive: true }]);
  expect(hook.result.current.state.status).toBe("idle");

  pageEvent("pageshow", true);
  await waitFor(() => expect(hook.result.current.state.status).toBe("playing"));
  expect(api.starts).toHaveLength(2);
});

it("does not send a request as another login: after a sign-in as someone else it goes out as it was started", async () => {
  const hook = renderHook(() => useLiveSession("ch-a", config), { wrapper });
  await waitFor(() => expect(hook.result.current.state.status).toBe("playing"));
  // Someone else signed in in this tab: a new login, with its own token.
  api.token = "token-of-someone-else";
  api.version = 2;
  hook.unmount();
  // The stop carries the login that started the session; the request layer refuses it as stale.
  expect(api.stops).toMatchObject([
    { id: "session-1", accessToken: "token-1", profileId: "profile-1" },
  ]);
});

const HEVC = {
  video_codecs: ["hevc"],
  dynamic_ranges: ["hdr10", "hlg"],
  max_width: 3840,
  max_height: 2160,
};
const watching = (channelId: string, maxBitrateKbps: number | null = null) =>
  renderHook(({ id, limit }) => useLiveSession(id, config, id, limit), {
    wrapper,
    initialProps: { id: channelId, limit: maxBitrateKbps },
  });

it("asks for HEVC with the viewer's limit, from a server that says it gives it", async () => {
  browser();
  const hook = watching("ch-a", 8_000);
  await waitFor(() => expect(hook.result.current.state.status).toBe("playing"));
  // Changed since, as by a phone's move to mobile data: the next channel starts with that.
  hook.rerender({ id: "ch-b", limit: 2_000 });
  await waitFor(() => expect(api.said).toHaveLength(2));
  expect(api.said).toEqual([
    { ...HEVC, max_bitrate: 8_000_000 },
    { ...HEVC, max_bitrate: 2_000_000 },
  ]);
});

it("says nothing of HEVC to a server that does not take it, nor from a browser that can't play it", async () => {
  browser();
  api.liveHevc = undefined;
  const older = watching("ch-a");
  await waitFor(() => expect(older.result.current.state.status).toBe("playing"));
  older.unmount();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
  api.liveHevc = true;
  api.capabilityReads = 0;
  const plain = watching("ch-a");
  await waitFor(() => expect(plain.result.current.state.status).toBe("playing"));
  expect(api.said).toEqual([{}, {}]);
  // Nothing more is asked of the server than before.
  expect(api.capabilityReads).toBe(0);
});

it("leaves HEVC out for a channel where it failed, also after the page was left", async () => {
  browser();
  const hook = watching("ch-failed");
  await waitFor(() => expect(hook.result.current.state.status).toBe("playing"));
  act(() => hook.result.current.controller.playerFailed("picture"));
  await waitFor(() => expect(hook.result.current.state.status).toBe("playing"));
  hook.unmount();
  const again = watching("ch-failed");
  await waitFor(() => expect(again.result.current.state.status).toBe("playing"));
  expect(api.said).toEqual([HEVC, {}, {}]);
});

it("asks for HEVC again on the viewer's next try when the server won't convert the channel", async () => {
  browser();
  const hook = watching("ch-kept");
  await waitFor(() => expect(hook.result.current.state.status).toBe("playing"));
  api.refuse = limitProblem("conversion_off");
  act(() => hook.result.current.controller.playerFailed("picture"));
  await waitFor(() => expect(hook.result.current.state.status).toBe("refused"));
  expect(hook.result.current.state).toMatchObject({ refusal: { again: true } });
  act(() => hook.result.current.controller.retry());
  await waitFor(() => expect(hook.result.current.state.status).toBe("playing"));
  expect(api.said).toEqual([HEVC, {}, HEVC]);
});

it("asks for a quick start, and for an answer once there is one, only of a server that has them", async () => {
  browser();
  api.liveHevc = false;
  api.answersWith = { state: "starting" };
  for (const [quickStart, said, wait] of [
    [true, { quick_start: true }, 10],
    [undefined, {}, undefined],
  ] as const) {
    api.quickStart = quickStart;
    api.said.length = 0;
    api.waits.length = 0;
    const hook = watching(`ch-quick-${quickStart}`);
    await waitFor(() => expect(hook.result.current.state.status).toBe("playing"), {
      timeout: 3_000,
    });
    expect(api.said).toEqual([said]);
    expect(api.waits).toEqual([wait]);
    hook.unmount();
  }
});

// While a cluster is upgraded, the server that answers can be newer than the one that has
// the channel's stream, which it hands the start to.
it("starts without a quick start where the stream's server does not know of them", async () => {
  browser();
  api.liveHevc = false;
  api.quickStart = true;
  const refusal = (location: string) =>
    new V2ProblemError("test", {
      type: "https://siloserver.org/docs/api/v2/problems/validation_failed",
      title: "Validation failed",
      status: 422,
      detail: "unexpected property",
      instance: "urn:silo:request:test",
      errors: [{ location, detail: "unexpected property", code: "unknown_field" }],
    } as never);
  api.refuse = refusal("body.client_capabilities.quick_start");
  const hook = watching("ch-older");
  await waitFor(() => expect(hook.result.current.state.status).toBe("playing"));
  expect(api.said).toEqual([{ quick_start: true }, {}]);
  hook.unmount();

  api.said.length = 0;
  api.refuse = refusal("body.attempt_id");
  const other = watching("ch-refused");
  await waitFor(() => expect(other.result.current.state.status).toBe("refused"));
  expect(api.said).toEqual([{ quick_start: true }]);
});
