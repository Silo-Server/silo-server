import { vi } from "vitest";

import { V2ProblemError } from "@/api/v2/request";
import type { TVLiveSession, TVLiveSessionStart } from "@/api/v2/tvLive";

import started from "../../../../contracts/api/v2/fixtures/tv_live_session_started.json";
import { LiveSessionController, type LiveSessionDeps, type LiveState } from "./liveSession";

export const session = (over: Partial<TVLiveSession> = {}): TVLiveSession => ({
  ...(started as TVLiveSession),
  ...over,
});

export function limitProblem(code: string) {
  return new V2ProblemError(
    "test",
    {
      type: "https://siloserver.org/docs/api/v2/problems/tv_stream_limit_reached",
      title: "Stream limit reached",
      status: 409,
      detail: "No stream is free.",
      instance: "urn:silo:request:test",
      errors: [{ location: "body", detail: "limit", code }],
    } as never,
    null,
  );
}

/** A controller over a fake server, with every call recorded. */
export function setup(over: Partial<LiveSessionDeps> = {}) {
  let ids = 0;
  const starts: { channelId: string; body: TVLiveSessionStart }[] = [];
  const deps = {
    start: vi.fn(async (channelId: string, body: TVLiveSessionStart) => {
      starts.push({ channelId, body });
      return session({ id: `session-${starts.length}`, channel_id: channelId });
    }),
    read: vi.fn(async (id: string) => session({ id })),
    heartbeat: vi.fn(async (id: string) => session({ id })),
    stop: vi.fn(async () => {}),
    installationId: async () => "install-1",
    newId: () => `id-${++ids}`,
    now: () => Date.now(),
    random: () => 0.5,
    onUnsupported: vi.fn(),
    onLineupChanged: vi.fn(),
    ...over,
  } satisfies LiveSessionDeps;
  const controller = new LiveSessionController(deps);
  const seen: LiveState[] = [];
  controller.subscribe((state) => seen.push(state));
  return { controller, deps, starts, seen };
}

export const flush = () => vi.advanceTimersByTimeAsync(0);
