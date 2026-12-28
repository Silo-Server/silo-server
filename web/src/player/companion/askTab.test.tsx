// The Ask tab in the player: when it is offered, which moment a question is about, and when the
// question and its answer are forgotten. The progress report is the player's own.
import { act, render, renderHook, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { createElement, type ReactNode } from "react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2 } from "@/api/v2/request";
import {
  invalidateAccessDependentState,
  resetWatchCompanionText,
} from "@/components/realtimeCatalogInvalidation";

import { PlayerConfigProvider, type PlayerConfig } from "../context/PlayerConfigContext";
import { useWatchProgress } from "../hooks/useWatchProgress";
import { BackChip } from "./BackChip";
import {
  ASK,
  ATTEMPT,
  CONTENT,
  FILE,
  OPEN_BUTTON,
  READ,
  calls,
  closedRead,
  renderCompanion,
  serve,
} from "./recaps.test-support";

vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: vi.fn(),
}));

const progress = vi.hoisted(() => ({ send: vi.fn() }));
vi.mock("../session-mutations", () => ({
  sendSessionProgress: progress.send,
  observeSessionProgress: () => () => {},
  captureSessionProgress: () => {},
}));

const ASK_TAB = { name: "Ask" };
const FIELD = { name: "Ask about what happened" };
const QUESTION = "Why did Oren lie?";
const ANSWER = /Oren lied to protect Sana/;

/** An answer resting on a line of the file playing and a line of an earlier episode. */
const answered = {
  state: "ready",
  answer: "Oren lied to protect Sana [1]. The council already suspected [2].",
  coverage: { episodes_read: 5, episodes_total: 5, partial: false, playing_subtitles: "ready" },
  sources: [
    {
      n: 1,
      file_id: String(FILE),
      content_id: CONTENT,
      season: 2,
      episode: 6,
      start_seconds: 20,
      text: "Say it was me.",
    },
    {
      n: 2,
      file_id: "48200",
      content_id: "episode:s02e03",
      season: 2,
      episode: 3,
      start_seconds: 90,
      text: "We always knew.",
    },
  ],
};

const preparing = {
  state: "preparing",
  answer: null,
  coverage: { episodes_read: 0, episodes_total: 0, partial: false, playing_subtitles: "preparing" },
  sources: [],
  retry_after_seconds: 5,
};

const config: PlayerConfig = {
  apiBaseUrl: "https://silo.example.test/api/v1",
  getAccessToken: () => "token",
  getProfileId: () => "profile-1",
  getDeviceHeaders: () => ({}),
};
const wrapper = ({ children }: { children: ReactNode }) =>
  createElement(PlayerConfigProvider, { config, children });

/**
 * The player's own progress report, read off a playing video at `position`. The harness's playhead
 * stays at 30, a little behind, as the one on screen does.
 */
function playingAt(position: number, readyState: number = HTMLMediaElement.HAVE_METADATA) {
  const video = document.createElement("video");
  Object.defineProperties(video, {
    readyState: { value: readyState },
    currentTime: { value: position },
    paused: { value: false },
  });
  const { result } = renderHook(() => useWatchProgress("session", { current: video }), {
    wrapper,
  });
  return result.current.reportCurrentProgress;
}

/** A reply the test sends when it chooses. */
function held<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((settle) => {
    resolve = settle;
  });
  return { promise, resolve };
}

type User = ReturnType<typeof userEvent.setup>;

async function openAsk(user: User) {
  await user.click(await screen.findByRole("button", OPEN_BUTTON));
  await user.click(await screen.findByRole("tab", ASK_TAB));
}

async function send(user: User, question = QUESTION) {
  await user.type(screen.getByRole("textbox", FIELD), `${question}{Enter}`);
}

/** The signal of the request at `index`. */
function signalOf(index: number) {
  return calls(ASK)[index]![1].signal!;
}

beforeEach(() => {
  vi.mocked(v2).mockReset();
  progress.send.mockReset();
  progress.send.mockResolvedValue(undefined);
});

afterEach(() => {
  vi.useRealTimers();
  vi.restoreAllMocks();
});

// Until the recap read has answered, the library may be off, and a question about it would be
// refused: the viewer is not offered one.
describe("the Ask tab", () => {
  it("shows only once the read shows the library on", async () => {
    let answer!: (read: unknown) => void;
    const pending = new Promise((resolve) => {
      answer = resolve;
    });
    serve({ ask: true, read: () => pending });
    const user = userEvent.setup();
    renderCompanion();

    await user.click(await screen.findByRole("button", OPEN_BUTTON));
    await waitFor(() => expect(calls(READ).length).toBeGreaterThan(0));

    expect(await screen.findByRole("heading", { name: "Just said" })).toBeInTheDocument();
    expect(
      screen.queryByRole("tab", ASK_TAB),
      "Ask tab while the section read is pending",
    ).toBeNull();

    answer(closedRead);

    expect(await screen.findByRole("tab", ASK_TAB)).toBeInTheDocument();
  });

  it("does not show when the read failed", async () => {
    serve({
      ask: true,
      read: () => {
        throw new Error("read failed");
      },
    });
    const user = userEvent.setup();
    const { client } = renderCompanion();

    await user.click(await screen.findByRole("button", OPEN_BUTTON));
    await waitFor(() => expect(calls(READ).length).toBeGreaterThan(0));
    await waitFor(() => expect(client.isFetching()).toBe(0));

    expect(await screen.findByRole("heading", { name: "Just said" })).toBeInTheDocument();
    expect(screen.queryByRole("tab", ASK_TAB), "Ask tab after the section read failed").toBeNull();
  });

  it("shows once the panel is opened again after a read that failed", async () => {
    let down = true;
    serve({
      ask: true,
      read: () => {
        if (down) throw new Error("read failed");
        return closedRead;
      },
    });
    const user = userEvent.setup();
    const { client } = renderCompanion();
    await user.click(await screen.findByRole("button", OPEN_BUTTON));
    await waitFor(() => expect(calls(READ).length).toBeGreaterThan(0));
    await waitFor(() => expect(client.isFetching()).toBe(0));

    down = false;
    await user.click(screen.getByRole("button", { name: "Close" }));
    await user.click(screen.getByRole("button", OPEN_BUTTON));

    expect(await screen.findByRole("tab", ASK_TAB)).toBeInTheDocument();
  });

  it("does not show when the server does not offer Ask", async () => {
    serve({ ask: false });
    const user = userEvent.setup();
    renderCompanion();

    await user.click(await screen.findByRole("button", OPEN_BUTTON));
    // A recap tab shows the read has answered that the library is on.
    await screen.findByRole("tab", { name: "Previously on" });

    expect(screen.queryByRole("tab", ASK_TAB), "Ask tab when Ask is not offered").toBeNull();
  });
});

describe("a question in the Ask tab", () => {
  it("is about the position the server accepted, and a seek back first sends nothing", async () => {
    serve({ ask: true, answer: () => answered });
    const first = held<void>();
    progress.send.mockReturnValueOnce(first.promise);
    const user = userEvent.setup();
    const props = { reportCurrentProgress: playingAt(30.4) };
    const { update } = renderCompanion(props);
    await openAsk(user);

    await send(user);
    expect(calls(ASK), "question sent before the report was accepted").toHaveLength(0);
    expect(progress.send.mock.calls[0]?.[2]).toEqual({ position: 30.4, is_paused: false });
    await act(async () => first.resolve());

    expect(calls(ASK)[0]?.[1].body, "the moment asked about").toEqual({
      file_id: String(FILE),
      playback_attempt_id: ATTEMPT,
      at_seconds: 30.4,
      question: QUESTION,
    });

    // The viewer seeks back while the next question's report is still out.
    const second = held<void>();
    progress.send.mockReturnValueOnce(second.promise);
    await send(user);
    update({ ...props, currentTime: 20 });
    await act(async () => second.resolve());

    expect(calls(ASK), "question sent after a seek back").toHaveLength(1);
  });

  it("is forgotten at a seek to before its moment", async () => {
    const reply = held<unknown>();
    let asks = 0;
    serve({
      ask: true,
      lines: [{ text: "Before it all.", start_seconds: 12, end_seconds: 14 }],
      answer: () => (asks++ === 0 ? answered : reply.promise),
    });
    const user = userEvent.setup();
    const onReplay = vi.fn();
    const props = { onReplay, reportCurrentProgress: playingAt(30.4) };
    const { update } = renderCompanion(props);
    await openAsk(user);
    await send(user);
    await screen.findByText(ANSWER);

    // A Just said Replay to before the asked moment is the viewer's own seek.
    await user.click(screen.getByRole("tab", { name: "Just said" }));
    await user.click(await screen.findByRole("button", { name: /Before it all/ }));
    expect(onReplay).toHaveBeenCalledWith(11);
    update({ ...props, currentTime: 11 });
    await user.click(screen.getByRole("tab", ASK_TAB));
    expect(screen.queryByText(QUESTION), "question after a Just said Replay before it").toBeNull();

    update({ ...props, currentTime: 30 });
    await send(user);
    await waitFor(() => expect(calls(ASK)).toHaveLength(2));
    update({ ...props, currentTime: 27.4 });

    expect(signalOf(1).aborted, "request after a seek to 3 s before the asked moment").toBe(true);
    expect(screen.queryByText(QUESTION), "question after the same seek").toBeNull();
  });

  it("keeps its answer through a Replay of one of its own lines", async () => {
    serve({ ask: true, answer: () => answered });
    const user = userEvent.setup();
    const onReplay = vi.fn();
    const props = { onReplay, reportCurrentProgress: playingAt(30.4) };
    const { update } = renderCompanion(props);
    await openAsk(user);
    await send(user);

    await user.click(
      await screen.findByRole("button", { name: "Replay from 0:18: “Say it was me.”" }),
    );
    expect(onReplay).toHaveBeenLastCalledWith(18, 20);
    update({ ...props, currentTime: 18 });
    update({ ...props, currentTime: 19.5 });

    expect(screen.queryByText(ANSWER), "answer during Ask's own Replay").not.toBeNull();
    expect(screen.getByText("Answered at 0:30 · replaying 0:20")).toBeInTheDocument();

    await user.click(screen.getByRole("button", { name: "Back to 0:30" }));
    expect(onReplay).toHaveBeenLastCalledWith(30.4);
    update({ ...props, currentTime: 30.4 });

    expect(screen.queryByText(/replaying/), "banner back at the asked moment").toBeNull();
    expect(screen.getByText(ANSWER)).toBeInTheDocument();
  });

  it("is never shown to another profile", async () => {
    const reply = held<unknown>();
    let asks = 0;
    serve({ ask: true, answer: () => (asks++ === 0 ? answered : reply.promise) });
    const user = userEvent.setup();
    const props = { reportCurrentProgress: playingAt(30.4) };
    const { update } = renderCompanion(props);
    await openAsk(user);
    await send(user);
    await screen.findByText(ANSWER);

    update({ ...props, profileId: "profile-2" });
    expect(screen.queryByText(QUESTION), "question shown to another profile").toBeNull();
    expect(screen.queryByText(ANSWER), "answer shown to another profile").toBeNull();

    await send(user);
    await waitFor(() => expect(calls(ASK)).toHaveLength(2));
    update({ ...props, profileId: "profile-3" });
    expect(signalOf(1).aborted, "request left in flight by another profile").toBe(true);
    await act(async () => reply.resolve(answered));

    expect(screen.queryByText(ANSWER), "late reply shown to another profile").toBeNull();
  });

  // The answer may quote an episode the profile may no longer open. A gap in the events
  // connection says nothing about access, so it keeps the paid answer.
  it("is forgotten when the account's access changes, and not at a gap", async () => {
    const reply = held<unknown>();
    let asks = 0;
    serve({ ask: true, answer: () => (asks++ === 0 ? answered : reply.promise) });
    const user = userEvent.setup();
    const { client } = renderCompanion({ reportCurrentProgress: playingAt(30.4) });
    const changeAccess = () =>
      act(async () => invalidateAccessDependentState(client, { allowDashboardRefetch: false }));
    await openAsk(user);
    await send(user);
    await screen.findByText(ANSWER);

    await act(async () => resetWatchCompanionText(client));
    expect(screen.queryByText(ANSWER), "answer after a gap").not.toBeNull();

    await changeAccess();
    await waitFor(() =>
      expect(screen.queryByText(ANSWER), "answer after an access change").toBeNull(),
    );
    expect(screen.queryByText(QUESTION), "question after an access change").toBeNull();

    await send(user);
    await waitFor(() => expect(calls(ASK)).toHaveLength(2));
    await changeAccess();
    await waitFor(() => expect(signalOf(1).aborted, "request left in flight").toBe(true));
    await act(async () => reply.resolve(answered));

    expect(screen.queryByText(ANSWER), "late reply after an access change").toBeNull();
    expect(screen.queryByText(QUESTION), "question in flight at an access change").toBeNull();
    expect(screen.getByRole("textbox", FIELD), "the panel, still usable").toHaveValue("");
    expect(calls(ASK), "a question sent again by itself").toHaveLength(2);
  });

  it("leaves no copy of itself or its answer in the browser", async () => {
    serve({ ask: true, answer: () => answered });
    const stored = vi.spyOn(Storage.prototype, "setItem");
    const pushed = vi.spyOn(window.history, "pushState");
    const replaced = vi.spyOn(window.history, "replaceState");
    const user = userEvent.setup();
    const { client } = renderCompanion({ reportCurrentProgress: playingAt(30.4) });
    await openAsk(user);
    await send(user);
    await screen.findByText(ANSWER);

    const written = JSON.stringify([
      stored.mock.calls,
      pushed.mock.calls,
      replaced.mock.calls,
      window.location.href,
    ]);
    const cached = JSON.stringify([
      client
        .getQueryCache()
        .getAll()
        .map((query) => [query.queryKey, query.state.data]),
      client
        .getMutationCache()
        .getAll()
        .map((mutation) => [mutation.state.variables, mutation.state.data]),
    ]);

    expect(written, "question in storage, the URL or the history").not.toContain("Oren");
    expect(cached, "question or answer in the query cache").not.toContain("Oren");
  });

  it("stops asking again for subtitles being prepared", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    serve({ ask: true, answer: () => preparing });
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const props = { reportCurrentProgress: playingAt(30.4) };
    const { update } = renderCompanion(props);
    await openAsk(user);
    // The video creeps on while a poll waits, less than the 20 seconds that end the polls too.
    let playhead = 30;
    const wait = async () => {
      await act(() => vi.advanceTimersByTimeAsync(2_500));
      update({ ...props, currentTime: (playhead += 0.1) });
      await act(() => vi.advanceTimersByTimeAsync(2_500));
    };
    const stopped = () => screen.queryByText("Subtitles are still being prepared");

    // Forty polls after the question, each about the moment first named.
    await send(user);
    for (let poll = 0; poll < 43; poll++) await wait();
    expect(calls(ASK), "requests after the last poll").toHaveLength(41);
    const moments = calls(ASK).map(([, args]) => args.body?.at_seconds);
    expect(moments, "polls about another moment").toEqual(Array(41).fill(moments[0]));
    expect(stopped()).not.toBeNull();

    // Send again, then play on until the moment is more than 20 s behind.
    update({ reportCurrentProgress: playingAt(playhead), currentTime: playhead });
    await user.click(screen.getByRole("button", { name: "Send question" }));
    await waitFor(() => expect(calls(ASK)).toHaveLength(42));
    update({ ...props, currentTime: playhead + 21 });
    await wait();
    expect(calls(ASK), "polls past the asked moment").toHaveLength(42);
    expect(stopped()).not.toBeNull();

    // Send again, then leave the tab.
    update(props);
    await user.click(screen.getByRole("button", { name: "Send question" }));
    await waitFor(() => expect(calls(ASK)).toHaveLength(43));
    await user.click(screen.getByRole("tab", { name: "Just said" }));
    await wait();
    expect(calls(ASK), "polls with the tab closed").toHaveLength(43);
    await user.click(screen.getByRole("tab", ASK_TAB));
    expect(stopped()).not.toBeNull();
  });

  it("is about no later moment than the line beside Send names", async () => {
    serve({ ask: true, answer: () => answered });
    const user = userEvent.setup();
    const { update } = renderCompanion({ reportCurrentProgress: playingAt(31.5) });
    await openAsk(user);
    const unmatched = () => screen.queryByText(/couldn.t match where you are/);

    // The video runs a little ahead of the playhead on screen, here into the next second.
    await send(user);
    await screen.findByText(ANSWER);
    expect(calls(ASK)[0]?.[1].body?.at_seconds, "moment past the one on screen").toBe(30);

    // A seek back that has not landed: the screen is at its target, the video still far ahead.
    update({ reportCurrentProgress: playingAt(3000) });
    await send(user);
    expect(unmatched(), "notice while the video is ahead of the screen").not.toBeNull();

    // A seek ahead that has not landed: the video is still at the scene the viewer left.
    update({ reportCurrentProgress: playingAt(5) });
    await user.click(screen.getByRole("button", { name: "Send question" }));
    expect(unmatched(), "notice while the video is behind the screen").not.toBeNull();
    expect(calls(ASK), "question sent about the scene the viewer left").toHaveLength(1);

    // The stream being swapped in has no position at all.
    update({ reportCurrentProgress: playingAt(0, HTMLMediaElement.HAVE_NOTHING) });
    await user.click(screen.getByRole("button", { name: "Send question" }));
    expect(unmatched(), "notice while the video has no position").not.toBeNull();
    expect(calls(ASK), "question sent before the video caught up").toHaveLength(1);
  });

  it("is forgotten at any seek of the player's to before its moment, however small", async () => {
    serve({ ask: true, answer: () => answered });
    const user = userEvent.setup();
    const props = { reportCurrentProgress: playingAt(30.4) };
    const { update } = renderCompanion(props);
    await openAsk(user);
    await send(user);
    await screen.findByText(ANSWER);

    // The video settling back by itself is no seek.
    update({ ...props, currentTime: 29.6 });
    expect(screen.queryByText(ANSWER), "answer after the clock settled").not.toBeNull();

    // Ask's own Replay is a seek of the player's too. Half a second further back is the viewer's.
    update(props);
    await user.click(screen.getByRole("button", { name: "Replay from 0:18: “Say it was me.”" }));
    update({ ...props, currentTime: 18, seek: { to: 18 } });
    expect(screen.queryByText(ANSWER), "answer during Ask's own Replay").not.toBeNull();
    update({ ...props, currentTime: 17.5, seek: { to: 17.5 } });
    expect(screen.queryByText(QUESTION), "question after a seek before the replay").toBeNull();

    // A seek of half a second while the next question's report is out.
    const report = held<void>();
    progress.send.mockReturnValueOnce(report.promise);
    update(props);
    await send(user);
    update({ ...props, currentTime: 29.5, seek: { to: 29.5 } });
    await act(async () => report.resolve());
    expect(calls(ASK), "question sent after a small seek back").toHaveLength(1);
  });

  it("is forgotten once small moves back add up", async () => {
    serve({ ask: true, answer: () => answered });
    const user = userEvent.setup();
    const props = { reportCurrentProgress: playingAt(30.4) };
    const { update } = renderCompanion(props);
    await openAsk(user);
    await send(user);
    await screen.findByText(ANSWER);

    // A Watch Party host steps back, which is no seek of this player's.
    update({ ...props, currentTime: 29.4 });
    expect(screen.queryByText(ANSWER), "answer after a small move back").not.toBeNull();
    update({ ...props, currentTime: 28.8 });
    expect(screen.queryByText(ANSWER), "answer after a second one").toBeNull();
  });

  it("reads the poll already out when polling stops, and starts no other", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    // Two questions: each one's first reply, then its poll's. A first reply is resolved inside act,
    // so the poll's timer is set before the clock moves.
    const first = held<unknown>();
    const paid = held<unknown>();
    const second = held<unknown>();
    const unready = held<unknown>();
    const replies = [first.promise, paid.promise, second.promise, unready.promise];
    serve({ ask: true, answer: () => replies.shift() });
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const props = { reportCurrentProgress: playingAt(30.4) };
    const { update } = renderCompanion(props);
    await openAsk(user);
    const stopped = () => screen.queryByText("Subtitles are still being prepared");
    const nextPoll = () => act(() => vi.advanceTimersByTimeAsync(5_000));

    // The tab closes while a poll is out, and that poll brings the answer.
    await send(user);
    await act(async () => first.resolve(preparing));
    await nextPoll();
    expect(calls(ASK), "no poll out").toHaveLength(2);
    await user.click(screen.getByRole("tab", { name: "Just said" }));
    await user.click(screen.getByRole("tab", ASK_TAB));
    expect(stopped(), "stopped while a poll is out").toBeNull();
    await act(async () => paid.resolve(answered));
    expect(screen.queryByText(ANSWER), "answer of the poll that was out").not.toBeNull();

    // The moment lapses while a poll is out, and its reply is still preparing.
    await send(user);
    await act(async () => second.resolve(preparing));
    await nextPoll();
    expect(calls(ASK), "no poll out").toHaveLength(4);
    update({ ...props, currentTime: 51 });
    expect(stopped(), "stopped while a poll is out").toBeNull();
    await act(async () => unready.resolve(preparing));
    expect(stopped()).not.toBeNull();
    await nextPoll();
    expect(calls(ASK), "poll started after polling stopped").toHaveLength(4);
  });

  // The way back names the part the question was asked in, not the part the line played.
  it("leaves a way back to its own part after a line of an earlier part plays", async () => {
    const source = {
      n: 2,
      file_id: "48200",
      content_id: CONTENT,
      part: 1,
      start_seconds: 90,
      text: "We always knew.",
    };
    serve({ ask: true, answer: () => ({ ...answered, sources: [answered.sources[0], source] }) });
    const onStartPlayback = vi.fn();
    const user = userEvent.setup();
    renderCompanion({
      place: { part: 2 },
      onStartPlayback,
      reportCurrentProgress: playingAt(30.4),
    });
    await openAsk(user);
    await send(user);

    await user.click(
      await screen.findByRole("button", { name: "Play Part 1 from 1:28: “We always knew.”" }),
    );
    render(
      <BackChip
        target={onStartPlayback.mock.calls[0]![0].returnTarget}
        onStart={() => {}}
        onDismiss={() => {}}
      />,
    );

    expect(
      screen.getByRole("button", { name: /^Back to/ }).textContent,
      "the part the Back chip names",
    ).toBe("Back to Part 2 · 0:30");
  });

  // A Watch Party room has the player's seek rights beside it: the host may seek, a guest may not.
  it.each([
    ["host", true],
    ["guest", false],
  ])("offers the %s no Play on an earlier episode's line", async (who, canReplay) => {
    serve({ ask: true, answer: () => answered });
    const user = userEvent.setup();
    renderCompanion({
      canReplay,
      inRoom: true,
      onStartPlayback: vi.fn(),
      reportCurrentProgress: playingAt(30.4),
    });
    await openAsk(user);
    await send(user);

    expect(await screen.findByText("We always knew.")).toBeInTheDocument();
    expect(
      screen.queryByRole("button", { name: /We always knew/ }),
      `Play on an earlier line for the ${who}`,
    ).toBeNull();
    expect(screen.queryByRole("button", { name: /Say it was me/ }) !== null).toBe(canReplay);
  });
});
