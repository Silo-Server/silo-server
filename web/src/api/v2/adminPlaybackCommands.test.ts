import { afterEach, beforeEach, expect, it, vi } from "vitest";
import { setAccessToken, setProfileId, setProfileToken, setRefreshToken } from "@/api/client";
import {
  allocateAdminPlaybackCommand,
  latestSequenceOf,
  sendAdminPlaybackCommand,
} from "./adminPlaybackCommands";

function response(body: unknown, status = 202, headers: Record<string, string> = {}) {
  return new Response(JSON.stringify(body), {
    status,
    headers: {
      "Content-Type": status >= 400 ? "application/problem+json" : "application/json",
      ...headers,
    },
  });
}

const staleProblem = {
  type: "https://siloserver.org/docs/api/v2/problems/conflict",
  title: "Conflict",
  status: 409,
  detail: "The command sequence is behind the session's latest applied command.",
};

const receipt = {
  command_id: "3fa85f64-5717-4562-b3fc-2c963f66afa6",
  sequence: 7,
  outcome: "applied",
  delivery: "dispatched",
};

beforeEach(() => {
  localStorage.clear();
  sessionStorage.clear();
  setAccessToken("account");
  setRefreshToken("refresh");
  setProfileId("owner");
  setProfileToken(null);
});
afterEach(() => vi.unstubAllGlobals());

it("allocates above the latest sequence another administrator applied", async () => {
  // Another browser, with a clock far ahead of this one, already applied a
  // command at a sequence this allocator's clock will not reach for a while.
  const ahead = Date.now() + 60 * 60 * 1000;
  const fetch = vi
    .fn<typeof globalThis.fetch>()
    .mockImplementationOnce(async () =>
      response(staleProblem, 409, { "X-Silo-Latest-Sequence": String(ahead) }),
    )
    .mockImplementationOnce(async () =>
      response(staleProblem, 409, { "X-Silo-Latest-Sequence": String(ahead - 30 * 60 * 1000) }),
    );
  vi.stubGlobal("fetch", fetch);
  const refused = allocateAdminPlaybackCommand("s-skew");
  expect(refused.sequence).toBeLessThan(ahead);
  const failure = await sendAdminPlaybackCommand({
    sessionId: "s-skew",
    action: "pause",
    identity: refused,
  }).catch((error: unknown) => error);
  expect(failure).toMatchObject({ status: 409, problemType: "conflict" });
  expect(latestSequenceOf(failure)).toBe(ahead);
  expect(latestSequenceOf(new Error("plain"))).toBeNull();
  // The refusal raises the next allocation above the applied command.
  const next = allocateAdminPlaybackCommand("s-skew");
  expect(next.sequence).toBeGreaterThan(ahead);
  expect(allocateAdminPlaybackCommand("s-other").sequence).toBeLessThan(ahead);
  // A delayed refusal with a lower floor must not move this browser backward.
  await expect(
    sendAdminPlaybackCommand({ sessionId: "s-skew", action: "pause", identity: next }),
  ).rejects.toMatchObject({ status: 409, problemType: "conflict" });
  expect(allocateAdminPlaybackCommand("s-skew").sequence).toBeGreaterThan(next.sequence);
  expect(fetch).toHaveBeenCalledTimes(2);
});

it("repeats a command whose outcome is unknown with the same identity, and only that command", async () => {
  const noReply = {
    type: "https://siloserver.org/docs/api/v2/problems/dependency_unavailable",
    title: "Service Unavailable",
    status: 503,
    detail: "The server holding this playback session did not answer in time.",
  };
  // 503: the replica holding the lane did not answer; 200/202: a receipt.
  const statuses = [503, 200, 503, 202, 503, 202, 503, 202];
  const bodies: Array<{ command_id: string; sequence: number }> = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof globalThis.fetch>().mockImplementation(async (_url, init) => {
      const body = JSON.parse(String(init?.body));
      bodies.push(body);
      const status = statuses.shift()!;
      return status === 503 ? response(noReply, 503) : response({ ...receipt, ...body }, status);
    }),
  );
  const pause = { sessionId: "s-retry", action: "pause" } as const;
  const send = (request: Parameters<typeof sendAdminPlaybackCommand>[0]) =>
    sendAdminPlaybackCommand(request).catch((error: unknown) => error);

  // The owner did not answer: the repeat carries the same identity.
  await send(pause);
  await send(pause);
  expect(bodies[1]).toEqual(bodies[0]);

  // That answer settled it; the next pause is a new command.
  await send(pause);
  expect(bodies[2]!.command_id).not.toBe(bodies[0]!.command_id);
  expect(bodies[2]!.sequence).toBeGreaterThan(bodies[0]!.sequence);

  // A different command for the session is not a repeat of the unknown one.
  await send({ ...pause, action: "resume" });
  expect(bodies[3]!.command_id).not.toBe(bodies[2]!.command_id);

  // Nor is the same command under another profile.
  await send(pause);
  setProfileId("someone-else");
  await send(pause);
  expect(bodies[5]!.command_id).not.toBe(bodies[4]!.command_id);

  // Switching away and back installs the profile's proof again: also a change.
  await send(pause);
  setProfileId("owner");
  setProfileToken(null);
  setProfileId("someone-else");
  setProfileToken(null);
  await send(pause);
  expect(bodies[7]!.command_id).not.toBe(bodies[6]!.command_id);
});

it("sends each remote-control value under its contract key and refuses out-of-range values", async () => {
  const sent: Array<{ url: string; body: Record<string, unknown> }> = [];
  vi.stubGlobal(
    "fetch",
    vi.fn<typeof globalThis.fetch>().mockImplementation(async (url, init) => {
      const body = JSON.parse(String(init?.body));
      sent.push({ url: String(url), body });
      return response({ ...receipt, ...body, delivery: "acknowledged" });
    }),
  );
  const sessionId = "s-remote";
  await sendAdminPlaybackCommand({ sessionId, action: "seek", positionSeconds: 754.5 });
  await sendAdminPlaybackCommand({ sessionId, action: "set_volume", volume: 0.25 });
  await sendAdminPlaybackCommand({ sessionId, action: "set_audio_track", audioTrackIndex: 2 });
  await sendAdminPlaybackCommand({
    sessionId,
    action: "set_subtitle_track",
    subtitleTrackIndex: -1,
  });
  expect(sent.map(({ url }) => url.split("/").pop())).toEqual([
    "seek",
    "set_volume",
    "set_audio_track",
    "set_subtitle_track",
  ]);
  expect(sent[0]!.body).toMatchObject({ position_seconds: 754.5 });
  expect(sent[1]!.body).toMatchObject({ volume: 0.25 });
  expect(sent[2]!.body).toMatchObject({ audio_track_index: 2 });
  expect(sent[3]!.body).toMatchObject({ subtitle_track_index: -1 });

  for (const invalid of [
    { action: "seek" as const, positionSeconds: -1 },
    { action: "set_volume" as const, volume: 1.5 },
    { action: "set_audio_track" as const },
    { action: "set_subtitle_track" as const, subtitleTrackIndex: -2 },
  ]) {
    await expect(sendAdminPlaybackCommand({ sessionId, ...invalid })).rejects.toThrow(
      /Invalid value/,
    );
  }
  expect(sent).toHaveLength(4);
});
