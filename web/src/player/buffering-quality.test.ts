import { describe, expect, it } from "vitest";
import vectors from "../../../docs/design/schemas/buffering-quality/v1/vectors.json";
import {
  BufferingQualityController,
  type BufferingEvent,
  type BufferingMode,
  type BufferingSummary,
} from "./buffering-quality";

describe("buffering-quality wire vectors", () => {
  for (const vector of vectors.cases)
    it(vector.name, () => {
      const outputs: unknown[] = [];
      const summaries = new Map<string, BufferingSummary>();
      const c = new BufferingQualityController(
        ("mode" in vector ? vector.mode : vectors.defaults.mode) as BufferingMode,
        (output, t) => outputs.push({ t, ...output }),
        0,
        (plan, summary) => summaries.set(plan.adoption_id ?? plan.plan_id, summary),
        undefined,
        // The vectors leave out the player's measurement. A stall before the
        // attempt first plays lowers, and any lowering names its source, only
        // on evidence that the plan's media arrived more slowly than it plays,
        // so every vector has it.
        () => 100,
      );
      // The clock moves one millisecond at a time, so every timer fires at
      // exactly the time it is due.
      let clock = 0;
      const advance = (to: number) => {
        while (clock < to) c.tick(++clock);
      };
      for (const event of vector.events) {
        advance(event.t);
        c.event(event as BufferingEvent, event.t);
      }
      advance(vector.until);
      expect(outputs).toEqual(vector.expect);
      if ("buffering_action" in vector) {
        // Each plan reports when it stops playing; the last one at the end.
        c.stop(vector.until);
        for (const [plan, action] of Object.entries(vector.buffering_action ?? {}))
          expect(summaries.get(plan)?.buffering_action, plan).toBe(action);
      }
    });
});

const plan = {
  plan_id: "p1",
  quality: "auto",
  delivered_kbps: 63000,
  available_qualities: [{ label: "1080p", bitrate_kbps: 10000 }],
};

// C9: the adapter reports a start that showed no frame by its own deadline.
// After `before`, a later plan is adopted at 100 s; after `during`, its start,
// it misses its deadline at 160 s, its media measured at `observed` kbps (null
// for no measurement). A row that lowers names its estimate.
it.each<{
  name: string;
  mode?: BufferingMode;
  quality?: string;
  before?: (c: BufferingQualityController) => void;
  later?: Partial<typeof plan>;
  during?: (c: BufferingQualityController) => void;
  observed?: number | null;
  estimate?: number;
}>([
  { name: "lowers on Auto in the always mode", estimate: 44100 },
  { name: "fails when nothing measured its media", observed: null },
  { name: "fails when its media arrived at its bitrate", observed: 63000 },
  { name: "fails in the ask mode", mode: "ask" },
  { name: "fails for a picked quality", quality: "4k" },
  {
    name: "fails after a Keep answer for the title",
    mode: "ask",
    before: (c) => {
      c.event({ type: "playing" }, 0);
      c.event({ type: "waiting" }, 20000);
      c.tick(26000);
      c.event({ type: "select_keep" }, 27000);
      // The viewer switches to always afterwards.
      c.mode = "always";
    },
  },
  {
    name: "fails while the viewer's pick is pending",
    during: (c) => c.event({ type: "pick_sent" }, 150000),
  },
  {
    name: "lowers again when the lowered plan does not start either",
    before: (c) => expect(c.startDeadlinePassed(60000)).toBe(true),
    later: {
      delivered_kbps: 10000,
      available_qualities: [
        { label: "1080p", bitrate_kbps: 10000 },
        { label: "720p", bitrate_kbps: 4000 },
      ],
    },
    estimate: 7000,
  },
  {
    name: "fails during an outage",
    during: (c) => c.event({ type: "transport_error_start" }, 150000),
  },
  {
    name: "fails when an outage ended 3 s before",
    during: (c) => {
      c.event({ type: "transport_error_start" }, 150000);
      c.event({ type: "transport_error_end" }, 157000);
    },
  },
  {
    name: "lowers when an outage ended 6 s before",
    during: (c) => {
      c.event({ type: "transport_error_start" }, 140000);
      c.event({ type: "transport_error_end" }, 154000);
    },
    estimate: 44100,
  },
])(
  "a start that misses its deadline: $name",
  ({ mode = "always", quality = "auto", before, later, during, observed = 3000, estimate }) => {
    const outputs: unknown[] = [];
    const c = new BufferingQualityController(
      mode,
      (output) => outputs.push(output),
      0,
      undefined,
      undefined,
      () => observed ?? undefined,
    );
    c.event({ type: "plan_adopted", plan: { ...plan, quality } }, 0);
    before?.(c);
    c.event({ type: "plan_adopted", plan: { ...plan, plan_id: "p2", quality, ...later } }, 100000);
    during?.(c);
    outputs.length = 0;
    expect(c.startDeadlinePassed(160000)).toBe(estimate !== undefined);
    expect(outputs).toEqual(
      estimate === undefined
        ? []
        : [
            {
              type: "replan",
              body: {
                operation: "quality_change",
                quality_preference: "auto",
                bandwidth_estimate_kbps: estimate,
                bandwidth_estimate_source: "observed_rebuffer",
              },
            },
          ],
    );
  },
);

// The media may have waited at the server, so the lowering must not teach the
// server a limit. A plan the media element loads itself can never show a slow
// link, and without a limit every later title would start too high and stall.
// toStrictEqual: an absent source, not one sent as undefined.
it.each([
  { name: "without a source when nothing shows a slow link", unmeasurable: false, source: {} },
  {
    name: "with a source when the media element loads the plan itself",
    unmeasurable: true,
    source: { bandwidth_estimate_source: "observed_rebuffer" },
  },
])("a stall after the first play lowers $name", ({ unmeasurable, source }) => {
  const replans: unknown[] = [];
  const c = new BufferingQualityController(
    "always",
    (output) => output.type === "replan" && replans.push(output.body),
    0,
    undefined,
    undefined,
    undefined,
    undefined,
    () => unmeasurable,
  );
  c.event({ type: "plan_adopted", plan }, 0);
  c.event({ type: "playing" }, 0);
  c.event({ type: "waiting" }, 20000);
  c.tick(26000);
  expect(replans).toStrictEqual([
    {
      operation: "quality_change",
      quality_preference: "auto",
      bandwidth_estimate_kbps: 44100,
      ...source,
    },
  ]);
});
