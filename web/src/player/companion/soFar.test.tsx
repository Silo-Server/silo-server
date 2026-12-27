import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { V2ProblemError } from "@/api/v2/request";

import {
  FILE,
  LIVE,
  OPEN_BUTTON,
  POST,
  READ,
  calls,
  notAPremiere,
  type Args,
} from "./recaps.test-support";
import { useCompanion } from "./useCompanion";
import type { PlayerSeek } from "./useAsk";
import type { PauseReceipt } from "./usePlayStarted";

const mocks = vi.hoisted(() => ({
  v2: vi.fn<(operation: string, args: Args) => Promise<unknown>>(),
}));

vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
}));

const CAPABILITY = "GET /api/v2/capabilities/watch-companion";
const LINES = "GET /api/v2/watch/{id}/dialogue/lines";

const CONTENT = "episode:s12e10";
const CARD = { name: "Catch me up" };

/** A promise the test settles by hand, so a reply can arrive late. */
function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

const line = (text: string, start: number) => ({ text, start_seconds: start });
const event = (text: string, start = 250) => ({ text, line: line("Cut the rope.", start) });
const soFar = (
  upTo: number,
  events: ReturnType<typeof event>[],
  state = "ready",
  exact = state === "ready",
) => ({ state, up_to_seconds: upTo, exact, events });

const noThread = { state: "empty", reason: "nothing_earlier" };
const episodeRef = (number: number) => ({ id: `episode:s12e${number}`, season: 12, number });
const previouslyReady = {
  state: "ready",
  bullets: [
    { text: "Ines was put ashore.", episode: episodeRef(4), line: line("Hand in your keys.", 90) },
    { text: "The south crew won.", episode: episodeRef(9), line: line("South takes it.", 30) },
  ],
};

/** What the read answers for a point: the sections of an episode that is not a premiere. */
const answer = (so_far?: unknown, over: Record<string, unknown> = {}) => ({
  previously: noThread,
  last_season: notAPremiere,
  chip_hidden: true,
  earlier_available: false,
  ...(so_far === undefined ? {} : { so_far }),
  ...over,
});

const justSaid = {
  state: "ready",
  fallback: false,
  language: "en",
  lines: [{ text: "The tide turns soon, cast off!", start_seconds: 1210, end_seconds: 1212 }],
};
const noSubtitles = { state: "no_subtitles", fallback: false, language: "", lines: [] };

interface Server {
  /** The read of the file's sections, which the start chip makes and which says whether the library is on. */
  base?: () => unknown;
  /** The read for a paused point. */
  read?: (query: Record<string, unknown>) => unknown;
  /** The answer to a request for a recap. */
  post?: (body: Record<string, unknown>) => unknown;
  lines?: () => unknown;
  recaps?: boolean;
}

function serve({
  base = () => answer(),
  read = () => answer(soFar(1200, [event("Marlow left the harbor.")])),
  post = () => ({ state: "preparing" }),
  lines = () => justSaid,
  recaps = true,
}: Server = {}) {
  mocks.v2.mockImplementation(async (operation, args) => {
    switch (operation) {
      case CAPABILITY:
        return { state: "available", allowed: true, just_said: true, recaps, revision: "r1" };
      case READ: {
        const query = args.query ?? {};
        // The start chip reads the sections of the file with no point; only a point asks for So far.
        return query.at === undefined ? base() : read(query);
      }
      case POST:
        return post(args.body ?? {});
      case LINES:
        return lines();
      default:
        throw new Error(`unexpected request ${operation}`);
    }
  });
}

/** The points the So far read was asked for, in order. */
function pointsRead() {
  return calls(READ)
    .map(([, args]) => args.query?.at)
    .filter((at) => at !== undefined);
}

/** The requests for So far. */
function soFarAsks() {
  return calls(POST).filter(([, args]) => args.body?.kind === "so_far");
}

interface HarnessProps {
  paused?: boolean;
  /** The number of the pause the player began last, as the player gives it before the pause's report is sent. */
  pauseId?: number;
  receipt?: PauseReceipt | null;
  currentTime?: number;
  canReplay?: boolean;
  splitFilm?: boolean;
  /** True once the server accepted the first report of play: the start of play then asks. */
  playStarted?: boolean;
  /** The last seek the player started. */
  seek?: PlayerSeek | null;
  /** False while the player is minimized. */
  enabled?: boolean;
}

function Harness({
  paused = false,
  pauseId = 0,
  receipt = null,
  currentTime = 1213,
  canReplay = true,
  splitFilm = false,
  playStarted = false,
  seek = null,
  enabled = true,
  onReplay,
}: HarnessProps & { onReplay: (seconds: number) => void }) {
  const companion = useCompanion({
    contentId: CONTENT,
    fileId: FILE,
    currentTime,
    subtitleLanguage: "en",
    canReplay,
    onReplay,
    seek,
    enabled,
    ...LIVE,
    playStarted,
    paused,
    pauseId,
    pauseReceipt: receipt,
    splitFilm,
  });
  return (
    <>
      {companion.button}
      {companion.chip}
      {companion.panel}
      {companion.card}
    </>
  );
}

function renderCompanion(
  props: HarnessProps = {},
  client = new QueryClient({ defaultOptions: { queries: { retry: false } } }),
) {
  const onReplay = vi.fn();
  const ui = (next: HarnessProps) => (
    <QueryClientProvider client={client}>
      <Harness {...next} onReplay={onReplay} />
    </QueryClientProvider>
  );
  const rendered = render(ui(props));
  return {
    client,
    onReplay,
    unmount: rendered.unmount,
    update: (next: HarnessProps) => rendered.rerender(ui(next)),
  };
}

/** Lets the fake clock run, and with it the replies and the renders they cause. */
const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

/** Waits until every read is answered and drawn, so a thing still missing is not one still to come. */
async function settled(client: QueryClient) {
  await waitFor(() => expect(client.isFetching()).toBe(0));
  await advance(0);
}

const SECOND_PAUSE_AT = 1813;
/** The props of a player that is paused in pause number `pauseId`, whose own report the server accepted at `position`. */
const pausedAt = (pauseId: number, position: number): HarnessProps => ({
  paused: true,
  pauseId,
  receipt: { pauseId, position },
});

/**
 * The viewer pauses at `position`: the player numbers the pause and the video
 * stops, and a moment later the server accepts the report of that pause.
 */
function pause(
  update: (props: HarnessProps) => void,
  pauseId: number,
  position: number,
  extra: HarnessProps = {},
) {
  update({ paused: true, pauseId, receipt: null, ...extra });
  update({ ...pausedAt(pauseId, position), ...extra });
}

/** The viewer plays on: the video runs and the report of the pause is no longer the last. */
const resume = (update: (props: HarnessProps) => void, pauseId: number) =>
  update({ paused: false, pauseId, receipt: null });

const refused = (status: number) =>
  new V2ProblemError(POST, {
    type: `https://siloserver.org/docs/api/v2/problems/status_${status}`,
    title: "Refused",
    status,
    detail: "Refused.",
  } as never);

beforeEach(() => {
  mocks.v2.mockReset();
  vi.useFakeTimers({ shouldAdvanceTime: true });
});

afterEach(() => {
  vi.useRealTimers();
});

describe("pause card timing", () => {
  it("appears after two seconds of pause", async () => {
    serve();
    const { client, update } = renderCompanion();

    pause(update, 1, 1213);
    await advance(1_900);
    await settled(client);
    expect(screen.queryByRole("region", CARD), "the card before two seconds of pause").toBeNull();
    expect(pointsRead(), "reads before two seconds of pause").toHaveLength(0);

    await advance(100);

    expect(await screen.findByRole("region", CARD)).toBeInTheDocument();
  });

  it("is for a pause at 2:00 or later", async () => {
    serve();
    const { client, update } = renderCompanion();

    pause(update, 1, 119);
    await advance(2_000);
    await settled(client);
    expect(screen.queryByRole("region", CARD), "the card at 1:59").toBeNull();
    expect(pointsRead(), "reads for a pause before 2:00").toHaveLength(0);
    expect(soFarAsks(), "requests for a pause before 2:00").toHaveLength(0);

    resume(update, 1);
    pause(update, 2, 120);
    await advance(2_000);

    expect(await screen.findByRole("region", CARD)).toBeInTheDocument();
  });

  it("waits for the report of its own pause", async () => {
    serve();
    const { client, update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await screen.findByRole("region", CARD);
    // The viewer plays on and pauses again; the accepted report is still the first pause's.
    resume(update, 1);
    update({ paused: true, pauseId: 2, receipt: { pauseId: 1, position: 1213 } });

    await advance(2_000);
    await settled(client);

    expect(screen.queryByRole("region", CARD), "the card before its own pause's report").toBeNull();
  });

  // The first pause's report is still on its way when the viewer plays on, seeks
  // and pauses again, so the server accepts it while the second pause waits.
  it("takes the second pause's point from its own report when the first pause's report arrives late", async () => {
    serve();
    const { client, update } = renderCompanion();
    update({ paused: true, pauseId: 1, receipt: null });
    resume(update, 1);
    update({ paused: true, pauseId: 2, receipt: null, currentTime: SECOND_PAUSE_AT });
    update({
      paused: true,
      pauseId: 2,
      receipt: { pauseId: 1, position: 1213 },
      currentTime: SECOND_PAUSE_AT,
    });
    await advance(2_000);
    await settled(client);
    expect(pointsRead(), "points read for the report of the first pause").toHaveLength(0);
    expect(screen.queryByRole("region", CARD), "the card for the first pause's report").toBeNull();

    update({ ...pausedAt(2, SECOND_PAUSE_AT), currentTime: SECOND_PAUSE_AT });

    await waitFor(() => expect(pointsRead()).toEqual([String(SECOND_PAUSE_AT)]));
    expect(await screen.findByRole("region", CARD)).toBeInTheDocument();
  });

  it("is gone once play resumes", async () => {
    serve();
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await screen.findByRole("region", CARD);

    resume(update, 1);

    expect(screen.queryByRole("region", CARD), "the card after play").toBeNull();
  });
});

describe("request for So far", () => {
  it("names the attempt, the file and the paused point", async () => {
    serve({ read: () => answer({ state: "not_started" }) });
    const { update } = renderCompanion();

    pause(update, 1, 1213);
    await advance(2_000);
    await waitFor(() => expect(soFarAsks()).toHaveLength(1));

    expect(soFarAsks()[0]?.[1], "the request a pause sends").toEqual({
      path: { id: CONTENT },
      body: {
        file_id: String(FILE),
        kind: "so_far",
        playback_attempt_id: LIVE.attemptId,
        app_language: "en",
        at_seconds: 1213,
      },
    });
  });

  it("is sent once for a point, whatever the read says next", async () => {
    // The read keeps saying nothing is stored, as it can when the write was lost.
    serve({ read: () => answer({ state: "not_started" }) });
    const { client, update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await waitFor(() => expect(soFarAsks().length).toBeGreaterThan(0));

    // Pausing again inside the same 30 seconds is the same point.
    resume(update, 1);
    pause(update, 2, 1219);
    await advance(2_000);
    await waitFor(() => expect(pointsRead()).toContain("1219"));
    await settled(client);

    expect(soFarAsks(), "requests after the pause was repeated").toHaveLength(1);
  });

  it("shows its events after a second pause in the same 30 seconds while it was out", async () => {
    let stored: unknown = { state: "not_started" };
    const reply = deferred<unknown>();
    serve({ read: () => answer(stored), post: () => reply.promise });
    const { client, update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await waitFor(() => expect(soFarAsks()).toHaveLength(1));
    resume(update, 1);
    pause(update, 2, 1219);
    await advance(2_000);
    await waitFor(() => expect(pointsRead()).toContain("1219"));
    await settled(client);

    stored = soFar(1200, [event("Marlow left the harbor.")]);
    reply.resolve({ state: "ready" });

    expect(await screen.findByText("Marlow left the harbor.")).toBeInTheDocument();
  });

  it("is not sent again after a refusal, and its row is left out", async () => {
    serve({
      read: () => answer({ state: "not_started" }),
      post: () => {
        throw refused(422);
      },
      lines: () => noSubtitles,
    });
    const { client, update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await waitFor(() => expect(soFarAsks()).toHaveLength(1));

    await advance(10_000);
    await settled(client);

    expect(soFarAsks(), "requests sent after a refusal").toHaveLength(1);
    expect(screen.queryByRole("region", CARD), "the card after a refusal").toBeNull();
  });

  // A node that stops takes its writer with it: the read says `not_started` again. The request is
  // not sent twice for one attempt, so the recap must read as failed, not as being written.
  it("reads as failed, at the start of play and in So far, when its writer is lost", async () => {
    const unwritten = () =>
      answer({ state: "not_started" }, { previously: { state: "not_started" } });
    serve({ base: unwritten, read: unwritten });
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    const { client, update } = renderCompanion({ playStarted: true });
    pause(update, 1, 1213, { playStarted: true });
    await advance(2_000);
    await waitFor(() => expect(calls(POST)).toHaveLength(2));
    await settled(client);
    await user.click(screen.getByRole("button", { name: "Open Watch Companion" }));
    const failed = "Couldn’t write a recap. Try again later.";

    await user.click(await screen.findByRole("tab", { name: "So far" }));
    await settled(client);
    expect(screen.queryByText(failed), "So far with its writer lost").not.toBeNull();

    await user.click(screen.getByRole("tab", { name: "Previously on" }));
    await settled(client);
    expect(screen.queryByText(failed), "Previously on with its writer lost").not.toBeNull();
    expect(calls(POST), "requests for one attempt").toHaveLength(2);
  });

  it("asks nothing and reads nothing for So far when the server writes no recaps", async () => {
    serve({ recaps: false });
    const { client, update } = renderCompanion();

    pause(update, 1, 1213);
    await advance(2_000);
    await screen.findByRole("button", { name: /^Just said/ });
    await settled(client);

    expect(
      screen.queryByRole("button", { name: /^So far/ }),
      "a So far row without recaps",
    ).toBeNull();
    expect(pointsRead(), "reads for So far without recaps").toHaveLength(0);
    expect(soFarAsks(), "requests without recaps").toHaveLength(0);
  });
});

// The cache keeps a point's answer after the library goes off, and a pause at the same second finds it.
describe("a library that went off since an earlier visit", () => {
  it("asks for nothing and draws nothing from the point's cached answer", async () => {
    // The earlier visit: the library is on, and the point was found not stored and asked for.
    const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    serve({ read: () => answer({ state: "not_started" }) });
    const earlier = renderCompanion({}, client);
    pause(earlier.update, 1, 1213);
    await advance(2_000);
    await waitFor(() => expect(soFarAsks()).toHaveLength(1));
    await settled(client);
    earlier.unmount();
    const asks = soFarAsks().length;

    // An admin turns the library off; the cache still holds the point's answer.
    const off = { previously: { state: "off" }, last_season: { state: "off" } };
    serve({ base: () => answer(undefined, off), read: () => answer({ state: "not_started" }) });
    const { update } = renderCompanion({}, client);
    await settled(client);

    pause(update, 1, 1213);
    await advance(2_000);
    await settled(client);

    expect(soFarAsks(), "requests for So far after the library went off").toHaveLength(asks);
    expect(
      screen.queryByRole("button", { name: /^So far/ }),
      "a So far row from the cached point after the library went off",
    ).toBeNull();
  });
});

describe("So far on the pause card", () => {
  it("shows the nearest stored point at once, before the exact one is written", async () => {
    const asked = deferred<unknown>();
    serve({
      read: () => answer(soFar(1050, [event("Marlow left the harbor.")], "not_started", false)),
      post: () => asked.promise,
    });
    const { update } = renderCompanion();

    pause(update, 1, 1213);
    await advance(2_000);

    expect(
      await screen.findByRole("button", {
        name: /^So far.*Up to 17:30.*Marlow left the harbor\./,
      }),
    ).toBeInTheDocument();
    expect(soFarAsks()).toHaveLength(1);
  });

  it("shows Writing only while nothing is stored", async () => {
    serve({
      read: () => answer({ state: "not_started" }),
      post: () => deferred<unknown>().promise,
    });
    const { update } = renderCompanion();

    pause(update, 1, 1213);
    await advance(2_000);

    expect(await screen.findByRole("button", { name: /^So far.*Writing/ })).toHaveAttribute(
      "aria-busy",
      "true",
    );
  });

  it("replaces the nearest point with the exact one once the request is answered", async () => {
    let reads = 0;
    serve({
      read: () =>
        ++reads === 1
          ? answer(soFar(1050, [event("Marlow left the harbor.")], "not_started", false))
          : answer(soFar(1200, [event("The east side lost.")])),
    });
    const { update } = renderCompanion();

    pause(update, 1, 1213);
    await advance(2_000);

    expect(
      await screen.findByRole("button", { name: /^So far.*Up to 20:00.*The east side lost\./ }),
    ).toBeInTheDocument();
    expect(
      screen.queryByText("Marlow left the harbor."),
      "the nearest point after the exact one",
    ).toBeNull();
  });

  it("is read again while the exact point is being written", async () => {
    let reads = 0;
    serve({
      read: () =>
        ++reads === 1
          ? answer(soFar(1050, [event("Marlow left the harbor.")], "preparing", false))
          : answer(soFar(1200, [event("The east side lost.")])),
    });
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await screen.findByRole("button", { name: /^So far.*Up to 17:30/ });

    await advance(3_000);

    expect(
      await screen.findByRole("button", { name: /^So far.*Up to 20:00.*The east side lost\./ }),
    ).toBeInTheDocument();
  });

  it("keeps its list when a line is replayed and the playhead comes back", async () => {
    const asked = deferred<unknown>();
    serve({
      read: () => answer(soFar(1050, [event("Marlow left the harbor.")], "not_started", false)),
      post: () => asked.promise,
    });
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    const { update, onReplay } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await user.click(await screen.findByRole("button", { name: /^So far/ }));
    await user.click(
      await screen.findByRole("button", { name: "Jump to 4:10: Marlow left the harbor." }),
    );
    expect(onReplay).toHaveBeenCalledWith(250);

    // The player now plays from 4:10 and reports it, paused, as it does every ten seconds.
    update({ ...pausedAt(1, 250), currentTime: 250, seek: { to: 250, replay: true } });
    await advance(3_000);
    update({ ...pausedAt(1, 1213), currentTime: 1213 });
    // The answer to the request for the pause arrives late.
    asked.resolve({ state: "preparing" });
    await advance(0);

    expect(soFarAsks(), "requests after a line was replayed").toHaveLength(1);
    expect(new Set(pointsRead()), "the points read after a line was replayed").toEqual(
      new Set(["1213"]),
    );
    expect(screen.getByText("Marlow left the harbor.")).toBeInTheDocument();
  });

  it("drops a reply that arrives after the viewer paused somewhere else", async () => {
    const lateRead = deferred<unknown>();
    serve({
      read: (query) =>
        query.at === "1213"
          ? lateRead.promise
          : answer(soFar(1800, [event("Oren packed the maps.")])),
    });
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    resume(update, 1);
    pause(update, 2, SECOND_PAUSE_AT);
    await advance(2_000);
    await screen.findByRole("button", { name: /^So far.*Up to 30:00.*Oren packed the maps\./ });

    lateRead.resolve(answer(soFar(1200, [event("The east side lost.")])));
    await advance(0);

    expect(screen.queryByText("The east side lost."), "the reply for the earlier pause").toBeNull();
    expect(screen.getByRole("button", { name: /^So far.*Up to 30:00/ })).toBeInTheDocument();
  });

  it("starts no read for the new point from the answer to the earlier one", async () => {
    const asked = deferred<unknown>();
    serve({
      read: (query) =>
        query.at === "1213"
          ? answer({ state: "not_started" })
          : answer(soFar(1800, [event("Oren packed the maps.")])),
      post: () => asked.promise,
    });
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    await waitFor(() => expect(soFarAsks()).toHaveLength(1));
    resume(update, 1);
    pause(update, 2, SECOND_PAUSE_AT);
    await advance(2_000);
    await screen.findByRole("button", { name: /^So far.*Up to 30:00/ });

    asked.resolve({ state: "preparing" });
    await advance(0);

    expect(
      pointsRead().filter((at) => at === String(SECOND_PAUSE_AT)),
      "reads of the new point after the answer for the old one",
    ).toHaveLength(1);
  });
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
    const { update } = renderCompanion({ canReplay });
    pause(update, 1, 1213, { canReplay });
    await advance(2_000);
    await user.click(await screen.findByRole("button", { name: /^So far/ }));
    await screen.findByText("Marlow left the harbor.");

    // The room moves the playhead; this player started no seek.
    update({ paused: false, pauseId: 1, currentTime: 180, canReplay });

    await waitFor(() => expect(screen.queryByText("Marlow left the harbor.")).toBeNull());
    await user.click(screen.getByRole("tab", { name: "Just said" }));
    await waitFor(() => expect(calls(LINES).at(-1)?.[1].query?.at).toBe(180));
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

describe("rows of the pause card", () => {
  it("leaves out the card when no row has anything to show", async () => {
    serve({ read: () => answer({ state: "off" }), lines: () => noSubtitles });
    const { client, update } = renderCompanion();

    pause(update, 1, 1213);
    await advance(2_000);
    await waitFor(() => expect(calls(LINES)).toHaveLength(1));
    await settled(client);

    expect(screen.queryByRole("region", CARD), "the card with no row to show").toBeNull();
  });

  it("leaves out Just said when there are no lines", async () => {
    serve({
      read: () => answer(soFar(1200, [event("Marlow left the harbor.")])),
      lines: () => ({ ...justSaid, lines: [] }),
    });
    const { client, update } = renderCompanion();

    pause(update, 1, 1213);
    await advance(2_000);
    await screen.findByRole("button", { name: /^So far/ });
    await waitFor(() => expect(calls(LINES)).toHaveLength(1));
    await settled(client);

    expect(
      screen.queryByRole("button", { name: /^Just said/ }),
      "a Just said row without lines",
    ).toBeNull();
  });

  it("names the episodes of Previously on and opens the panel on its tab", async () => {
    serve({
      read: () =>
        answer(soFar(1200, [event("Marlow left the harbor.")]), { previously: previouslyReady }),
    });
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);

    await user.click(
      await screen.findByRole("button", { name: /^Previously on.*E4.E9.*Ines was put ashore\./ }),
    );

    expect(await screen.findByRole("heading", { name: "Previously on" })).toBeInTheDocument();
  });

  it("shows only the size of last season at a premiere, never its text", async () => {
    serve({
      read: () =>
        answer(soFar(1200, [event("Eight crews arrived.")]), {
          previously: noThread,
          // A server that sent the group's text unasked still shows none of it on the card.
          last_season: {
            state: "ready",
            range: { season: 11, first_episode: 9, last_episode: 11 },
            bullets: [{ text: "The last race shocked everyone." }],
          },
        }),
    });
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);

    expect(
      await screen.findByRole("button", {
        name: /^Season 11 recap.*Last 3 episodes · Open to view/,
      }),
    ).toBeInTheDocument();
    expect(
      screen.queryByText("The last race shocked everyone."),
      "the closed group's text",
    ).toBeNull();
  });

  it("reads Just said at the paused point when it opens the panel after the playhead moved", async () => {
    serve();
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    const row = await screen.findByRole("button", { name: /^Just said/ });
    update({ ...pausedAt(1, 1290), currentTime: 1290 });

    await user.click(row);
    await screen.findByRole("heading", { name: "Just said" });

    expect(
      new Set(calls(LINES).map(([, args]) => args.query?.at)),
      "the points the lines were read at",
    ).toEqual(new Set([1213]));
  });
});

describe("So far tab", () => {
  const open = async (user: ReturnType<typeof userEvent.setup>, props: HarnessProps = {}) => {
    const rendered = renderCompanion(props);
    pause(rendered.update, 1, 1213, props);
    await advance(2_000);
    await user.click(await screen.findByRole("button", { name: /^So far/ }));
    return rendered;
  };

  it("seeks to the line of the event a viewer taps", async () => {
    serve();
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    const { onReplay } = await open(user);

    await user.click(
      await screen.findByRole("button", { name: "Jump to 4:10: Marlow left the harbor." }),
    );

    expect(onReplay.mock.calls, "the positions tapping an event seeks to").toEqual([[250]]);
  });

  it("shows a Watch Party guest the events as text, with no seeking", async () => {
    serve();
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    await open(user, { canReplay: false });

    await screen.findByText("Marlow left the harbor.");

    expect(
      screen.queryByRole("button", { name: /^Jump to/ }),
      "a seek button for a guest",
    ).toBeNull();
    expect(screen.getByText("Only the host can seek in a Watch Party.")).toBeInTheDocument();
  });

  // The nearest stored point stands in at once; the notice says the exact one is still coming.
  it("says it is writing the exact point under the events of an earlier point", async () => {
    serve({
      read: () => answer(soFar(1050, [event("Marlow left the harbor.")], "not_started", false)),
      post: () => deferred<unknown>().promise,
    });
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    await open(user);

    expect(await screen.findByText("Marlow left the harbor.")).toBeInTheDocument();
    expect(await screen.findByText("Writing up to 20:00…")).toBeInTheDocument();
  });

  // A film split across files has one list per file: the label says so.
  it("labels the list of a film split across files as this part", async () => {
    serve({
      read: () =>
        answer(soFar(1200, [event("Marlow left the harbor.")]), {
          previously: { state: "empty", reason: "not_an_episode" },
        }),
    });
    const user = userEvent.setup({ advanceTimers: (ms) => vi.advanceTimersByTime(ms) });
    await open(user, { splitFilm: true });

    expect(await screen.findByText("This part · Up to 20:00")).toBeInTheDocument();
  });
});
