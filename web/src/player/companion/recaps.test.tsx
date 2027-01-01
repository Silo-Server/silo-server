import { act, fireEvent, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { setAccessToken, setProfileId } from "@/api/client";
import { V2ProblemError } from "@/api/v2/request";

import {
  ATTEMPT,
  CHIP,
  CHIP_SELECTOR,
  CONTENT,
  EARLIER,
  FILE,
  OPEN_BUTTON,
  POST,
  READ,
  asked,
  bullet,
  calls,
  closedRead,
  episode,
  lastSeasonRange,
  notAPremiere,
  openPreviously,
  previouslyAsks,
  previouslyReady,
  readAnswered,
  renderCompanion,
  serve,
  type Args,
} from "./recaps.test-support";
import { requestRecap } from "./useWatchCompanion";

const mocks = vi.hoisted(() => ({
  v2: vi.fn<(operation: string, args: Args) => Promise<unknown>>(),
}));

vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
}));

beforeEach(() => {
  mocks.v2.mockReset();
});

describe("start chip", () => {
  it("names the episodes it recaps and opens the recap on Previously on", async () => {
    serve();
    const user = userEvent.setup();
    renderCompanion();

    await user.click(
      await screen.findByRole("button", {
        name: "Previously on: Season 2, Episodes 3 to 5. Opens the recap.",
      }),
    );

    expect(await screen.findByRole("heading", { name: "Previously on" })).toBeInTheDocument();
    expect(await screen.findByText("Mara found the letter.")).toBeInTheDocument();
  });

  it("gives way once the control-bar button opens the panel", async () => {
    serve();
    const user = userEvent.setup();
    renderCompanion();
    await screen.findByRole("button", { name: CHIP });

    await user.click(screen.getByRole("button", OPEN_BUTTON));

    expect(
      screen.queryByRole("button", { name: CHIP }),
      "the chip while the panel is open",
    ).toBeNull();
  });

  it("stays away when the server hides it", async () => {
    serve({ read: () => ({ ...closedRead, chip_hidden: true }) });
    renderCompanion();
    await readAnswered();

    expect(screen.queryByRole("button", { name: CHIP }), "the chip the server hid").toBeNull();
  });

  it("waits for the first accepted report of play", async () => {
    serve();
    const { update } = renderCompanion({ playStarted: false });
    await readAnswered();
    expect(screen.queryByRole("button", { name: CHIP }), "the chip before play started").toBeNull();

    update({ playStarted: true });

    expect(await screen.findByRole("button", { name: CHIP })).toBeInTheDocument();
  });

  it("goes after the first three minutes", async () => {
    serve();
    const { update } = renderCompanion({ currentTime: 180 });
    await readAnswered();
    expect(screen.queryByRole("button", { name: CHIP }), "the chip at three minutes").toBeNull();

    update({ currentTime: 179 });

    expect(await screen.findByRole("button", { name: CHIP })).toBeInTheDocument();
  });

  it("gives way to a skip pill or another overlay", async () => {
    serve();
    const { update } = renderCompanion({ overlayShowing: true });
    await readAnswered();
    expect(
      screen.queryByRole("button", { name: CHIP }),
      "the chip while an overlay shows",
    ).toBeNull();

    update({ overlayShowing: false });

    expect(await screen.findByRole("button", { name: CHIP })).toBeInTheDocument();
  });

  // A hidden chip left in the page keeps keyboard focus and a screen reader's place.
  it("is removed from the page, not hidden, when it gives way", async () => {
    serve();
    const { container, update } = renderCompanion();
    (await screen.findByRole("button", { name: CHIP })).focus();

    update({ overlayShowing: true });

    expect(
      container.querySelector(CHIP_SELECTOR),
      "the chip's markup while an overlay shows",
    ).toBeNull();
    expect(document.activeElement, "focus after the chip gave way").toBe(document.body);
  });
});

describe("recap request at the start of play", () => {
  const notStarted = { state: "not_started" };

  it("is sent once play has started, naming the file, the recap and the attempt", async () => {
    serve({ read: () => ({ ...closedRead, previously: notStarted }) });
    const { update } = renderCompanion({ playStarted: false });
    await readAnswered();
    update({ playStarted: false });
    expect(calls(POST), "requests before play started").toHaveLength(0);

    update({ playStarted: true });
    await waitFor(() => expect(previouslyAsks()).toHaveLength(1));

    expect(previouslyAsks()[0]?.[1], "the request a recap start sends").toEqual({
      path: { id: CONTENT },
      body: {
        file_id: String(FILE),
        kind: "previously",
        playback_attempt_id: ATTEMPT,
        app_language: "en",
      },
    });
  });

  it("is not sent for a recap the server already holds or is writing", async () => {
    serve({ read: () => ({ ...closedRead, previously: { state: "preparing" } }) });
    const { update } = renderCompanion();
    await readAnswered();
    update({});

    expect(calls(POST), "requests for a recap being written").toHaveLength(0);
  });

  it("is sent once for an attempt, whatever the read says next", async () => {
    // The answer to the request changes the read, and a new read must not ask again.
    let reads = 0;
    serve({
      read: () => ({
        ...closedRead,
        previously: notStarted,
        last_season: ++reads > 1 ? { state: "ready", range: lastSeasonRange } : notAPremiere,
      }),
    });
    const { update } = renderCompanion();
    await waitFor(() => expect(previouslyAsks()).toHaveLength(1));
    await screen.findByRole("button", { name: CHIP });
    update({});

    expect(previouslyAsks(), "requests after the read changed").toHaveLength(1);
  });

  it("also asks for last season on a season's first episode", async () => {
    serve({
      read: () => ({
        ...closedRead,
        previously: { state: "empty", reason: "nothing_earlier" },
        last_season: { state: "not_started", range: lastSeasonRange },
      }),
    });
    renderCompanion();

    await waitFor(() => expect(asked(), "the recaps a premiere asks for").toEqual(["last_season"]));
  });
});

describe("recap request answers", () => {
  const request = {
    contentId: CONTENT,
    fileId: FILE,
    attemptId: ATTEMPT,
    kind: "previously",
  } as const;
  const refused = (status: number) =>
    new V2ProblemError(POST, {
      type: `https://siloserver.org/docs/api/v2/problems/status_${status}`,
      title: "Refused",
      status,
      detail: "Refused.",
    } as never);

  /** The outcome of a request, held so a refusal is never left unhandled. */
  const outcome = () =>
    requestRecap(request).then(
      (answer) => ({ answer }),
      (error: unknown) => ({ error }),
    );

  beforeEach(() => {
    vi.useFakeTimers();
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("sends the request again after a busy answer", async () => {
    mocks.v2.mockRejectedValueOnce(refused(503)).mockResolvedValueOnce({ state: "preparing" });
    const result = outcome();

    await vi.advanceTimersByTimeAsync(1_000);

    expect(await result, "the answer after a busy answer").toEqual({
      answer: { state: "preparing" },
    });
    expect(mocks.v2.mock.calls, "requests sent after a busy answer").toHaveLength(2);
  });

  it("is not sent again in the name of a profile the viewer switched to", async () => {
    setAccessToken("token");
    setProfileId("profile-asking");
    mocks.v2.mockRejectedValue(refused(503));
    const result = outcome();

    setProfileId("profile-next");
    await vi.advanceTimersByTimeAsync(10_000);
    setProfileId(null);
    setAccessToken(null);

    expect(await result, "the outcome after a switch").toHaveProperty("error");
    expect(mocks.v2.mock.calls, "requests sent after a switch").toHaveLength(1);
  });

  it("does not send the request again after a refusal", async () => {
    mocks.v2.mockRejectedValue(refused(422));
    const result = outcome();

    await vi.advanceTimersByTimeAsync(10_000);

    expect(mocks.v2.mock.calls, "requests sent after a refusal").toHaveLength(1);
    expect(await result, "the outcome of a refusal").toHaveProperty("error");
  });
});

describe("recap line", () => {
  it("shows the subtitle it rests on when the viewer opens it", async () => {
    const subtitle = "I hid the letter under the floorboards.";
    serve({
      read: () => ({
        ...closedRead,
        previously: {
          ...previouslyReady,
          bullets: [bullet("Mara found the letter.", 3, { text: subtitle, start_seconds: 90 })],
        },
      }),
    });
    const user = userEvent.setup();
    renderCompanion();
    await openPreviously(user);

    await user.click(await screen.findByRole("button", { name: /Mara found the letter\./ }));

    expect(await screen.findByText(subtitle)).toBeInTheDocument();
  });
});

describe("last season group", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  const range = lastSeasonRange;
  const lastSeasonBullet = {
    text: "The ship left port.",
    episode: episode(1, 2),
    line: { text: "Cast off.", start_seconds: 12 },
  };
  const premiere = (query: Record<string, unknown>) => ({
    ...closedRead,
    previously: { state: "empty", reason: "nothing_earlier" },
    last_season:
      query.open === "last_season"
        ? { state: "ready", range, bullets: [lastSeasonBullet] }
        : { state: "ready", range },
  });
  const asksForLastSeason = () =>
    calls(READ).filter(([, args]) => args.query?.open === "last_season");

  it("reads last season only once the group is opened", async () => {
    serve({ read: premiere });
    const user = userEvent.setup();
    const { update } = renderCompanion({ playStarted: false });
    await openPreviously(user);
    const group = await screen.findByRole("button", { name: /^Season 1/ });
    // A render runs the effects the closed group's draw queued.
    update({ playStarted: false });
    expect(asksForLastSeason(), "reads for last season while the group is closed").toHaveLength(0);

    await user.click(group);

    expect(await screen.findByText("The ship left port.")).toBeInTheDocument();
    expect(asksForLastSeason(), "reads for last season once the group is open").toHaveLength(1);
  });

  it("reaches its recap when it was opened before play was accepted", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    let state = "not_started";
    serve({
      read: (query) => ({
        ...closedRead,
        last_season:
          state === "ready" && query.open === "last_season"
            ? { state, range, bullets: [lastSeasonBullet] }
            : { state, range },
      }),
      recap: () => {
        state = "preparing";
        return { state };
      },
    });
    const user = userEvent.setup({ advanceTimers: vi.advanceTimersByTime });
    const { update } = renderCompanion({ playStarted: false });
    await openPreviously(user);
    await user.click(await screen.findByRole("button", { name: /^Season 1/ }));
    await waitFor(() => expect(asksForLastSeason()).toHaveLength(1));

    update({ playStarted: true });
    await waitFor(() => expect(asked()).toEqual(["last_season"]));
    await act(() => vi.advanceTimersByTimeAsync(0));
    state = "ready";
    // Two of the read's 3-second intervals.
    await act(() => vi.advanceTimersByTimeAsync(6_000));

    expect(
      screen.queryByText("The ship left port."),
      "the opened group's recap once it is ready",
    ).not.toBeNull();
  });

  it("opens from the chip on a season's first episode", async () => {
    serve({ read: premiere });
    const user = userEvent.setup();
    renderCompanion();

    await user.click(
      await screen.findByRole("button", {
        name: "Season 1 recap. Opens last season’s recap.",
      }),
    );

    expect(
      await screen.findByRole("button", { name: /^Season 1/, expanded: true }),
    ).toBeInTheDocument();
    expect(await screen.findByText("The ship left port.")).toBeInTheDocument();
  });
});

describe("earlier episodes", () => {
  it("pages on from the cursor the server gave", async () => {
    serve({
      read: () => ({ ...closedRead, earlier_available: true }),
      earlier: (query) =>
        query.cursor === "c1"
          ? {
              items: [{ episode: episode(1, 3), synopsis: "The crew returns." }],
              page: { has_more: false },
            }
          : {
              items: [
                { episode: episode(1, 1), synopsis: "The crew meets." },
                { episode: episode(1, 2), synopsis: "The crew splits." },
              ],
              page: { has_more: true, next_cursor: "c1" },
            },
    });
    const user = userEvent.setup();
    renderCompanion({ playStarted: false });
    await openPreviously(user);
    await user.click(await screen.findByRole("button", { name: "Earlier episodes" }));
    await screen.findByText("The crew splits.");

    await user.click(await screen.findByRole("button", { name: "Earlier episodes" }));

    expect(await screen.findByText("The crew returns.")).toBeInTheDocument();
    expect(
      calls(EARLIER).map(([, args]) => args.query?.cursor),
      "the cursors the earlier episodes were read with",
    ).toEqual([undefined, "c1"]);
  });
});

describe("recap that is being written", () => {
  beforeEach(() => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
  });

  afterEach(() => {
    vi.useRealTimers();
  });

  it("is read again until it is ready", async () => {
    let reads = 0;
    serve({
      read: () => ({
        ...closedRead,
        previously: ++reads === 1 ? { state: "preparing" } : previouslyReady,
      }),
    });
    // Fresh data is not read again when the tab mounts, so only the poll can bring the ready recap.
    renderCompanion({ playStarted: false }, { staleTime: Infinity });
    fireEvent.click(await screen.findByRole("button", OPEN_BUTTON));
    fireEvent.click(await screen.findByRole("tab", { name: "Previously on" }));
    await screen.findByText("Getting earlier episodes ready…");

    await act(() => vi.advanceTimersByTimeAsync(3_000));

    expect(await screen.findByText("Mara found the letter.")).toBeInTheDocument();
    await act(() => vi.advanceTimersByTimeAsync(1_000));
    expect(screen.queryByText("Getting earlier episodes ready…")).not.toBeInTheDocument();
  });

  it("is not read again once the server says the title is gone", async () => {
    let reads = 0;
    serve({
      read: () => {
        if (++reads === 1) return { ...closedRead, previously: { state: "preparing" } };
        throw new V2ProblemError(READ, {
          type: "https://siloserver.org/docs/api/v2/problems/not_found",
          title: "Not found",
          status: 404,
          detail: "File not found",
        } as never);
      },
    });
    renderCompanion({ playStarted: false }, { staleTime: Infinity });
    await readAnswered();

    await act(() => vi.advanceTimersByTimeAsync(30_000));

    expect(reads, "reads after a 404").toBe(2);
  });
});

describe("a recap the server refused to write", () => {
  it("reads as failed in the panel and is not asked for again after a minimize", async () => {
    serve({
      read: () => ({ ...closedRead, previously: { state: "not_started" } }),
      recap: () => {
        throw new V2ProblemError(POST, {
          type: "https://siloserver.org/docs/api/v2/problems/status_409",
          title: "Refused",
          status: 409,
          detail: "Refused.",
        } as never);
      },
    });
    const user = userEvent.setup();
    const { update } = renderCompanion();
    await waitFor(() => expect(previouslyAsks()).toHaveLength(1));

    await openPreviously(user);

    expect(await screen.findByText("Couldn’t write a recap. Try again later.")).toBeInTheDocument();

    // Minimizing takes the chip and the panel off the page; restoring puts them back.
    update({ enabled: false });
    update({});

    expect(previouslyAsks(), "requests for the refused recap after a minimize").toHaveLength(1);
    expect(screen.getByText("Couldn’t write a recap. Try again later.")).toBeInTheDocument();
  });
});

describe("a translated recap", () => {
  it("keeps its Translated from line and says so when the original cannot be loaded", async () => {
    serve({
      read: (query) => {
        if (query.original) throw new Error("original failed");
        return {
          ...closedRead,
          previously: { ...previouslyReady, language: "fr", translation: { state: "ready" } },
        };
      },
    });
    const user = userEvent.setup();
    const { client } = renderCompanion();
    await openPreviously(user);

    await user.click(await screen.findByRole("button", { name: "Show original" }));
    await waitFor(() =>
      expect(calls(READ).filter(([, args]) => args.query?.original)).not.toHaveLength(0),
    );
    await waitFor(() => expect(client.isFetching()).toBe(0));

    expect(
      screen.queryByText("Translated from French"),
      "the translation's line after the original failed",
    ).not.toBeNull();
    expect(screen.getByText("Couldn’t load the original. Try again.")).toBeInTheDocument();
  });
});
