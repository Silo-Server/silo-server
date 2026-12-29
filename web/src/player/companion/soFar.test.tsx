import { QueryClient } from "@tanstack/react-query";
import { fireEvent, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { FILE, LIVE, POST, calls, type Args } from "./recaps.test-support";
import {
  LINES,
  CONTENT,
  CARD,
  deferred,
  event,
  soFar,
  noThread,
  previouslyReady,
  answer,
  noSubtitles,
  serve,
  pointsRead,
  soFarAsks,
  type HarnessProps,
  renderCompanion,
  advance,
  settled,
  SECOND_PAUSE_AT,
  pause,
  resume,
  refused,
  pausedAt,
  justSaid,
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

  // English pictures that cannot be read: the recap in English is given up and the server names the
  // file's Spanish text instead, which nobody has asked it to recap.
  it("asks again when the server turns to another language, and shows that recap", async () => {
    let so_far: unknown = { state: "not_started", language: "en" };
    let previously: unknown = { state: "not_started", language: "en" };
    const unwritten = () => answer(so_far, { previously });
    serve({ base: unwritten, read: unwritten });
    const { client, update } = renderCompanion({ playStarted: true });
    pause(update, 1, 1213, { playStarted: true });
    await advance(2_000);
    await waitFor(() => expect(calls(POST)).toHaveLength(2));
    await settled(client);

    so_far = previously = { state: "not_started", language: "es" };
    await client.invalidateQueries();
    await waitFor(() => expect(calls(POST), "requests after the change").toHaveLength(4));

    so_far = { ...soFar(1200, [event("Marlow left the harbor.")]), language: "es" };
    await client.invalidateQueries();
    expect(await screen.findByText("Marlow left the harbor.")).toBeInTheDocument();
    await settled(client);
    expect(calls(POST), "requests once it is ready").toHaveLength(4);
  });

  it("has a recap translated into the language it was first asked for in", async () => {
    let previously: unknown = { state: "not_started", language: "en" };
    const read = () => answer({ state: "off" }, { previously });
    serve({ base: read, read });
    const { client } = renderCompanion({ playStarted: true });
    await waitFor(() => expect(calls(POST)).toHaveLength(1));

    previously = {
      ...previouslyReady,
      language: "es",
      translation: { state: "not_started", language: "en" },
    };
    await client.invalidateQueries();
    await waitFor(() => expect(calls(POST), "requests with the translation's").toHaveLength(2));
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

  it("keeps the focus on an event that the later point still lists", async () => {
    let reads = 0;
    serve({
      read: () =>
        ++reads === 1
          ? answer(soFar(1050, [event("Marlow left the harbor.")], "preparing", false))
          : answer(
              soFar(1200, [event("Marlow left the harbor."), event("The east side lost.", 900)]),
            ),
    });
    const { update } = renderCompanion();
    pause(update, 1, 1213);
    await advance(2_000);
    fireEvent.click(await screen.findByRole("button", { name: /^So far.*Up to 17:30/ }));
    const row = await screen.findByRole("button", { name: /Marlow left the harbor\./ });
    row.focus();

    await advance(3_000);

    await screen.findByRole("button", { name: /The east side lost\./ });
    expect(row).toHaveFocus();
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
