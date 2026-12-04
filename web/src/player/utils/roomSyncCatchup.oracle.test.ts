/**
 * This oracle owns how a Watch Party viewer follows the room position:
 * the room clock (`roomPositionAt`), the rate nudge (`roomSyncNudgeRate`,
 * `nextRoomNudgeRate`), the correction a command makes (`decideRoomCommand`),
 * the seek-based corrector of a player that cannot change rate, and the
 * duplicate-seek guard (`roomSeekAlreadyPending`), all in
 * `src/player/utils/roomSyncCatchup.ts`.
 *
 * ```ts
 * roomSyncNudgeRate(2) // → 1.04: 1 + sign(d) × clamp(|d| / 25, 1 %, 4 %), on 0.005 steps
 * nextRoomNudgeRate(0.3, false) // → 1: no nudge starts inside the 0.4 s deadband
 * decideRoomCommand({ action: "play", localPlaying: true, rateCapable: true, drift: 3 }) // → rate 1.04
 * decideRoomCommand({ action: "play", localPlaying: true, rateCapable: true, drift: NaN }) // → none
 * observeRoomCorrector(corrector, NaN) // → no measurement: lead and wait unchanged
 * ```
 *
 * Drift is `room position − local position`. What does a playing viewer do
 * when that subtraction is `NaN`, because a clock offset or a position was
 * not a number? "Only a playing viewer more than HARD_SEEK off the room
 * seeks": `NaN` is not more than anything, so it must not seek, and a seek
 * corrector must not fold it into the lead it aims every later seek by.
 *
 * Three parts make the behavior necessary. The deadband and the settle band:
 * a nudge starts only beyond 0.4 s and, once running, stops only within
 * 0.1 s, so a viewer hovering at the edge does not flap between rates. The
 * hard-seek band: a playing viewer that can nudge seeks only beyond 5 s; a
 * viewer that cannot nudge, or is not playing, also seeks beyond 1 s when the
 * element reaches the target in place. The corrector's lead and wait: after
 * each correcting seek, the drift left is added to a lead (never below 0,
 * never above `roomSeekLeadMaxSeconds`), and a seek that left more than 1 s
 * doubles the wait before the next, up to 16 s; one that converged resets
 * it to 1 s.
 *
 * Laws, each stated in the module's comments: the room clock holds a paused
 * reference and advances a playing one at 1x from `execute_at` (never before
 * it, never below 0); the nudge follows the formula and its mirror; the loop's
 * rate follows the deadband and settle band; a command corrects as the
 * bands say, for every finite or `NaN` drift; the corrector aims, spaces and
 * measures its seeks as its comment says, and a non-finite measurement is no
 * measurement, as the shared algorithm's Apple (`WatchPartyInPlaceCatchup`)
 * and Android (`RoomCatchup.fallbackAfterSeek`) implementations hold it; a
 * correcting seek repeats a pending room seek only within 1 s of it and
 * before it goes stale. A broken law shows as a viewer whose playback jumps,
 * stutters, or never converges.
 *
 * How the oracle knows. Each model restates its comment as arithmetic over
 * the plan's inputs, never through the module. Histories mix generated
 * values with every threshold, both sides of it, the quantization ties at
 * 0.0025-rate steps, `-0`, `NaN` and the infinities; the corrector runs
 * generated sequences of seeks, measurements and due checks on a virtual
 * clock.
 *
 * Limits. Infinite drift in a command is not checked: Apple never seeks for
 * it and Android seeks, so the clients disagree. The lead's cap is read from
 * `roomSeekLeadMaxSeconds` (3 s here, 2 s on Apple and Android). The reload
 * budget and `roomMembersLeftBehind` are not owned here.
 */
import fc from "fast-check";
import { differs, oracleProperty, pass, type Observation } from "@tanstack/oracles";
import {
  createRoomSeekCorrector,
  decideRoomCommand,
  nextRoomNudgeRate,
  noteRoomCorrectorSeek,
  observeRoomCorrector,
  roomCorrectorSeekDue,
  roomCorrectorSeekTarget,
  roomPositionAt,
  roomSeekAlreadyPending,
  roomSeekLeadMaxSeconds,
  roomSyncNudgeRate,
  type RoomCommandDecision,
  type RoomSeekCorrector,
} from "@/player/utils/roomSyncCatchup";

/** Runs a production call, recording a throw as data instead of escaping the driver. */
function attempt<T>(call: () => T): T | { threw: string } {
  try {
    return call();
  } catch (error) {
    return { threw: String(error) };
  }
}

// ---- The documented constants (roomSyncCatchup.ts header) ------------------

const DEADBAND = 0.4;
const SETTLE = 0.1;
const HARD_SEEK = 5;
const PAUSED_SEEK = 1;
const LOOP_SETTLE_MS = 1_000;
const BACKOFF_MAX_MS = 16_000;
const DUPLICATE_SECONDS = 1;
const RELOAD_STALE_MS = 30_000;

/** A drift on or beside every band edge, a rate tie, or a non-number. */
const EDGE_DRIFTS = [
  0,
  -0,
  NaN,
  1e-9,
  SETTLE,
  SETTLE + 1e-9,
  DEADBAND,
  DEADBAND + 1e-9,
  PAUSED_SEEK,
  PAUSED_SEEK + 1e-9,
  HARD_SEEK,
  HARD_SEEK + 1e-9,
  0.25,
  1,
  // |d| / 25 lands halfway between two 0.005 rate steps.
  0.3125,
  0.4375,
  0.5625,
  0.6875,
  0.8125,
  0.9375,
];
const edgeDrift = fc.constantFrom(...EDGE_DRIFTS.flatMap((d) => [d, -d]));
const finiteDrift = fc.oneof(edgeDrift, fc.double({ min: -30, max: 30, noNaN: true }));

// ---- Law 1: the nudge rate --------------------------------------------------

const NUDGE = "nudge rate";

/** 1 + sign(d) × clamp(|d| / 25, 0.01, 0.04), its magnitude on 0.005 steps. */
function expectedNudge(drift: number): number {
  if (drift === 0 || Number.isNaN(drift)) return 1;
  const magnitude = Math.min(0.04, Math.max(0.01, Math.abs(drift) / 25));
  // Ties round up, as Math.round does on a positive magnitude (and Swift's
  // .rounded() and Kotlin's roundToInt on the other clients).
  const steps = Math.floor(magnitude * 200 + 0.5);
  return drift > 0 ? (200 + steps) / 200 : (200 - steps) / 200;
}

oracleProperty({
  id: "room-sync-nudge-rate",
  owns: ["src/player/utils/roomSyncCatchup.ts#roomSyncNudgeRate"],
  law: {
    statement:
      "For every finite drift d, roomSyncNudgeRate(d) is 1 + sign(d) × clamp(|d| / 25, 1 %, 4 %) with the magnitude on 0.005 steps, 1 for zero drift, and a speed-up and a slow-down for the same drift are mirror images.",
    authority:
      "roomSyncCatchup.ts roomSyncNudgeRate doc ('1 + sign(d) * clamp(|d| / 25, 1 %, 4 %), quantized to 0.005. Zero drift needs no nudge') and its comment ('a speed-up and a slow-down for the same drift are mirror images').",
    limits: "Infinite drift is outside the domain.",
  },
  histories: {
    arbitrary: finiteDrift,
    runs: 150,
    fixedSeeds: [1],
    states: ["rate tie", "clamped low", "clamped high"],
    constructed: [
      { name: "tie", enters: ["rate tie"], build: () => 0.3125 },
      { name: "small", enters: ["clamped low"], build: () => 1e-9 },
      { name: "large", enters: ["clamped high"], build: () => -HARD_SEEK },
    ],
  },
  reached: (d) => {
    const ratio = Math.abs(d) / 25;
    const states: string[] = [];
    if (d !== 0 && ratio < 0.01) states.push("clamped low");
    if (ratio > 0.04) states.push("clamped high");
    if (ratio >= 0.01 && ratio <= 0.04 && Math.abs(((ratio * 200) % 1) - 0.5) < 1e-9) {
      states.push("rate tie");
    }
    return states;
  },
  model: (d) => ({ rate: expectedNudge(d), mirror: expectedNudge(-d) }),
  driver: (d, observe) => {
    observe(
      "rate",
      attempt(() => roomSyncNudgeRate(d)),
    );
    observe(
      "mirror",
      attempt(() => roomSyncNudgeRate(-d)),
    );
  },
  check: (_d, observations, expected) =>
    differs("rate", NUDGE, observations[0]?.value, expected.rate) ??
    differs("mirror", NUDGE, observations[1]?.value, expected.mirror) ??
    pass,
  calibrations: [
    {
      name: "rate off by a step",
      law: NUDGE,
      history: { constructed: "tie" },
      corrupt: (trace) =>
        trace.map((o, i) => (i === 0 ? { ...o, value: (o.value as number) - 0.005 } : o)),
    },
  ],
});

// ---- Law 2: the drift loop's rate -------------------------------------------

const LOOP = "loop deadband and settle band";
const loopHistory = fc.record({ drift: finiteDrift, nudging: fc.boolean() });
type LoopHistory = typeof loopHistory extends fc.Arbitrary<infer T> ? T : never;

oracleProperty({
  id: "room-sync-loop-rate",
  owns: ["src/player/utils/roomSyncCatchup.ts#nextRoomNudgeRate"],
  law: {
    statement:
      "For every finite drift d, nextRoomNudgeRate(d, nudging) is 1 when |d| is within the settle band (0.1 s) for a running nudge or within the deadband (0.4 s) otherwise, and the nudge rate for d beyond it.",
    authority:
      "roomSyncCatchup.ts nextRoomNudgeRate doc: 'A nudge starts above the deadband and runs until the drift is within SETTLE'; roomSyncDeadbandSeconds and roomSyncSettleSeconds docs.",
    limits: "Infinite drift is outside the domain.",
  },
  histories: {
    arbitrary: loopHistory,
    runs: 150,
    fixedSeeds: [1],
    states: ["between the bands"],
    constructed: [
      {
        name: "hysteresis",
        enters: ["between the bands"],
        build: (): LoopHistory => ({ drift: 0.25, nudging: true }),
      },
      {
        name: "at the deadband",
        enters: [],
        build: (): LoopHistory => ({ drift: DEADBAND, nudging: false }),
      },
      {
        name: "at the settle band",
        enters: [],
        build: (): LoopHistory => ({ drift: -SETTLE, nudging: true }),
      },
    ],
  },
  reached: (h) =>
    Math.abs(h.drift) > SETTLE && Math.abs(h.drift) <= DEADBAND ? ["between the bands"] : [],
  model: (h) => (Math.abs(h.drift) > (h.nudging ? SETTLE : DEADBAND) ? expectedNudge(h.drift) : 1),
  driver: (h, observe) =>
    observe(
      "rate",
      attempt(() => nextRoomNudgeRate(h.drift, h.nudging)),
    ),
  check: (_h, observations, expected) =>
    differs("rate", LOOP, observations[0]?.value, expected) ?? pass,
  calibrations: [
    {
      name: "a running nudge stopped at the deadband",
      law: LOOP,
      history: { constructed: "hysteresis" },
      corrupt: (trace, plan) => (plan.nudging ? trace.map((o) => ({ ...o, value: 1 })) : undefined),
    },
  ],
});

// ---- Law 3: the command's correction ----------------------------------------

const COMMAND = "command correction";
const commandHistory = fc.record({
  action: fc.constantFrom("play" as const, "pause" as const, "seek" as const),
  // From 0 the drift is exact, so band edges arrive unrounded.
  localPositionSeconds: fc.oneof(fc.constant(0), fc.double({ min: 0, max: 1e4, noNaN: true })),
  drift: fc.oneof(edgeDrift, fc.double({ min: -30, max: 30, noNaN: true })),
  localPlaying: fc.boolean(),
  rateCapable: fc.boolean(),
  targetLocallySeekable: fc.boolean(),
});
type CommandHistory = typeof commandHistory extends fc.Arbitrary<infer T> ? T : never;

/** The room position the command carries: the local position moved by the drift. */
const targetOf = (h: CommandHistory) => h.localPositionSeconds + h.drift;

function expectedCommand(h: CommandHistory): RoomCommandDecision {
  // A seek is a room barrier: everyone lands on the same frame.
  if (h.action === "seek") return { kind: "seek" };
  // Drift as the doc defines it, from the positions the command compares.
  const drift = targetOf(h) - h.localPositionSeconds;
  const beyond = (band: number) => Math.abs(drift) > band;
  const inPlace = beyond(PAUSED_SEEK) && h.targetLocallySeekable;
  if (h.action === "play" && h.localPlaying && h.rateCapable) {
    if (beyond(HARD_SEEK)) return { kind: "seek" };
    if (beyond(DEADBAND)) return { kind: "rate", rate: expectedNudge(drift) };
    return { kind: "none" };
  }
  // A viewer that cannot nudge, a pause, or a play from rest seeks a large
  // gap, or a smaller one the element reaches without a rebuild.
  return beyond(HARD_SEEK) || inPlace ? { kind: "seek" } : { kind: "none" };
}

const playing = (base: CommandHistory, drift: number): CommandHistory => ({
  ...base,
  action: "play",
  localPlaying: true,
  rateCapable: true,
  localPositionSeconds: 0,
  drift,
});
const cannotNudge = (base: CommandHistory, drift: number, seekable: boolean): CommandHistory => ({
  ...playing(base, drift),
  rateCapable: false,
  targetLocallySeekable: seekable,
});
const pausing = (base: CommandHistory, drift: number, seekable: boolean): CommandHistory => ({
  ...playing(base, drift),
  action: "pause",
  targetLocallySeekable: seekable,
});

oracleProperty({
  id: "room-sync-command",
  owns: ["src/player/utils/roomSyncCatchup.ts#decideRoomCommand"],
  law: {
    statement:
      "For every command and every finite or NaN drift d: a seek seeks; a play for a playing viewer that can nudge leaves |d| ≤ 0.4 s alone, nudges at the nudge rate up to 5 s, and seeks only beyond 5 s; every other command seeks only beyond 5 s, or beyond 1 s when the element reaches the target in place.",
    authority:
      "roomSyncCatchup.ts header ('Only a playing viewer more than HARD_SEEK off the room seeks. A viewer that is not playing also seeks a smaller drift when the element reaches the target in place'), the constants' docs, and decideRoomCommand's comments.",
    limits:
      "Infinite drift is not generated: Apple never seeks for it and Android does. The host's 2 s command band that Apple and Android apply is not part of this module.",
  },
  histories: {
    arbitrary: commandHistory,
    runs: 200,
    fixedSeeds: [1],
    states: ["drift is NaN for a playing viewer", "nudge band", "in-place seek band"],
    constructed: [
      {
        name: "NaN drift while playing",
        enters: ["drift is NaN for a playing viewer"],
        build: (base) => playing(base, NaN),
      },
      { name: "nudge", enters: ["nudge band"], build: (base) => playing(base, 3) },
      {
        name: "nudge at the hard-seek edge",
        enters: ["nudge band"],
        build: (base) => playing(base, -HARD_SEEK),
      },
      { name: "nudge past the hard-seek edge", enters: [], build: (base) => playing(base, 6) },
      {
        name: "cannot nudge, at the in-place edge",
        enters: [],
        build: (base) => cannotNudge(base, PAUSED_SEEK, true),
      },
      {
        name: "cannot nudge, at the hard-seek edge",
        enters: ["in-place seek band"],
        build: (base) => cannotNudge(base, HARD_SEEK, false),
      },
      {
        name: "cannot nudge, far and not in place",
        enters: [],
        build: (base) => cannotNudge(base, -6, false),
      },
      {
        name: "pause at the hard-seek edge",
        enters: ["in-place seek band"],
        build: (base) => pausing(base, HARD_SEEK, false),
      },
      {
        name: "pause at the in-place edge",
        enters: [],
        build: (base) => pausing(base, -PAUSED_SEEK, true),
      },
      {
        name: "cannot nudge, in place",
        enters: ["in-place seek band"],
        build: (base) => cannotNudge(base, 2, true),
      },
    ],
  },
  reached: (h) => {
    const drift = Math.abs(targetOf(h) - h.localPositionSeconds);
    const states: string[] = [];
    const nudger = h.action === "play" && h.localPlaying && h.rateCapable;
    if (nudger && Number.isNaN(drift)) states.push("drift is NaN for a playing viewer");
    if (nudger && drift > DEADBAND && drift <= HARD_SEEK) states.push("nudge band");
    if (!nudger && h.action !== "seek" && drift > PAUSED_SEEK && drift <= HARD_SEEK) {
      states.push("in-place seek band");
    }
    return states;
  },
  model: expectedCommand,
  driver: (h, observe) => {
    const { drift: _drift, ...input } = h;
    observe(
      "decision",
      attempt(() => decideRoomCommand({ ...input, targetPositionSeconds: targetOf(h) })),
    );
  },
  check: (_h, observations, expected) =>
    differs("decision", COMMAND, observations[0]?.value, expected) ?? pass,
  calibrations: [
    {
      name: "a nudge band drift sought",
      law: COMMAND,
      history: { constructed: "nudge" },
      corrupt: (trace) => trace.map((o) => ({ ...o, value: { kind: "seek" } })),
    },
  ],
});

// ---- Law 4: the seek corrector ----------------------------------------------

const CORRECTOR = "seek corrector";

type CorrectorAction =
  | { kind: "seek"; advanceMs: number }
  | { kind: "measure"; drift: number }
  | { kind: "due"; drift: number; seekable: boolean; advanceMs: number; room: number };

const measuredDrift = fc.oneof(
  edgeDrift,
  fc.constantFrom(Infinity, -Infinity, 1.5, -2, 2.5),
  fc.double({ min: -6, max: 6, noNaN: true }),
);
const correctorAction: fc.Arbitrary<CorrectorAction> = fc.oneof(
  fc.record({ kind: fc.constant("seek" as const), advanceMs: fc.nat(20_000) }),
  fc.record({ kind: fc.constant("measure" as const), drift: measuredDrift }),
  fc.record({
    kind: fc.constant("due" as const),
    drift: measuredDrift,
    seekable: fc.boolean(),
    advanceMs: fc.oneof(fc.constantFrom(0, 999, 1_000, 2_000, 16_000), fc.nat(20_000)),
    room: fc.double({ min: 0, max: 1e4, noNaN: true }),
  }),
);
const correctorHistory = fc.array(correctorAction, { maxLength: 14 });

/** The corrector's documented fields, as a caller reads them. */
const state = (c: RoomSeekCorrector) => ({
  lead: c.leadSeconds,
  wait: c.intervalMs,
  lastSeekAt: c.lastSeekAtMs,
  awaiting: c.awaitingResult,
});

/** What each action owes: the corrector's fields, due verdict and seek target. */
function expectedCorrector(actions: ReadonlyArray<CorrectorAction>) {
  let lead = 0;
  let wait = LOOP_SETTLE_MS;
  let lastSeekAt = Number.NEGATIVE_INFINITY;
  let awaiting = false;
  let now = 0;
  const fields = () => ({ lead, wait, lastSeekAt, awaiting });
  // A new corrector: no lead, the settle wait, no seek yet, nothing to measure.
  const out: unknown[] = [fields()];
  for (const action of actions) {
    if (action.kind === "seek") {
      now += action.advanceMs;
      lastSeekAt = now;
      awaiting = true;
    } else if (action.kind === "measure") {
      // Only the first finite measurement after a seek counts; a non-finite
      // one is no measurement, so the seek still awaits its result.
      if (awaiting && Number.isFinite(action.drift)) {
        awaiting = false;
        lead = Math.min(roomSeekLeadMaxSeconds, Math.max(0, lead + action.drift));
        wait =
          Math.abs(action.drift) > PAUSED_SEEK
            ? Math.min(BACKOFF_MAX_MS, wait * 2)
            : LOOP_SETTLE_MS;
      }
      out.push(fields());
    } else {
      now += action.advanceMs;
      const due =
        action.seekable && Math.abs(action.drift) > PAUSED_SEEK && now - lastSeekAt >= wait;
      out.push({ due, target: action.room + lead });
    }
  }
  return out;
}

oracleProperty({
  id: "room-sync-seek-corrector",
  owns: [
    "src/player/utils/roomSyncCatchup.ts#createRoomSeekCorrector",
    "src/player/utils/roomSyncCatchup.ts#noteRoomCorrectorSeek",
    "src/player/utils/roomSyncCatchup.ts#observeRoomCorrector",
    "src/player/utils/roomSyncCatchup.ts#roomCorrectorSeekDue",
    "src/player/utils/roomSyncCatchup.ts#roomCorrectorSeekTarget",
  ],
  law: {
    statement:
      "For every sequence of correcting seeks, measurements and due checks: the first finite drift measured after a seek is added to the lead (kept within 0 and roomSeekLeadMaxSeconds) and doubles the wait up to 16 s when it exceeds 1 s or resets it to 1 s; a non-finite measurement changes nothing; a seek is due only when the element reaches the target in place, the drift exceeds 1 s, and the wait has passed since the last seek; and the seek aims at the room position plus the lead.",
    authority:
      "roomSyncCatchup.ts RoomSeekCorrector doc and roomLoopSeekDue doc; roomSeekLeadMaxSeconds ('Upper bound on how far ahead of the room a correcting seek aims'); non-finite drift: the shared cross-client algorithm (roomSyncCatchup.ts header) as Apple WatchPartyInPlaceCatchup.step and Android RoomCatchup.fallbackAfterSeek implement it.",
    limits: "The lead's cap is read from roomSeekLeadMaxSeconds, which differs across clients.",
  },
  histories: {
    arbitrary: correctorHistory,
    runs: 150,
    fixedSeeds: [1],
    states: ["non-finite measurement after a seek", "wait backs off to the cap", "lead capped"],
    constructed: [
      {
        name: "NaN landing",
        enters: ["non-finite measurement after a seek"],
        build: (): CorrectorAction[] => [
          { kind: "seek", advanceMs: 0 },
          { kind: "measure", drift: NaN },
          { kind: "measure", drift: 1.5 },
          { kind: "due", drift: 1.5, seekable: true, advanceMs: 2_000, room: 100 },
        ],
      },
      {
        name: "due before any seek",
        enters: [],
        build: (): CorrectorAction[] => [
          { kind: "due", drift: -1.5, seekable: true, advanceMs: 0, room: 10 },
        ],
      },
      {
        name: "misses back off",
        enters: ["wait backs off to the cap", "lead capped"],
        build: (): CorrectorAction[] =>
          Array.from({ length: 6 }, (): CorrectorAction[] => [
            { kind: "seek", advanceMs: 0 },
            { kind: "measure", drift: 2.5 },
          ]).flat(),
      },
    ],
  },
  reached: (actions, _trace, expected) => {
    const states = new Set<string>();
    let awaiting = false;
    for (const action of actions) {
      if (action.kind === "seek") awaiting = true;
      if (action.kind === "measure" && awaiting) {
        if (!Number.isFinite(action.drift)) states.add("non-finite measurement after a seek");
        else awaiting = false;
      }
    }
    for (const entry of expected as Array<{ wait?: number; lead?: number }>) {
      if (entry.wait === BACKOFF_MAX_MS) states.add("wait backs off to the cap");
      if (entry.lead === roomSeekLeadMaxSeconds) states.add("lead capped");
    }
    return states;
  },
  model: (actions) => expectedCorrector(actions),
  driver: (actions, observe) => {
    const created = attempt(() => createRoomSeekCorrector());
    if (!created || "threw" in created) {
      observe("step", created ?? "no corrector");
      return;
    }
    const corrector = created;
    observe("step", state(corrector));
    let now = 0;
    for (const action of actions) {
      if (action.kind === "seek") {
        now += action.advanceMs;
        noteRoomCorrectorSeek(corrector, now);
      } else if (action.kind === "measure") {
        const error = attempt(() => observeRoomCorrector(corrector, action.drift)) as
          | { threw: string }
          | undefined;
        observe("step", { ...state(corrector), ...(error ? { error } : {}) });
      } else {
        now += action.advanceMs;
        observe("step", {
          due: attempt(() => roomCorrectorSeekDue(corrector, action.drift, action.seekable, now)),
          target: attempt(() => roomCorrectorSeekTarget(corrector, action.room)),
        });
      }
    }
  },
  check: (_actions, observations, expected) =>
    differs(
      "step",
      CORRECTOR,
      observations.map((o) => o.value),
      expected,
    ) ?? pass,
  calibrations: [
    {
      name: "the wait never backs off",
      law: CORRECTOR,
      history: { constructed: "misses back off" },
      corrupt: (trace) =>
        trace.map(
          (o): Observation => ({
            ...o,
            value:
              typeof o.value === "object" && o.value !== null && "wait" in o.value
                ? { ...o.value, wait: LOOP_SETTLE_MS }
                : o.value,
          }),
        ),
    },
  ],
});

// ---- Law 5: the room clock --------------------------------------------------

const CLOCK = "room clock";
const clockHistory = fc.record({
  positionSeconds: fc.oneof(
    fc.constantFrom(0, -0, -3),
    fc.double({ min: -10, max: 1e4, noNaN: true }),
  ),
  executeAtServerMs: fc.integer({ min: 0, max: 1e7 }),
  playing: fc.boolean(),
  nowMs: fc.integer({ min: 0, max: 1e7 }),
  offsetMs: fc.integer({ min: -1e5, max: 1e5 }),
});
type ClockHistory = typeof clockHistory extends fc.Arbitrary<infer T> ? T : never;

oracleProperty({
  id: "room-sync-clock",
  owns: ["src/player/utils/roomSyncCatchup.ts#roomPositionAt"],
  law: {
    statement:
      "For every reference and local time, the room position is the reference position while paused, and the reference position plus the server time elapsed since execute_at (none before it) while playing, never below 0.",
    authority:
      "roomSyncCatchup.ts header ('while it plays, the room advances at 1x from execute_at') and roomPositionAt doc; never before execute_at and never below 0 as Android RoomReference.positionAt holds them.",
    limits: "Non-finite positions and clocks are not generated.",
  },
  histories: {
    arbitrary: clockHistory,
    runs: 150,
    fixedSeeds: [1],
    states: ["playing before execute_at"],
    constructed: [
      {
        name: "early",
        enters: ["playing before execute_at"],
        build: (base): ClockHistory => ({
          ...base,
          playing: true,
          positionSeconds: 10,
          executeAtServerMs: 5_000,
          nowMs: 4_000,
          offsetMs: 0,
        }),
      },
    ],
  },
  reached: (h) =>
    h.playing && h.nowMs + h.offsetMs < h.executeAtServerMs ? ["playing before execute_at"] : [],
  model: (h) => {
    const elapsed = h.playing ? Math.max(0, h.nowMs + h.offsetMs - h.executeAtServerMs) / 1000 : 0;
    return Math.max(0, h.positionSeconds + elapsed);
  },
  driver: (h, observe) =>
    observe(
      "position",
      attempt(() =>
        roomPositionAt(
          {
            positionSeconds: h.positionSeconds,
            executeAtServerMs: h.executeAtServerMs,
            playing: h.playing,
          },
          h.nowMs,
          h.offsetMs,
        ),
      ),
    ),
  check: (_h, observations, expected) =>
    differs("position", CLOCK, observations[0]?.value, expected) ?? pass,
  calibrations: [
    {
      name: "the room runs before execute_at",
      law: CLOCK,
      history: { constructed: "early" },
      corrupt: (trace) => trace.map((o) => ({ ...o, value: 9 })),
    },
  ],
});

// ---- Law 6: a correcting seek that repeats a pending room seek --------------

const PENDING = "pending room seek";
const pendingHistory = fc.record({
  issued: fc.option(
    fc.record({
      targetSeconds: fc.double({ min: 0, max: 100, noNaN: true }),
      issuedAtMs: fc.nat(1e6),
    }),
  ),
  pendingOffset: fc.option(
    fc.oneof(fc.constantFrom(0, 1, -1, 1.000001), fc.double({ min: -3, max: 3, noNaN: true })),
  ),
  targetOffset: fc.oneof(
    fc.constantFrom(0, 1, -1, 1.000001),
    fc.double({ min: -3, max: 3, noNaN: true }),
  ),
  ageMs: fc.oneof(fc.constantFrom(0, RELOAD_STALE_MS - 1, RELOAD_STALE_MS), fc.nat(60_000)),
});
type PendingHistory = typeof pendingHistory extends fc.Arbitrary<infer T> ? T : never;

function pendingInputs(h: PendingHistory) {
  const base = h.issued?.targetSeconds ?? 0;
  return {
    issued: h.issued ? { ...h.issued, commandId: null } : null,
    pendingSeconds: h.pendingOffset === null ? null : base + h.pendingOffset,
    targetSeconds: base + h.targetOffset,
    nowMs: (h.issued?.issuedAtMs ?? 0) + h.ageMs,
  };
}

oracleProperty({
  id: "room-sync-pending-seek",
  owns: ["src/player/utils/roomSyncCatchup.ts#roomSeekAlreadyPending"],
  law: {
    statement:
      "For every issued room seek, a seek to a target repeats it only while the element is still heading within 1 s of the issued target, the new target is within 1 s of it, and the issued seek is younger than roomReloadStaleMs.",
    authority:
      "roomSyncCatchup.ts roomSeekAlreadyPending doc and roomSeekDuplicateSeconds doc ('A correction seek within this of a room seek still loading is the same correction').",
    limits: "None beyond the generated ranges.",
  },
  histories: {
    arbitrary: pendingHistory,
    runs: 200,
    fixedSeeds: [1],
    states: ["repeat", "stale"],
    constructed: [
      {
        name: "repeat at the edge",
        enters: ["repeat"],
        build: (base): PendingHistory => ({
          ...base,
          issued: { targetSeconds: 50, issuedAtMs: 1_000 },
          pendingOffset: 1,
          targetOffset: -1,
          ageMs: RELOAD_STALE_MS - 1,
        }),
      },
      {
        name: "stale",
        enters: ["stale"],
        build: (base): PendingHistory => ({
          ...base,
          issued: { targetSeconds: 50, issuedAtMs: 1_000 },
          pendingOffset: 0,
          targetOffset: 0,
          ageMs: RELOAD_STALE_MS,
        }),
      },
    ],
  },
  reached: (h) => {
    const i = pendingInputs(h);
    if (!i.issued || i.pendingSeconds === null) return [];
    if (h.ageMs >= RELOAD_STALE_MS) return ["stale"];
    return Math.abs(i.pendingSeconds - i.issued.targetSeconds) <= DUPLICATE_SECONDS &&
      Math.abs(i.targetSeconds - i.issued.targetSeconds) <= DUPLICATE_SECONDS
      ? ["repeat"]
      : [];
  },
  model: (h) => {
    const i = pendingInputs(h);
    return (
      i.issued !== null &&
      i.pendingSeconds !== null &&
      i.nowMs - i.issued.issuedAtMs < RELOAD_STALE_MS &&
      Math.abs(i.pendingSeconds - i.issued.targetSeconds) <= DUPLICATE_SECONDS &&
      Math.abs(i.targetSeconds - i.issued.targetSeconds) <= DUPLICATE_SECONDS
    );
  },
  driver: (h, observe) => {
    const i = pendingInputs(h);
    observe(
      "repeat",
      attempt(() => roomSeekAlreadyPending(i.issued, i.pendingSeconds, i.targetSeconds, i.nowMs)),
    );
  },
  check: (_h, observations, expected) =>
    differs("repeat", PENDING, observations[0]?.value, expected) ?? pass,
  calibrations: [
    {
      name: "a stale seek still blocks",
      law: PENDING,
      history: { constructed: "stale" },
      corrupt: (trace) => trace.map((o) => ({ ...o, value: true })),
    },
  ],
});
