import { QueryClient } from "@tanstack/react-query";
import { screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { OPEN_BUTTON, calls, type Args } from "./recaps.test-support";
import {
  LINES,
  CARD,
  deferred,
  event,
  soFar,
  answer,
  serve,
  pointsRead,
  soFarAsks,
  renderCompanion,
  advance,
  settled,
  pause,
  pausedAt,
} from "./soFar.test-support";

const mocks = vi.hoisted(() => ({
  v2: vi.fn<(operation: string, args: Args) => Promise<unknown>>(),
}));

vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
}));

beforeEach(() => {
  mocks.v2.mockReset();
  vi.useFakeTimers({ shouldAdvanceTime: true });
});

afterEach(() => {
  vi.useRealTimers();
});

describe("a seek back before the paused point", () => {
  it("takes the card and the list away, and a late reply does not bring them back", async () => {
    const late = deferred<unknown>();
    serve({ read: () => late.promise });
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await waitFor(() => expect(pointsRead()).toEqual(["1213"]));

    // Still paused, the viewer drags the playhead to 3:00.
    update({ ...pausedAt(1, 180), currentTime: 180, seek: { to: 180 } });
    late.resolve(answer(soFar(1200, [event("Marlow left the harbor.")])));
    await advance(3_000);

    expect(screen.queryByRole("region", CARD), "the card after a seek back").toBeNull();
    await user.click(screen.getByRole("button", OPEN_BUTTON));
    await user.click(await screen.findByRole("tab", { name: "So far" }));
    expect(screen.queryByText("Marlow left the harbor."), "an event after the playhead").toBeNull();
  });

  it("counts at a place the companion replayed from before", async () => {
    serve();
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await screen.findByRole("region", CARD);
    update({ ...pausedAt(1, 250), currentTime: 250, seek: { to: 250, replay: true } });
    const back = { to: 1213 };
    update({ ...pausedAt(1, 1213), currentTime: 1213, seek: back });
    expect(screen.getByRole("region", CARD), "the card after a replay").toBeInTheDocument();

    update({ ...pausedAt(1, 250), currentTime: 250, seek: { to: 250 } });

    await waitFor(() => expect(screen.queryByRole("region", CARD)).toBeNull());
  });

  it("leaves a pause alone when the seek before its report was forward", async () => {
    serve();
    const { update } = renderCompanion();
    update({ paused: true, pauseId: 1, receipt: null });
    update({ paused: true, pauseId: 1, receipt: null, currentTime: 1220, seek: { to: 1220 } });
    update({ ...pausedAt(1, 1213), currentTime: 1220 });
    await advance(2_000);

    expect(await screen.findByRole("region", CARD)).toBeInTheDocument();
  });

  it("reads the point again when the viewer comes back to it after its request was answered", async () => {
    const sent = deferred<unknown>();
    let written = false;
    serve({
      read: () =>
        written
          ? answer(soFar(1200, [event("Marlow left the harbor.")]))
          : answer({ state: "not_started" }),
      post: () => sent.promise,
    });
    // The app's client keeps an answer fresh for minutes.
    const { update } = renderCompanion(
      {},
      new QueryClient({ defaultOptions: { queries: { retry: false, staleTime: 120_000 } } }),
    );
    pause(update, 1, 1213);
    await advance(2_000);
    await waitFor(() => expect(soFarAsks()).toHaveLength(1));

    const seek = { to: 1100 };
    update({ paused: false, pauseId: 1, currentTime: 1100, seek });
    written = true;
    sent.resolve({ state: "preparing" });
    await advance(0);
    update({ paused: false, pauseId: 1, currentTime: 1213, seek });
    pause(update, 2, 1213, { seek });
    await advance(2_000);

    expect(
      await screen.findByRole("button", { name: /Marlow left the harbor/ }),
    ).toBeInTheDocument();
  });

  it("reads Just said again at the new place in an open panel", async () => {
    serve();
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    const { update } = renderCompanion();
    await user.click(await screen.findByRole("button", OPEN_BUTTON));
    await screen.findByText("The tide turns soon, cast off!");

    update({ currentTime: 180, seek: { to: 180 } });

    await waitFor(() => expect(calls(LINES).at(-1)?.[1].query?.at).toBe(180));
  });
});

describe("a seek back by someone else in a Watch Party", () => {
  it.each([true, false])("takes So far away (may seek: %s)", async (canReplay) => {
    serve();
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    const { update } = renderCompanion({ canReplay, inRoom: true });
    pause(update, 1, 1213, { canReplay, inRoom: true });
    await advance(2_000);
    await user.click(await screen.findByRole("button", { name: /^So far/ }));
    await screen.findByText("Marlow left the harbor.");

    // The room moves the playhead; this player started no seek.
    update({ paused: false, pauseId: 1, currentTime: 180, canReplay, inRoom: true });

    await waitFor(() => expect(screen.queryByText("Marlow left the harbor.")).toBeNull());
    await user.click(screen.getByRole("tab", { name: "Just said" }));
    await waitFor(() => expect(calls(LINES).at(-1)?.[1].query?.at).toBe(180));
  });
});

describe("what is not a seek back", () => {
  it("is a stream that starts again from nothing", async () => {
    serve();
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await screen.findByRole("region", CARD);

    update({ ...pausedAt(1, 1213), currentTime: 0 });
    update({ ...pausedAt(1, 1213), currentTime: 1213 });

    expect(screen.getByRole("region", CARD)).toBeInTheDocument();
  });

  it("is a short pause further on, for the point before it", async () => {
    serve();
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await user.click(await screen.findByRole("button", { name: /^So far/ }));
    update({ paused: false, pauseId: 1, currentTime: 1500 });
    pause(update, 2, 1500, { currentTime: 1500 });
    update({ ...pausedAt(2, 1500), currentTime: 1400, seek: { to: 1400 } });

    expect(screen.getByText("Marlow left the harbor.")).toBeInTheDocument();
  });

  it("is the pause a Watch Party makes until everyone is ready", async () => {
    serve();
    const { client, update } = renderCompanion({ inRoom: true });
    pause(update, 1, 1213, { inRoom: true });
    await advance(2_000);
    await waitFor(() => expect(pointsRead()).toEqual(["1213"]));
    const seek = { to: 250, replay: true };
    update({ paused: false, pauseId: 1, currentTime: 250, inRoom: true, seek });

    const waiting = { inRoom: true, roomWaiting: true, currentTime: 250, seek };
    pause(update, 2, 250, waiting);
    await advance(3_000);
    update({ ...pausedAt(2, 250), ...waiting, roomWaiting: false });
    await advance(3_000);
    await settled(client);

    expect(pointsRead(), "points read for the room's own pause").toEqual(["1213"]);
  });
});

describe("a minimized player", () => {
  it("asks for nothing when the viewer pauses it", async () => {
    serve({ read: () => answer({ state: "not_started" }) });
    const { client, update } = renderCompanion();
    await settled(client);

    update({ enabled: false });
    pause(update, 1, 1213, { enabled: false });
    await advance(3_000);
    await settled(client);

    expect(pointsRead(), "points read while minimized").toEqual([]);
    expect(soFarAsks(), "recaps asked for while minimized").toHaveLength(0);

    // The viewer plays on and brings the player back: that pause is over.
    update({ enabled: false, paused: false, pauseId: 1 });
    update({ paused: false, pauseId: 1, currentTime: 1225 });
    await advance(3_000);
    await settled(client);
    expect(soFarAsks(), "recaps asked for after the player came back").toHaveLength(0);
  });
});
