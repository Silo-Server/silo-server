// The server, the player harness and the pauses shared by the So far test files. Each test file mocks
// `v2` from "@/api/v2/request"; the helpers here answer and read that mock.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, waitFor } from "@testing-library/react";
import { expect, vi, type Mock } from "vitest";

import { v2, V2ProblemError } from "@/api/v2/request";

import { FILE, LIVE, POST, READ, calls, notAPremiere, type Args } from "./recaps.test-support";
import type { PlayerSeek } from "./useAsk";
import { useCompanion } from "./useCompanion";
import type { PauseReceipt } from "./usePlayStarted";

const server = () =>
  vi.mocked(v2) as unknown as Mock<(operation: string, args: Args) => Promise<unknown>>;

export const CAPABILITY = "GET /api/v2/capabilities/watch-companion";
export const LINES = "GET /api/v2/watch/{id}/dialogue/lines";

export const CONTENT = "episode:s12e10";
export const CARD = { name: "Catch me up" };

/** A promise the test settles by hand, so a reply can arrive late. */
export function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => {
    resolve = done;
  });
  return { promise, resolve };
}

export const line = (text: string, start: number) => ({ text, start_seconds: start });
export const event = (text: string, start = 250) => ({ text, line: line("Cut the rope.", start) });
export const soFar = (
  upTo: number,
  events: ReturnType<typeof event>[],
  state = "ready",
  exact = state === "ready",
) => ({ state, up_to_seconds: upTo, exact, events });

export const noThread = { state: "empty", reason: "nothing_earlier" };
export const episodeRef = (number: number) => ({ id: `episode:s12e${number}`, season: 12, number });
export const previouslyReady = {
  state: "ready",
  bullets: [
    { text: "Ines was put ashore.", episode: episodeRef(4), line: line("Hand in your keys.", 90) },
    { text: "The south crew won.", episode: episodeRef(9), line: line("South takes it.", 30) },
  ],
};

/** What the read answers for a point: the sections of an episode that is not a premiere. */
export const answer = (so_far?: unknown, over: Record<string, unknown> = {}) => ({
  previously: noThread,
  last_season: notAPremiere,
  chip_hidden: true,
  earlier_available: false,
  ...(so_far === undefined ? {} : { so_far }),
  ...over,
});

export const justSaid = {
  state: "ready",
  fallback: false,
  language: "en",
  lines: [{ text: "The tide turns soon, cast off!", start_seconds: 1210, end_seconds: 1212 }],
};
export const noSubtitles = { state: "no_subtitles", fallback: false, language: "", lines: [] };

export interface Server {
  /** The read of the file's sections, which the start chip makes and which says whether the library is on. */
  base?: () => unknown;
  /** The read for a paused point. */
  read?: (query: Record<string, unknown>) => unknown;
  /** The answer to a request for a recap. */
  post?: (body: Record<string, unknown>) => unknown;
  lines?: () => unknown;
  recaps?: boolean;
}

export function serve({
  base = () => answer(),
  read = () => answer(soFar(1200, [event("Marlow left the harbor.")])),
  post = () => ({ state: "preparing" }),
  lines = () => justSaid,
  recaps = true,
}: Server = {}) {
  server().mockImplementation(async (operation, args) => {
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
export function pointsRead() {
  return calls(READ)
    .map(([, args]) => args.query?.at)
    .filter((at) => at !== undefined);
}

/** The requests for So far. */
export function soFarAsks() {
  return calls(POST).filter(([, args]) => args.body?.kind === "so_far");
}

export interface HarnessProps {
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
  /** True in a Watch Party room. */
  inRoom?: boolean;
  /** True while the room holds everyone until all are ready. */
  roomWaiting?: boolean;
}

export function Harness({
  paused = false,
  pauseId = 0,
  receipt = null,
  currentTime = 1213,
  canReplay = true,
  splitFilm = false,
  playStarted = false,
  seek = null,
  enabled = true,
  inRoom = false,
  roomWaiting = false,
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
    inRoom,
    roomWaiting,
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

export function renderCompanion(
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
export const advance = (ms: number) => act(() => vi.advanceTimersByTimeAsync(ms));

/** Waits until every read is answered and drawn, so a thing still missing is not one still to come. */
export async function settled(client: QueryClient) {
  await waitFor(() => expect(client.isFetching()).toBe(0));
  await advance(0);
}

export const SECOND_PAUSE_AT = 1813;
/** The props of a player that is paused in pause number `pauseId`, whose own report the server accepted at `position`. */
export const pausedAt = (pauseId: number, position: number): HarnessProps => ({
  paused: true,
  pauseId,
  receipt: { pauseId, position },
});

/**
 * The viewer pauses at `position`: the player numbers the pause and the video
 * stops, and a moment later the server accepts the report of that pause.
 */
export function pause(
  update: (props: HarnessProps) => void,
  pauseId: number,
  position: number,
  extra: HarnessProps = {},
) {
  update({ paused: true, pauseId, receipt: null, ...extra });
  update({ ...pausedAt(pauseId, position), ...extra });
}

/** The viewer plays on: the video runs and the report of the pause is no longer the last. */
export const resume = (update: (props: HarnessProps) => void, pauseId: number) =>
  update({ paused: false, pauseId, receipt: null });

export const refused = (status: number) =>
  new V2ProblemError(POST, {
    type: `https://siloserver.org/docs/api/v2/problems/status_${status}`,
    title: "Refused",
    status,
    detail: "Refused.",
  } as never);
