import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import type { TVTune } from "@/api/v2/tv";
import { ChannelTuner, livePositionSeconds, type TunerState } from "./channelTuner";

const T0 = Date.parse("2026-01-02T18:04:05.000Z");
const MINUTE = 60_000;
const iso = (ms: number) => new Date(ms).toISOString();

function onAir(programId: string, fileId: string, slotEndMs: number, position = 2045): TVTune {
  return {
    status: "on_air",
    mode: "scheduled",
    server_time: iso(Date.now()),
    lineup_revision: "rev",
    file_id: fileId,
    start_position_seconds: position,
    slot_end_at: iso(slotEndMs),
    program: {
      id: programId,
      channel_id: "ch",
      title: programId,
      start_at: iso(T0 - 2045_000),
      end_at: iso(slotEndMs),
      categories: [],
      is_live: false,
      is_new: false,
    },
  };
}

function unavailable(retryAfterSeconds: number): TVTune {
  return {
    status: "unavailable",
    mode: "scheduled",
    server_time: iso(Date.now()),
    lineup_revision: "rev",
    reason: "no_program",
    retry_after_seconds: retryAfterSeconds,
  };
}

/** A tuner whose tune answers come from `answers`, in order; the last one repeats. */
function tunerWith(answers: (() => TVTune | Promise<TVTune>)[]) {
  const states: TunerState[] = [];
  let call = 0;
  const tune = vi.fn(async (_channelId: string, _signal: AbortSignal) =>
    answers[Math.min(call++, answers.length - 1)]!(),
  );
  const tuner = new ChannelTuner({
    tune,
    onState: (state) => states.push(state),
    isNotFound: (error) => (error as { status?: number }).status === 404,
  });
  return { tuner, tune, states, last: () => states.at(-1)! };
}

/** A tune answer the test settles when it chooses, to order it against other events. */
function held() {
  let settle!: (answer: TVTune) => void;
  const promise = new Promise<TVTune>((resolve) => {
    settle = resolve;
  });
  return { promise, settle };
}

function playKeyOf(state: TunerState): string {
  if (state.status !== "on_air") throw new Error(`not on air: ${state.status}`);
  return state.playKey;
}

const statuses = (states: TunerState[]) => states.map((state) => state.status);
/** How many different plays the player was handed. */
const plays = (states: TunerState[]) =>
  new Set(states.flatMap((state) => (state.status === "on_air" ? [state.playKey] : []))).size;
const flush = () => vi.advanceTimersByTimeAsync(0);

beforeEach(() => {
  vi.useFakeTimers();
  vi.setSystemTime(T0);
});
afterEach(() => {
  vi.useRealTimers();
});

describe("ChannelTuner at a program boundary", () => {
  // The slot is as long as its file, so the slot's end and the file's end
  // arrive within moments of each other, in any order.
  const SLOT_END = T0 + MINUTE;
  const first = () => onAir("first", "4217", SLOT_END);
  const second = () => onAir("second", "4218", SLOT_END + 30 * MINUTE, 0);

  async function tunedToFirst(next: () => TVTune | Promise<TVTune>, ...later: (() => TVTune)[]) {
    const setup = tunerWith([first, next, ...later]);
    setup.tuner.start("ch");
    await flush();
    return { ...setup, firstKey: playKeyOf(setup.last()) };
  }

  it("slot end, tune answer, then the old file's end: the late end changes nothing", async () => {
    const { tuner, tune, states, last, firstKey } = await tunedToFirst(second);

    await vi.advanceTimersByTimeAsync(MINUTE + 1_000);
    const secondKey = playKeyOf(last());
    expect(secondKey).not.toBe(firstKey);
    // The outgoing player reports its end after the next program is set.
    tuner.programEnded(firstKey);
    await vi.advanceTimersByTimeAsync(5_000);

    expect(last()).toMatchObject({ status: "on_air", playKey: secondKey, tune: { fileId: 4218 } });
    expect(tune).toHaveBeenCalledTimes(2);
    expect(plays(states)).toBe(2);
    expect(statuses(states)).not.toContain("unavailable");
    tuner.stop();
  });

  it("slot end, the old file's end, then the tune answer: still one tune and one new play", async () => {
    const answer = held();
    const { tuner, tune, states, last, firstKey } = await tunedToFirst(() => answer.promise);

    await vi.advanceTimersByTimeAsync(MINUTE + 1_000);
    expect(tune).toHaveBeenCalledTimes(2);
    tuner.programEnded(firstKey);
    await flush();
    // The tune in flight decides; the end asks for nothing more.
    expect(tune).toHaveBeenCalledTimes(2);
    expect(tune.mock.calls[1]![1].aborted).toBe(false);

    answer.settle(second());
    await vi.advanceTimersByTimeAsync(5_000);

    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4218 } });
    expect(tune).toHaveBeenCalledTimes(2);
    expect(plays(states)).toBe(2);
    expect(statuses(states)).not.toContain("unavailable");
    tuner.stop();
  });

  it("the file's end up to 5 seconds before the slot end: the picture holds, then one tune", async () => {
    const { tuner, tune, states, last, firstKey } = await tunedToFirst(second);

    await vi.advanceTimersByTimeAsync(MINUTE - 5_000);
    tuner.programEnded(firstKey);
    await flush();
    // No "nothing playing" card for the moment before the next program.
    expect(last()).toMatchObject({ status: "on_air", playKey: firstKey });
    expect(tune).toHaveBeenCalledTimes(1);

    await vi.advanceTimersByTimeAsync(6_000);

    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4218 } });
    expect(tune).toHaveBeenCalledTimes(2);
    expect(plays(states)).toBe(2);
    expect(statuses(states)).not.toContain("unavailable");
    tuner.stop();
  });

  it("the file's end after the slot end, before any tune was due: it asks once", async () => {
    // This device's clock runs behind the server's, so its timer is late.
    const { tuner, tune, states, last, firstKey } = await tunedToFirst(second);
    vi.setSystemTime(SLOT_END + 2_000);

    tuner.programEnded(firstKey);
    tuner.programEnded(firstKey);
    await flush();

    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4218 } });
    expect(tune).toHaveBeenCalledTimes(2);
    expect(plays(states)).toBe(2);
    tuner.stop();
  });

  it("an answer that still names the ended program waits, and does not loop", async () => {
    // The server's clock has not crossed the boundary this device's has.
    const { tuner, tune, states, last, firstKey } = await tunedToFirst(first, first, second);

    await vi.advanceTimersByTimeAsync(MINUTE + 450);
    expect(last()).toMatchObject({ status: "on_air", playKey: firstKey });
    tuner.programEnded(firstKey);
    await flush();
    // The file is over and the schedule still names it: replaying it would
    // start the program again.
    expect(tune).toHaveBeenCalledTimes(3);
    expect(last()).toMatchObject({ status: "unavailable", reason: "between" });

    await vi.advanceTimersByTimeAsync(900);
    expect(tune).toHaveBeenCalledTimes(3);
    await vi.advanceTimersByTimeAsync(200);

    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4218 } });
    expect(tune).toHaveBeenCalledTimes(4);
    expect(plays(states)).toBe(2);
    tuner.stop();
  });

  it("shows nothing playing until the slot ends when the file is shorter than its slot", async () => {
    const { tuner, tune, states, last, firstKey } = await tunedToFirst(second);

    await vi.advanceTimersByTimeAsync(20_000);
    tuner.programEnded(firstKey);
    await flush();
    expect(last()).toMatchObject({ status: "unavailable", reason: "between" });
    // Nothing is asked: the slot's end is already known.
    expect(tune).toHaveBeenCalledTimes(1);

    await vi.advanceTimersByTimeAsync(41_000);

    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4218 } });
    expect(tune).toHaveBeenCalledTimes(2);
    expect(plays(states)).toBe(2);
    tuner.stop();
  });

  it("runs thirty boundaries with one tune and one new play each, whatever the order", async () => {
    const SLOT = 10_000;
    const { tuner, tune, states, last } = tunerWith([
      () => {
        const index = Math.floor((Date.now() - T0) / SLOT);
        return onAir(`p${index}`, String(5000 + index), T0 + (index + 1) * SLOT, 0);
      },
    ]);
    tuner.start("ch");
    await vi.advanceTimersByTimeAsync(1_000);

    // Each pass starts one second into a slot and ends one second into the next.
    for (let boundary = 1; boundary <= 30; boundary++) {
      const endingKey = playKeyOf(last());
      // When the outgoing file ends, measured from the end of its slot:
      // before it, after it but before the tune, and after the tune's answer.
      const fileEndsAt = [-300, 100, 500][boundary % 3]!;
      await vi.advanceTimersByTimeAsync(SLOT - 1_000 + fileEndsAt);
      tuner.programEnded(endingKey);
      await vi.advanceTimersByTimeAsync(1_000 - fileEndsAt);

      expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 5000 + boundary } });
    }

    expect(plays(states)).toBe(31);
    expect(tune).toHaveBeenCalledTimes(31);
    expect(statuses(states)).not.toContain("unavailable");
    tuner.stop();
  });
});

describe("ChannelTuner", () => {
  it("asks nothing before the slot is over", async () => {
    const { tuner, tune } = tunerWith([() => onAir("first", "4217", T0 + MINUTE)]);

    tuner.start("ch");
    await vi.advanceTimersByTimeAsync(59_000);

    expect(tune).toHaveBeenCalledTimes(1);
    tuner.stop();
  });

  it("drops the answer for the channel before", async () => {
    const slow = held();
    const { tuner, states, last } = tunerWith([
      () => slow.promise,
      () => onAir("on-b", "4300", T0 + 30 * MINUTE),
    ]);

    tuner.start("a");
    tuner.start("b");
    await flush();
    slow.settle(onAir("on-a", "4200", T0 + 30 * MINUTE));
    await flush();

    expect(last()).toMatchObject({ status: "on_air", channelId: "b", tune: { fileId: 4300 } });
    expect(states.some((state) => state.status === "on_air" && state.channelId === "a")).toBe(
      false,
    );
    tuner.stop();
  });

  it("says nothing after it was stopped", async () => {
    const slow = held();
    const { tuner, states } = tunerWith([() => slow.promise]);

    tuner.start("ch");
    tuner.stop();
    slow.settle(onAir("late", "4217", T0 + 30 * MINUTE));
    await vi.advanceTimersByTimeAsync(10 * MINUTE);

    expect(statuses(states)).toEqual(["tuning"]);
  });

  it("waits out an unavailable channel for as long as the server said, then tunes again", async () => {
    const { tuner, tune, last } = tunerWith([
      () => unavailable(45),
      () => onAir("back", "4217", Date.now() + 30 * MINUTE, 0),
    ]);

    tuner.start("ch");
    await flush();
    expect(last()).toMatchObject({ status: "unavailable", reason: "no_program" });

    await vi.advanceTimersByTimeAsync(44_000);
    expect(tune).toHaveBeenCalledTimes(1);
    await vi.advanceTimersByTimeAsync(1_500);
    expect(tune).toHaveBeenCalledTimes(2);
    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4217 } });
    tuner.stop();
  });

  it("reports a channel outside the lineup and stops asking", async () => {
    const { tuner, tune, last } = tunerWith([
      () => Promise.reject(Object.assign(new Error("not found"), { status: 404 })),
    ]);

    tuner.start("gone");
    await flush();
    expect(last()).toEqual({ status: "not_found", channelId: "gone" });

    // Neither the clock, a return to the tab nor a schedule rebuild brings a
    // channel back into the lineup.
    tuner.verify();
    tuner.scheduleMayHaveChanged({ lineupChanged: false });
    await vi.advanceTimersByTimeAsync(10 * MINUTE);
    expect(tune).toHaveBeenCalledTimes(1);
    tuner.stop();
  });

  it("tunes a channel that was gone again when the lineup changes", async () => {
    const { tuner, tune, last } = tunerWith([
      () => Promise.reject(Object.assign(new Error("not found"), { status: 404 })),
      () => onAir("back", "4217", T0 + 30 * MINUTE),
    ]);
    tuner.start("ch");
    await flush();
    expect(last().status).toBe("not_found");

    tuner.scheduleMayHaveChanged({ lineupChanged: true });
    await vi.advanceTimersByTimeAsync(2_000);

    expect(tune).toHaveBeenCalledTimes(2);
    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4217 } });
    tuner.stop();
  });

  it("carries the catalog item the tune names, and none from a server that names none", async () => {
    const { tuner, last } = tunerWith([
      () => ({ ...onAir("a", "4217", T0 + MINUTE), media_item_id: "episode:a" }),
      () => onAir("b", "4218", T0 + 30 * MINUTE),
    ]);
    tuner.start("ch");
    await flush();
    expect(last()).toMatchObject({ tune: { mediaItemId: "episode:a" } });

    await vi.advanceTimersByTimeAsync(MINUTE + 1_000);
    const next = last();
    expect(next.status === "on_air" && "mediaItemId" in next.tune).toBe(false);
    tuner.stop();
  });

  it("asks what is on when the play it named cannot start, also while that program is on air", async () => {
    const { tuner, tune, states } = tunerWith([
      () => onAir("a", "4217", T0 + 30 * MINUTE),
      () => unavailable(120),
    ]);
    tuner.start("ch");
    await flush();

    tuner.recheck();
    await flush();

    expect(tune).toHaveBeenCalledTimes(2);
    expect(statuses(states)).toEqual(["tuning", "on_air", "unavailable"]);
    tuner.stop();
  });

  it("leaves the stream alone when a check fails, and asks again", async () => {
    let fail = false;
    const { tuner, tune, states } = tunerWith([
      () => {
        if (fail) throw new TypeError("Failed to fetch");
        return onAir("same", "4217", T0 + 30 * MINUTE);
      },
    ]);

    tuner.start("ch");
    await flush();
    fail = true;
    tuner.verify();
    await flush();
    fail = false;
    await vi.advanceTimersByTimeAsync(2_500);

    expect(tune).toHaveBeenCalledTimes(3);
    expect(statuses(states)).not.toContain("error");
    expect(plays(states)).toBe(1);
    tuner.stop();
  });

  it("says the channel is unreachable when the first tune fails, and keeps trying", async () => {
    let fail = true;
    const { tuner, tune, last } = tunerWith([
      () => {
        if (fail) throw new TypeError("Failed to fetch");
        return onAir("up", "4217", T0 + 30 * MINUTE);
      },
    ]);

    tuner.start("ch");
    await flush();
    expect(last().status).toBe("error");
    // Each failure waits longer than the one before.
    await vi.advanceTimersByTimeAsync(2_100);
    expect(tune).toHaveBeenCalledTimes(2);
    await vi.advanceTimersByTimeAsync(4_000);
    expect(tune).toHaveBeenCalledTimes(2);
    fail = false;
    await vi.advanceTimersByTimeAsync(1_100);

    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4217 } });
    tuner.stop();
  });
});

describe("ChannelTuner while the viewer is away", () => {
  it("keeps a paused viewer's play across a hidden tab while the program is still on", async () => {
    const { tuner, tune, states, last } = tunerWith([
      () => onAir("long", "4217", T0 + 2 * 60 * MINUTE),
    ]);
    tuner.start("ch");
    await flush();
    const key = playKeyOf(last());

    // A hidden tab's timers run late or not at all; the clock moves on.
    vi.setSystemTime(T0 + 10 * MINUTE);
    tuner.verify();
    await flush();

    expect(tune).toHaveBeenCalledTimes(2);
    expect(playKeyOf(last())).toBe(key);
    expect(plays(states)).toBe(1);
    tuner.stop();
  });

  it("moves on after a hidden tab or sleep only when the program has ended", async () => {
    const slotEnd = T0 + 5 * MINUTE;
    const { tuner, last } = tunerWith([
      () => onAir("first", "4217", slotEnd),
      () => onAir("second", "4218", slotEnd + 30 * MINUTE, 300),
    ]);
    tuner.start("ch");
    await flush();
    const key = playKeyOf(last());

    vi.setSystemTime(T0 + 10 * MINUTE);
    tuner.verify();
    await flush();

    expect(playKeyOf(last())).not.toBe(key);
    expect(last()).toMatchObject({ tune: { fileId: 4218, startPositionSeconds: 300 } });
    tuner.stop();
  });

  it("notices a slot that ended while the device slept, by the wall clock", async () => {
    const slotEnd = T0 + 5 * MINUTE;
    const { tuner, tune, last } = tunerWith([
      () => onAir("first", "4217", slotEnd),
      () => onAir("second", "4218", slotEnd + 30 * MINUTE, 0),
    ]);
    tuner.start("ch");
    await flush();

    // Timers stand still while a device sleeps; the clock does not.
    vi.setSystemTime(T0 + 20 * MINUTE);
    await vi.advanceTimersByTimeAsync(30_000);

    expect(tune).toHaveBeenCalledTimes(2);
    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4218 } });
    tuner.stop();
  });
});

describe("ChannelTuner and schedule events", () => {
  it("checks a playing personal channel for a replacement and keeps an unchanged play", async () => {
    const airing = () => onAir("original", "4217", T0 + 30 * MINUTE);
    const { tuner, states, last } = tunerWith([
      airing,
      airing,
      () => onAir("replacement", "4218", T0 + 30 * MINUTE),
    ]);
    tuner.start("pc_movies");
    await flush();
    const original = playKeyOf(last());

    tuner.scheduleMayHaveChanged({ lineupChanged: false });
    await vi.advanceTimersByTimeAsync(2_000);
    expect(playKeyOf(last())).toBe(original);

    tuner.scheduleMayHaveChanged({ lineupChanged: false });
    await vi.advanceTimersByTimeAsync(2_000);
    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4218 } });
    expect(plays(states)).toBe(2);
    tuner.stop();
  });

  it("asks nothing for a schedule change while a server channel plays", async () => {
    const { tuner, tune } = tunerWith([() => onAir("same", "4217", T0 + 30 * MINUTE)]);
    tuner.start("ch");
    await flush();

    for (let event = 0; event < 20; event++) {
      tuner.scheduleMayHaveChanged({ lineupChanged: false });
      await vi.advanceTimersByTimeAsync(1_000);
    }

    expect(tune).toHaveBeenCalledTimes(1);
    tuner.stop();
  });

  it("answers a burst of lineup changes with one tune, and keeps the play it names", async () => {
    const { tuner, tune, states } = tunerWith([() => onAir("same", "4217", T0 + 30 * MINUTE)]);
    tuner.start("ch");
    await flush();

    for (let event = 0; event < 5; event++) tuner.scheduleMayHaveChanged({ lineupChanged: true });
    await vi.advanceTimersByTimeAsync(2_000);

    expect(tune).toHaveBeenCalledTimes(2);
    expect(plays(states)).toBe(1);
    tuner.stop();
  });

  it("asks at once after a schedule change when nothing is playing", async () => {
    const { tuner, tune, last } = tunerWith([
      () => unavailable(300),
      () => onAir("filled", "4217", T0 + 30 * MINUTE, 0),
    ]);
    tuner.start("ch");
    await flush();

    tuner.scheduleMayHaveChanged({ lineupChanged: false });
    await vi.advanceTimersByTimeAsync(2_000);

    expect(tune).toHaveBeenCalledTimes(2);
    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4217 } });
    tuner.stop();
  });

  it("never cuts a tune in flight short, and asks once more after it", async () => {
    const slow = held();
    const { tuner, tune, last } = tunerWith([
      () => unavailable(300),
      () => slow.promise,
      () => onAir("filled", "4217", T0 + 30 * MINUTE, 0),
    ]);
    tuner.start("ch");
    await flush();
    tuner.verify();
    await flush();
    expect(tune).toHaveBeenCalledTimes(2);

    // Events keep arriving while the tune is on its way.
    for (let event = 0; event < 4; event++) {
      tuner.scheduleMayHaveChanged({ lineupChanged: true });
      tuner.verify();
      await vi.advanceTimersByTimeAsync(1_000);
    }
    expect(tune).toHaveBeenCalledTimes(2);
    expect(tune.mock.calls[1]![1].aborted).toBe(false);

    slow.settle(unavailable(300));
    await vi.advanceTimersByTimeAsync(100);

    expect(tune).toHaveBeenCalledTimes(3);
    expect(last()).toMatchObject({ status: "on_air", tune: { fileId: 4217 } });
    tuner.stop();
  });
});

describe("livePositionSeconds", () => {
  it("is the tuned position plus the time since the answer arrived", () => {
    const tune = {
      fileId: 4217,
      startPositionSeconds: 2045,
      slotEndAtMs: T0 + 60 * MINUTE,
      program: onAir("p", "4217", T0).program!,
      lineupRevision: "rev",
      receivedAtMs: T0,
      clockOffsetMs: 0,
    };

    expect(livePositionSeconds(tune, T0)).toBe(2045);
    expect(livePositionSeconds(tune, T0 + 12_500)).toBe(2057.5);
  });
});

describe("ChannelTuner on a live channel", () => {
  const live = (programId: string | null, endMs: number): TVTune => ({
    status: "session_required",
    mode: "live",
    server_time: iso(Date.now()),
    lineup_revision: "rev",
    ...(programId
      ? {
          program: {
            id: programId,
            channel_id: "ch",
            title: programId,
            start_at: iso(T0 - MINUTE),
            end_at: iso(endMs),
            categories: [],
            is_live: true,
            is_new: false,
          },
        }
      : {}),
  });

  it("says the channel plays through a session, with the program on air", async () => {
    const { tuner, last } = tunerWith([() => live("news", T0 + 10 * MINUTE)]);
    tuner.start("ch");
    await flush();
    expect(last()).toMatchObject({ status: "live", channelId: "ch", program: { id: "news" } });
  });

  it("asks again when the program on air ends, so the header follows the guide", async () => {
    const { tuner, tune, last } = tunerWith([
      () => live("news", T0 + 2 * MINUTE),
      () => live("weather", T0 + 30 * MINUTE),
    ]);
    tuner.start("ch");
    await flush();
    await vi.advanceTimersByTimeAsync(2 * MINUTE + 1_500);
    expect(tune).toHaveBeenCalledTimes(2);
    expect(last()).toMatchObject({ status: "live", program: { id: "weather" } });
  });

  it("keeps the picture when a re-check fails, and asks again later", async () => {
    let calls = 0;
    const { tuner, states, last } = tunerWith([
      () => {
        if (++calls === 2) throw new Error("offline");
        return live(calls === 1 ? "news" : "weather", T0 + (calls === 1 ? 2 : 30) * MINUTE);
      },
    ]);
    tuner.start("ch");
    await flush();
    await vi.advanceTimersByTimeAsync(2 * MINUTE + 1_500);
    expect(states.map((state) => state.status)).not.toContain("error");
    expect(last()).toMatchObject({ status: "live", program: { id: "news" } });
    await vi.advanceTimersByTimeAsync(MINUTE);
    expect(last()).toMatchObject({ status: "live", program: { id: "weather" } });
  });

  it("times the next ask by the server's clock, so a device clock that runs ahead does not ask every second", async () => {
    // The device is two minutes ahead of the server; the program has a minute left by the server's clock.
    const answer = (): TVTune => ({
      ...live("news", Date.now() - MINUTE),
      server_time: iso(Date.now() - 2 * MINUTE),
    });
    const { tuner, tune } = tunerWith([answer]);
    tuner.start("ch");
    await flush();
    await vi.advanceTimersByTimeAsync(30_000);
    expect(tune).toHaveBeenCalledTimes(1);
  });

  it("stays live with no program, and asks again in a few minutes", async () => {
    const { tuner, tune, last } = tunerWith([() => live(null, 0)]);
    tuner.start("ch");
    await flush();
    expect(last()).toMatchObject({ status: "live", channelId: "ch" });
    expect(last()).not.toHaveProperty("program");
    await vi.advanceTimersByTimeAsync(5 * MINUTE + 1_000);
    expect(tune).toHaveBeenCalledTimes(2);
  });
});
