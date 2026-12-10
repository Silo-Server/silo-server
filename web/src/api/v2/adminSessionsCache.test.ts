import { QueryClient } from "@tanstack/react-query";
import { describe, expect, it } from "vitest";
import type { ProfileRequestContextSnapshot } from "@/api/client";
import type { AdminSession } from "@/api/types";
import {
  adminSessionsKey,
  applyAdminSessionPauseEvent,
  readAdminSessionsKeepingPauseEvents,
} from "./adminSessionsCache";

const authority: ProfileRequestContextSnapshot = {
  accessToken: "token",
  authContextVersion: 1,
  serverOrigin: "https://silo.test",
  profileId: "profile-1",
  profileToken: null,
};

function row(id: string, isPaused: boolean, lifecycleSeq?: number): AdminSession {
  return { session_id: id, is_paused: isPaused, lifecycle_seq: lifecycleSeq } as AdminSession;
}

function cached(client: QueryClient) {
  return client.getQueryData<AdminSession[]>(adminSessionsKey(authority));
}

describe("admin session pause state", () => {
  it("shows a pause or resume event at once, ordered by lifecycle number", () => {
    const client = new QueryClient();
    client.setQueryData(adminSessionsKey(authority), [row("a", false, 4), row("b", false)]);

    applyAdminSessionPauseEvent(client, authority, { session_id: "a", seq: 7, state: "paused" });
    expect(cached(client)?.[0]).toMatchObject({ is_paused: true, lifecycle_seq: 7 });

    // An event older than the row the list already holds changes nothing.
    applyAdminSessionPauseEvent(client, authority, { session_id: "a", seq: 5, state: "playing" });
    expect(cached(client)?.[0]).toMatchObject({ is_paused: true, lifecycle_seq: 7 });

    // A row read before lifecycle numbers existed takes any event.
    applyAdminSessionPauseEvent(client, authority, { session_id: "b", seq: 2, state: "paused" });
    expect(cached(client)?.[1]).toMatchObject({ is_paused: true, lifecycle_seq: 2 });

    // A session the list does not hold, or a malformed frame, is left to the re-read.
    applyAdminSessionPauseEvent(client, authority, { session_id: "c", seq: 9, state: "paused" });
    applyAdminSessionPauseEvent(client, authority, null);
    expect(cached(client)).toEqual([row("a", true, 7), row("b", true, 2)]);
  });

  it("does not extrapolate a resume from a position time before the pause", () => {
    const client = new QueryClient();
    const at = "2026-01-02T03:04:05.000Z";
    const later = "2026-01-02T03:09:05.000Z";
    const live = (id: string, isPaused: boolean, seq: number) =>
      ({
        ...row(id, isPaused, seq),
        position_seconds: 100,
        position_updated_at: at,
      }) as AdminSession;
    client.setQueryData(adminSessionsKey(authority), [
      live("a", true, 1),
      live("b", true, 1),
      live("c", false, 1),
    ]);

    // A resume that carries the session takes its position and time.
    applyAdminSessionPauseEvent(client, authority, {
      session_id: "a",
      seq: 2,
      state: "playing",
      session: { position_seconds: 130, position_updated_at: later },
    });
    // One without them holds the position until the next read.
    applyAdminSessionPauseEvent(client, authority, { session_id: "b", seq: 2, state: "playing" });
    // A repeat of the state the row already has keeps its time.
    applyAdminSessionPauseEvent(client, authority, { session_id: "c", seq: 2, state: "playing" });

    expect(cached(client)?.map((r) => [r.position_seconds, r.position_updated_at])).toEqual([
      [130, later],
      [100, undefined],
      [100, at],
    ]);
  });

  it("stops a pause where the estimate had reached when the event brings no fresh time", () => {
    const client = new QueryClient();
    const tenSecondsAgo = new Date(Date.now() - 10_000).toISOString();
    client.setQueryData(adminSessionsKey(authority), [
      { ...row("a", false, 1), position_seconds: 100, position_updated_at: tenSecondsAgo },
    ]);

    // The event's session repeats the synced position with no time.
    applyAdminSessionPauseEvent(client, authority, {
      session_id: "a",
      seq: 2,
      state: "paused",
      session: { position_seconds: 100 },
    });

    const paused = cached(client)?.[0];
    expect(paused?.position_seconds).toBeGreaterThanOrEqual(110);
    expect(paused?.position_seconds).toBeLessThan(112);
    expect(paused?.position_updated_at).toBeUndefined();
  });

  it("keeps an event's state over a list read that was in flight before it", async () => {
    const client = new QueryClient();
    client.setQueryData(adminSessionsKey(authority), [row("a", false, 4), row("b", false, 8)]);
    let answer: (rows: AdminSession[]) => void = () => {};
    const read = readAdminSessionsKeepingPauseEvents(
      client,
      authority,
      () => new Promise<AdminSession[]>((resolve) => (answer = resolve)),
    );
    // The pause arrives while the read runs; the read answers from before it.
    applyAdminSessionPauseEvent(client, authority, { session_id: "a", seq: 7, state: "paused" });
    answer([row("a", false, 4), row("b", true, 9), row("c", false)]);
    expect(await read).toEqual([row("a", true, 7), row("b", true, 9), row("c", false)]);
  });

  it("keeps an event's position and time over a list read that was in flight before it", async () => {
    const client = new QueryClient();
    const tenSecondsAgo = new Date(Date.now() - 10_000).toISOString();
    const playing = (id: string) =>
      ({
        ...row(id, false, 4),
        position_seconds: 100,
        position_updated_at: tenSecondsAgo,
      }) as AdminSession;
    client.setQueryData(adminSessionsKey(authority), [playing("a"), playing("b")]);
    let answer: (rows: AdminSession[]) => void = () => {};
    const read = readAdminSessionsKeepingPauseEvents(
      client,
      authority,
      () => new Promise<AdminSession[]>((resolve) => (answer = resolve)),
    );
    // While the read runs, "a" pauses, and "b" pauses and resumes.
    applyAdminSessionPauseEvent(client, authority, { session_id: "a", seq: 5, state: "paused" });
    applyAdminSessionPauseEvent(client, authority, { session_id: "b", seq: 5, state: "paused" });
    applyAdminSessionPauseEvent(client, authority, { session_id: "b", seq: 6, state: "playing" });
    const [pausedA, resumedB] = cached(client) ?? [];
    answer([playing("a"), playing("b")]);

    const [a, b] = await read;
    // The pause keeps the position it stopped at, not a later estimate, and
    // the resume keeps no time, rather than the read's from before the pause.
    expect([a?.is_paused, a?.position_seconds, a?.position_updated_at]).toEqual([
      true,
      pausedA?.position_seconds,
      undefined,
    ]);
    expect([b?.is_paused, b?.position_seconds, b?.position_updated_at]).toEqual([
      false,
      resumedB?.position_seconds,
      undefined,
    ]);
  });
});
