// The server, the player harness and the requests shared by the recap test files. Each
// test file mocks `v2` from "@/api/v2/request"; the helpers here answer and read that mock.
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import type userEvent from "@testing-library/user-event";
import { vi, type Mock } from "vitest";

import { v2 } from "@/api/v2/request";
import type { WatchPlaybackStartInput } from "@/pages/watchRouteHelpers";

import type { AcceptedProgressReport } from "../hooks/useWatchProgress";
import type { PlayerPlace } from "../types";

import { useCompanion } from "./useCompanion";
import { useWatchCompanionCapability, useWatchCompanionRead } from "./useWatchCompanion";

export type Args = {
  path?: { id: string };
  query?: Record<string, unknown>;
  body?: Record<string, unknown>;
  signal?: AbortSignal;
};

function server() {
  return vi.mocked(v2) as unknown as Mock<(operation: string, args: Args) => Promise<unknown>>;
}

const CAPABILITY = "GET /api/v2/capabilities/watch-companion";
export const READ = "GET /api/v2/watch/{id}/companion";
export const EARLIER = "GET /api/v2/watch/{id}/companion/earlier";
export const POST = "POST /api/v2/watch/{id}/companion/recaps";
const LINES = "GET /api/v2/watch/{id}/dialogue/lines";
export const ASK = "POST /api/v2/watch/{id}/companion/ask";

export const CONTENT = "episode:s02e06";
export const FILE = 48213;
export const ATTEMPT = "attempt-1";
export const OPEN_BUTTON = { name: "Open Watch Companion" };
/** Both start chips end their label this way; no other button does. */
export const CHIP = /recap\.$/;
export const CHIP_SELECTOR = "button[aria-label$='recap.']";
/** What the harness shows once the recap read has been answered and drawn. */
const ANSWERED = "recap read answered";

export const episode = (season: number, number: number) => ({
  id: `episode:s${season}e${number}`,
  season,
  number,
});
export const bullet = (
  text: string,
  number: number,
  line: { text: string; start_seconds: number } = { text: "A line.", start_seconds: 90 },
) => ({ text, episode: episode(2, number), line });

export const previouslyReady = {
  state: "ready",
  language: "en",
  bullets: [bullet("Mara found the letter.", 3), bullet("The council fell.", 5)],
};
export const notAPremiere = { state: "empty", reason: "not_a_premiere" };
export const lastSeasonRange = { season: 1, first_episode: 1, last_episode: 8 };
export const closedRead = {
  previously: previouslyReady,
  last_season: notAPremiere,
  chip_hidden: false,
  earlier_available: false,
};

interface Server {
  read?: (query: Record<string, unknown>) => unknown;
  recap?: (body: Record<string, unknown>) => unknown;
  earlier?: (query: Record<string, unknown>) => unknown;
  recaps?: boolean;
  ask?: boolean;
  /** Answers a question; the signal is the request's own. */
  answer?: (body: Record<string, unknown>, signal: AbortSignal | undefined) => unknown;
  lines?: { text: string; start_seconds: number; end_seconds: number }[];
}

/** What the server answers, per operation. */
export function serve({
  read = () => closedRead,
  recap,
  earlier,
  recaps = true,
  ask = false,
  answer,
  lines = [],
}: Server = {}) {
  server().mockImplementation(async (operation, args) => {
    switch (operation) {
      case CAPABILITY:
        return { state: "available", allowed: true, just_said: true, recaps, ask, revision: "r1" };
      case READ:
        return read(args.query ?? {});
      case POST:
        return recap ? recap(args.body ?? {}) : { state: "preparing" };
      case EARLIER:
        return earlier ? earlier(args.query ?? {}) : { items: [] };
      case LINES:
        return { state: "ready", fallback: false, language: "en", lines };
      case ASK:
        return answer ? answer(args.body ?? {}, args.signal) : { state: "preparing" };
      default:
        throw new Error(`unexpected request ${operation}`);
    }
  });
}

export function calls(operation: string) {
  return server().mock.calls.filter(([called]) => called === operation);
}

/** The recap kinds asked for, in order. */
export function asked() {
  return calls(POST).map(([, args]) => args.body?.kind);
}

/** The requests that ask for the "Previously on" recap. */
export function previouslyAsks() {
  return calls(POST).filter(([, args]) => args.body?.kind === "previously");
}

interface HarnessProps {
  playStarted?: boolean;
  currentTime?: number;
  overlayShowing?: boolean;
  /** False while the player is minimized. */
  enabled?: boolean;
  /** False for a Watch Party guest. */
  canReplay?: boolean;
  onReplay?: (seconds: number) => void;
  /** The last seek the player started. */
  seek?: { to: number };
  profileId?: string;
  reportCurrentProgress?: () => Promise<AcceptedProgressReport>;
  /** True in a Watch Party room. */
  inRoom?: boolean;
  /** Where the file playing sits, which a way back names. */
  place?: PlayerPlace;
  /** Given, the player can start another file. */
  onStartPlayback?: (start: WatchPlaybackStartInput) => void;
}

/** For the tests that send no question. */
const noReport = () => Promise.reject(new Error("no progress report"));
/** The live attempt of a harness that sends no question. */
export const LIVE = { attemptId: ATTEMPT, profileId: "profile-1", reportCurrentProgress: noReport };

function Harness({
  playStarted = true,
  currentTime = 30,
  overlayShowing = false,
  enabled = true,
  canReplay = true,
  onReplay = () => {},
  seek,
  profileId = LIVE.profileId,
  reportCurrentProgress = noReport,
  inRoom,
  place = { season: 2, episode: 6 },
  onStartPlayback,
}: HarnessProps) {
  const companion = useCompanion({
    contentId: CONTENT,
    fileId: FILE,
    currentTime,
    subtitleLanguage: "en",
    canReplay,
    onReplay,
    seek,
    profileId,
    reportCurrentProgress,
    inRoom,
    earlier: onStartPlayback && { place, start: onStartPlayback },
    enabled,
    attemptId: ATTEMPT,
    playStarted,
    overlayShowing,
  });
  return (
    <>
      {companion.button}
      {companion.chip}
      {companion.panel}
      <ReadDrawn />
    </>
  );
}

/** Joins the chip's read once the server offers recaps, and says when its answer is drawn. */
function ReadDrawn() {
  const capability = useWatchCompanionCapability(true);
  const read = useWatchCompanionRead({
    contentId: CONTENT,
    fileId: FILE,
    openLastSeason: false,
    enabled: capability.data?.recaps === true,
  });
  return <output>{read.data ? ANSWERED : ""}</output>;
}

export function renderCompanion(
  props: HarnessProps = {},
  {
    staleTime = 0,
    client = new QueryClient({ defaultOptions: { queries: { retry: false, staleTime } } }),
  } = {},
) {
  const ui = (next: HarnessProps) => (
    <QueryClientProvider client={client}>
      <Harness {...next} />
    </QueryClientProvider>
  );
  const rendered = render(ui(props));
  return {
    client,
    ...rendered,
    update: (next: HarnessProps) => rendered.rerender(ui(next)),
  };
}

/** Waits until the first recap read is drawn, so an absent chip is not a chip still to come. */
export async function readAnswered() {
  await screen.findByText(ANSWERED);
}

export async function openPreviously(user: ReturnType<typeof userEvent.setup>) {
  await user.click(await screen.findByRole("button", OPEN_BUTTON));
  await user.click(await screen.findByRole("tab", { name: "Previously on" }));
}
