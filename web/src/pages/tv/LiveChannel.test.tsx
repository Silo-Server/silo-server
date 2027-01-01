// @vitest-environment jsdom
import type { TVLiveEndReason } from "@/api/v2/tvLive";
import type { ReactNode } from "react";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { toast } from "sonner";
import { afterEach, describe, expect, it, vi } from "vitest";

import type { TVChannel } from "@/api/v2/tv";
import type { TVLiveSession } from "@/api/v2/tvLive";
import type { LiveSessionController, LiveState } from "@/lib/tv/liveSession";
import type { LeftPlace } from "@/lib/tv/liveTimeline";

import started from "../../../../contracts/api/v2/fixtures/tv_live_session_started.json";
import { LiveChannel } from "./LiveChannel";

vi.mock("sonner", () => ({ toast: vi.fn() }));
/** Where the player on screen keeps the place its viewer had gone back to. */
const player = vi.hoisted(() => ({ left: undefined as LeftPlace | undefined }));
// The picture itself is the player's own test: here it only shows what it was given.
vi.mock("@/components/tv/LivePlayer", () => ({
  LivePlayer: (props: {
    src: string;
    windowSeconds: number;
    captions: boolean;
    reconnecting: boolean;
    hevc?: boolean;
    left?: LeftPlace;
    onFailed: (why?: "picture") => void;
    onResume?: () => void;
    cover?: ReactNode;
  }) => (
    <div
      ref={() => void (player.left = props.left)}
      data-testid="player"
      data-src={props.src}
      data-window={props.windowSeconds}
      data-captions={String(props.captions)}
      data-reconnecting={String(props.reconnecting)}
      data-hevc={String(props.hevc)}
    >
      {/* Shown until the first frame: here, always. */}
      {props.cover}
      <button type="button" onClick={() => props.onFailed()}>
        fail
      </button>
      <button type="button" onClick={() => props.onFailed("picture")}>
        no picture
      </button>
      {props.onResume ? (
        <button type="button" onClick={props.onResume}>
          resume
        </button>
      ) : null}
    </div>
  ),
}));

/** The catalog's own text for the problem. */
const SOURCE_REFUSED =
  "This channel can\u2019t be played until an administrator changes its source.";

const channel = (id: string, name: string): TVChannel => ({
  id,
  name,
  mode: "live",
  tags: [],
  favorite: false,
  listed: true,
});
const session = (over: Partial<TVLiveSession> = {}): TVLiveSession => ({
  ...(started as TVLiveSession),
  ...over,
});

function show(state: LiveState, over: Partial<Parameters<typeof LiveChannel>[0]> = {}) {
  const controller = {
    retry: vi.fn(),
    playerFailed: vi.fn(async () => {}),
    setPaused: vi.fn(),
  } as unknown as LiveSessionController;
  const props = (next: LiveState) => (
    <LiveChannel
      channelId="ch-a"
      channel={channel("ch-a", "News One")}
      program={undefined}
      next={null}
      timeZone="UTC"
      state={next}
      controller={controller}
      origin="https://tv.example.test"
      channelControls={<button type="button">Back to guide</button>}
      listOpen={false}
      onListOpenChange={() => {}}
      onExit={() => {}}
      {...over}
    />
  );
  const view = render(props(state));
  return { controller, rerender: (next: LiveState) => view.rerender(props(next)) };
}

afterEach(() => {
  cleanup();
  vi.useRealTimers();
  vi.mocked(toast).mockClear();
});

describe("a live channel that is opening", () => {
  const onAir = {
    id: "p1",
    channel_id: "ch-a",
    title: "Morning Desk",
    start_at: "2026-01-02T08:30:00.000Z",
    end_at: "2026-01-02T09:30:00.000Z",
    categories: [],
    is_live: true,
    is_new: false,
  };

  it("shows the channel and what is on, says what the server is doing, and only then a progress line", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-01-02T09:00:00.000Z"));
    show(
      { status: "starting", channelId: "ch-a", sinceMs: Date.now() },
      { channel: { ...channel("ch-a", "News One"), number: "104.2" }, program: onAir },
    );
    const cover = within(screen.getByTestId("live-cover"));
    expect(cover.getByText("104.2")).toBeVisible();
    expect(cover.getByText("News One")).toBeVisible();
    expect(cover.getByText("Morning Desk")).toBeVisible();
    expect(cover.getByText("8:30 AM – 9:30 AM")).toBeVisible();
    expect(cover.getByRole("status")).toHaveTextContent("Connecting to the channel");
    // A start that is over in a moment shows nothing moving.
    expect(cover.queryByTestId("live-cover-progress")).toBeNull();
    await act(() => vi.advanceTimersByTimeAsync(299));
    expect(cover.queryByTestId("live-cover-progress")).toBeNull();
    await act(() => vi.advanceTimersByTimeAsync(1));
    expect(cover.getByTestId("live-cover-progress")).toBeInTheDocument();
    expect(screen.queryByTestId("player")).toBeNull();

    await act(() => vi.advanceTimersByTimeAsync(11_000));
    expect(cover.getByRole("status")).toHaveTextContent(
      "Still opening. This can take up to half a minute.",
    );
  });

  it("keeps one wait through its stages: the picture loads under the same cover, its progress already shown", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-01-02T09:00:00.000Z"));
    const { rerender } = show({ status: "starting", channelId: "ch-a", sinceMs: Date.now() });
    await act(() => vi.advanceTimersByTimeAsync(400));
    rerender({ status: "playing", channelId: "ch-a", session: session(), loadKey: "k1" });
    const cover = within(within(screen.getByTestId("player")).getByTestId("live-cover"));
    expect(cover.getByRole("status")).toHaveTextContent("Loading the picture");
    expect(cover.getByTestId("live-cover-progress")).toBeInTheDocument();
  });

  it("waits its moment again after a refusal: a second try shows no progress at once", async () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-01-02T09:00:00.000Z"));
    const { rerender } = show({ status: "starting", channelId: "ch-a", sinceMs: Date.now() });
    await act(() => vi.advanceTimersByTimeAsync(400));
    rerender({ status: "refused", channelId: "ch-a", refusal: { kind: "unreachable" } });
    await act(() => vi.advanceTimersByTimeAsync(2_000));
    rerender({ status: "starting", channelId: "ch-a", sinceMs: Date.now() });
    expect(screen.queryByTestId("live-cover-progress")).toBeNull();
    await act(() => vi.advanceTimersByTimeAsync(300));
    expect(screen.getByTestId("live-cover-progress")).toBeInTheDocument();
    // The line that moves is not part of what is read out.
    expect(within(screen.getByRole("status")).queryByTestId("live-cover-progress")).toBeNull();
  });

  it("says the source is reconnecting, on the cover, when the session it joins is", () => {
    show({
      status: "playing",
      channelId: "ch-a",
      session: session({ state: "reconnecting" }),
      loadKey: "k1",
    });
    expect(within(screen.getByTestId("live-cover")).getByRole("status")).toHaveTextContent(
      "Reconnecting to the channel",
    );
  });

  it("says it is tuning while the session it waits for is another channel's", () => {
    show({ status: "playing", channelId: "ch-other", session: session(), loadKey: "k" });
    expect(screen.queryByTestId("player")).toBeNull();
    expect(screen.getByRole("status")).toHaveTextContent("Tuning…");
    expect(screen.getByText("News One")).toBeVisible();
  });
});

describe("a live channel that is playing", () => {
  it("gives the player the session's address on the server's origin, its window and its captions", () => {
    show({ status: "playing", channelId: "ch-a", session: session(), loadKey: "k1" });
    const player = screen.getByTestId("player");
    expect(player.dataset.src).toBe(
      "https://tv.example.test/api/v2/tv/live/s/grant-session-1/master.m3u8",
    );
    expect(player.dataset.window).toBe("1800");
    expect(player.dataset.captions).toBe("true");
    expect(player.dataset.reconnecting).toBe("false");
  });

  it("plays, and says why it does not, also when the channel's own details could not be read", () => {
    show(
      { status: "playing", channelId: "ch-a", session: session(), loadKey: "k1" },
      { channel: undefined },
    );
    expect(screen.getByTestId("player")).toBeVisible();
    cleanup();
    show({ status: "ended", channelId: "ch-a", reason: "access_changed" }, { channel: undefined });
    expect(screen.getByText(/may no longer watch this channel/)).toBeVisible();
  });

  it("says the channel is reconnecting while the source is redialed, and hides captions with none", () => {
    show({
      status: "playing",
      channelId: "ch-a",
      session: session({
        state: "reconnecting",
        inventory: { captions: [] },
        timeshift_window_seconds: 0,
      }),
      loadKey: "k1",
    });
    const player = screen.getByTestId("player");
    expect(player.dataset.reconnecting).toBe("true");
    expect(player.dataset.captions).toBe("false");
    expect(player.dataset.window).toBe("0");
  });

  it("sends a player error to the session, which is read before anything loads again", () => {
    const { controller } = show({
      status: "playing",
      channelId: "ch-a",
      session: session(),
      loadKey: "k1",
    });
    fireEvent.click(screen.getByRole("button", { name: "fail" }));
    expect(controller.playerFailed).toHaveBeenCalledTimes(1);
  });

  it("tells the player when it gets the source's HEVC, and the session when that could not be shown", () => {
    const { controller } = show({
      status: "playing",
      channelId: "ch-a",
      session: session({
        playback: { video: { codec: "hevc" }, reasons: [] } as unknown as TVLiveSession["playback"],
      }),
      loadKey: "k1",
    });
    expect(screen.getByTestId("player").dataset.hevc).toBe("true");
    fireEvent.click(screen.getByRole("button", { name: "no picture" }));
    expect(controller.playerFailed).toHaveBeenCalledExactlyOnceWith("picture");
  });
});

describe("a live channel that did not start", () => {
  const refused = (refusal: Extract<LiveState, { status: "refused" }>["refusal"]) =>
    ({ status: "refused", channelId: "ch-a", refusal }) as LiveState;

  it.each([
    ["source", /source is already playing as many channels as it can/],
    ["server", /server is already playing as many live channels/],
    ["account", /account has reached its stream limit/],
    ["unknown", /Try again when someone stops watching/],
    ["conversion_limit", /your account or the server is at its limit/],
    ["conversion_too_slow", /your account or the server is at its limit/],
  ] as const)("says which limit is full (%s) and offers another try", (limit, text) => {
    const { controller } = show(refused({ kind: "stream_limit", limit }));
    expect(screen.getByText("No stream is free")).toBeVisible();
    expect(screen.getByText(text)).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(controller.retry).toHaveBeenCalledTimes(1);
  });

  it("does not call a channel that needs converting out of streams when converting is turned off", () => {
    show(refused({ kind: "stream_limit", limit: "conversion_off" }));
    expect(screen.queryByText("No stream is free")).toBeNull();
    expect(
      screen.getByText(/has to be converted to play here, and that is turned off/),
    ).toBeVisible();
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull();
  });

  it("says that a limit of 0 is the admin's to raise, and offers no other try", () => {
    show(refused({ kind: "stream_limit", limit: "no_live_streams" }));
    expect(
      screen.getByText("Your live stream limit is 0. Ask your admin to raise it."),
    ).toBeVisible();
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull();
  });

  it.each([
    [
      "what can't be converted, after its HEVC failed here",
      { kind: "stream_limit", limit: "conversion_off" },
      /has to be converted to play here/,
    ],
    [
      "a channel it waits for, which only comes as HEVC",
      { kind: "unavailable", retryAtMs: Date.now() + 5_000 },
      "Trying again by itself in a moment.",
    ],
  ] as const)("lets the viewer try again for %s", (_name, refusal, text) => {
    const { controller } = show(refused({ ...refusal, again: true }));
    expect(screen.getByText(text)).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(controller.retry).toHaveBeenCalledTimes(1);
  });

  it("says the server may not connect to the channel's source, and offers no retry", () => {
    show(refused({ kind: "source_refused" }));
    expect(screen.getByText(SOURCE_REFUSED)).toBeVisible();
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull();
    expect(screen.getByRole("button", { name: "Back to guide" })).toBeVisible();
  });

  it("says an administrator stopped the stream, and lets the viewer tune in again by hand", () => {
    const { controller } = show(refused({ kind: "stopped" }));
    expect(screen.getByText(/An administrator stopped this stream/)).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(controller.retry).toHaveBeenCalledTimes(1);
  });

  it("says the source is sending a repeating clip, and what that usually means", () => {
    show(refused({ kind: "repeating_clip" }));
    expect(screen.getByText("The source isn’t sending this channel")).toBeVisible();
    expect(screen.getByText(/source is sending a repeating clip/)).toBeVisible();
    expect(screen.getByText(/expired or reached its connection limit/)).toBeVisible();
    expect(screen.getByRole("button", { name: "Try again" })).toBeVisible();
  });

  it("says a channel cannot be played and offers no retry", () => {
    show(refused({ kind: "unsupported" }));
    expect(screen.getByText("This channel cannot be played")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull();
    expect(screen.getByRole("button", { name: "Back to guide" })).toBeVisible();
  });

  it("says how long the wait is when the source asked for a long one, and offers no early retry", () => {
    show(refused({ kind: "unavailable", retryAtMs: Date.now() + 290_000 }));
    expect(screen.getByText("The channel is not answering")).toBeVisible();
    expect(
      screen.getByText("Its source asked for a pause. Trying again by itself in about 5 minutes."),
    ).toBeVisible();
    expect(screen.queryByText("Trying again by itself in a moment.")).toBeNull();
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull();
  });

  it("reads the clock when a wait begins: a short one after a long watch is still a moment", () => {
    vi.useFakeTimers();
    vi.setSystemTime(new Date("2026-01-02T09:00:00.000Z"));
    const props = {
      channelId: "ch-a",
      channel: channel("ch-a", "News One"),
      program: undefined,
      next: null,
      timeZone: "UTC",
      controller: { retry: vi.fn() } as unknown as LiveSessionController,
      origin: "https://tv.example.test",
      channelControls: <button type="button">Back to guide</button>,
      listOpen: false,
      onListOpenChange: () => {},
      onExit: () => {},
    };
    const view = render(
      <LiveChannel
        {...props}
        state={{ status: "starting", channelId: "ch-a", sinceMs: Date.now() }}
      />,
    );
    vi.setSystemTime(new Date("2026-01-02T09:30:00.000Z"));
    view.rerender(
      <LiveChannel
        {...props}
        state={refused({ kind: "unavailable", retryAtMs: Date.now() + 5_000 })}
      />,
    );
    expect(screen.getByText("Trying again by itself in a moment.")).toBeVisible();
    expect(screen.queryByText(/minutes?\.$/)).toBeNull();
    // The next wait is a long one, and is read against the clock as it is then.
    vi.setSystemTime(new Date("2026-01-02T09:40:00.000Z"));
    view.rerender(
      <LiveChannel
        {...props}
        state={refused({ kind: "unavailable", retryAtMs: Date.now() + 45_000 })}
      />,
    );
    expect(
      screen.getByText("Its source asked for a pause. Trying again by itself in about 1 minute."),
    ).toBeVisible();
  });

  it("says it is trying again by itself when the source does not answer", () => {
    show(refused({ kind: "unavailable", retryAtMs: Date.now() + 5_000 }));
    expect(screen.getByText("The channel is not answering")).toBeVisible();
    expect(screen.getByText("Trying again by itself in a moment.")).toBeVisible();
    expect(screen.queryByRole("button", { name: "Try again" })).toBeNull();
  });

  it("says it has stopped trying once the channel has not answered for long, and offers a try", () => {
    const { controller } = show(refused({ kind: "unavailable" }));
    expect(screen.getByText(/has not answered for ten minutes/)).toBeVisible();
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(controller.retry).toHaveBeenCalledTimes(1);
  });

  it("says the server cannot be reached and offers a try by hand", () => {
    const { controller } = show(refused({ kind: "unreachable" }));
    expect(screen.getByText("The server cannot be reached")).toBeVisible();
    // Said to a screen reader as well, what happened and what to do.
    expect(screen.getByRole("status")).toHaveTextContent(
      /The server cannot be reached.*Check your connection/,
    );
    fireEvent.click(screen.getByRole("button", { name: "Try again" }));
    expect(controller.retry).toHaveBeenCalledTimes(1);
  });

  it("says it is reconnecting while the session is checked after the player failed", () => {
    show({ status: "recovering", channelId: "ch-a" });
    expect(screen.getByText("Reconnecting to the channel")).toBeVisible();
    expect(screen.queryByTestId("player")).toBeNull();
  });

  it("says live channels are off", () => {
    show(refused({ kind: "disabled" }));
    expect(screen.getByText("Live channels are not available")).toBeVisible();
  });
});

describe("a paused channel whose session is over", () => {
  const playing = (id: string, resting?: true): LiveState => ({
    status: "playing",
    channelId: "ch-a",
    session: session({ id }),
    loadKey: `${id}:1`,
    ...(resting ? { resting } : {}),
  });

  it("keeps the player the viewer paused, and says it moved to live once the channel is back", () => {
    const { controller, rerender } = show(playing("s-1"));
    const player = screen.getByTestId("player");
    expect(screen.queryByRole("button", { name: "resume" })).toBeNull();
    rerender(playing("s-1", true));
    expect(screen.getByTestId("player")).toBe(player);
    fireEvent.click(screen.getByRole("button", { name: "resume" }));
    expect(controller.retry).toHaveBeenCalledOnce();
    rerender({ status: "starting", channelId: "ch-a", sinceMs: Date.now() });
    expect(toast).not.toHaveBeenCalled();
    rerender(playing("s-2"));
    expect(toast).toHaveBeenCalledExactlyOnceWith(
      "The channel's stream restarted, so it picks up at live.",
    );
  });

  it("gives the next player the place the viewer had gone back to, but not after Play from rest", () => {
    const { rerender } = show(playing("s-1"));
    player.left!.note("ch-a", 30);
    rerender({ status: "recovering", channelId: "ch-a" });
    rerender(playing("s-2"));
    expect(player.left!.take("ch-a")).toBeCloseTo(30, 0);

    player.left!.note("ch-a", 30);
    rerender(playing("s-2", true));
    fireEvent.click(screen.getByRole("button", { name: "resume" }));
    rerender(playing("s-3"));
    expect(player.left!.take("ch-a")).toBeNull();
  });

  it("says nothing of live when the channel does not come back", () => {
    const { rerender } = show(playing("s-1", true));
    fireEvent.click(screen.getByRole("button", { name: "resume" }));
    rerender({ status: "refused", channelId: "ch-a", refusal: { kind: "error" } });
    rerender(playing("s-2"));
    expect(toast).not.toHaveBeenCalled();
  });
});

describe("a live channel that stopped", () => {
  it.each([
    ["stopped", "It was stopped.", true],
    ["replaced", "This player started another channel.", true],
    ["expired", /no sign of anyone watching/, true],
    ["ingest_ended", /was interrupted and did not come back/, true],
    ["upstream_lost", /was interrupted and did not come back/, true],
    ["server_stopping", /was interrupted and did not come back/, true],
    ["source_changed", /An administrator changed this channel/, true],
    ["access_changed", /may no longer watch this channel/, false],
    ["profile_changed", /signed out, or the profile changed/, false],
    ["signed_out", /signed out, or the profile changed/, false],
    ["stopped_by_admin", /An administrator stopped this stream/, true],
    ["repeating_clip", /repeating clip/, true],
    ["outranked", /live stream limit was reached/, true],
  ] as const)("says why for %s", (reason, text, retry) => {
    show({ status: "ended", channelId: "ch-a", reason });
    expect(screen.getByText("The channel stopped")).toBeVisible();
    expect(screen.getByText(text)).toBeVisible();
    expect(screen.queryByRole("button", { name: "Try again" }) !== null).toBe(retry);
  });

  it("shows an end it does not know as the channel having stopped", () => {
    show({ status: "ended", channelId: "ch-a", reason: "maintenance" as TVLiveEndReason });
    expect(screen.getByText("The channel stopped")).toBeVisible();
  });
});
