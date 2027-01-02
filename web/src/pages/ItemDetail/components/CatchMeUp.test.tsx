import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import type { ComponentProps, ReactNode } from "react";
import { MemoryRouter } from "react-router";
import { beforeAll, beforeEach, describe, expect, it, vi } from "vitest";

import type { FileVersion, ItemDetail } from "@/api/types";
import { V2ProblemError } from "@/api/v2/request";
import { invalidateMediaSurfaceQueries } from "@/hooks/queries/mediaSurfaceRefresh";
import {
  useWatchCompanionCapability,
  useWatchCompanionRead,
} from "@/player/companion/useWatchCompanion";

import { makeItemDetail } from "../itemDetail.test-support";
import type { ActionBarProps } from "./ActionBar";
import MediaUserActionBar from "./MediaUserActionBar";
import WatchedActionBar from "./WatchedActionBar";

type Args = {
  path?: { id: string };
  query?: Record<string, unknown>;
  body?: Record<string, unknown>;
};

const mocks = vi.hoisted(() => ({
  v2: vi.fn<(operation: string, args: Args) => Promise<unknown>>(),
  startPlayback: vi.fn(),
  episodes: {} as Record<string, { title: string; season_number: number; episode_number: number }>,
}));

vi.mock("@/api/v2/request", async (importOriginal) => ({
  ...(await importOriginal<typeof import("@/api/v2/request")>()),
  v2: mocks.v2,
}));
vi.mock("@/playback/watchPlaybackContext", () => ({
  useWatchPlaybackController: () => ({ startPlayback: mocks.startPlayback }),
}));
// Play's own episode, as the catalog names it.
vi.mock("@/hooks/queries/catalogRead", () => ({
  useCatalogItemDetail: (id: string | undefined) => ({ data: id ? mocks.episodes[id] : undefined }),
}));
// The action bar's own controls are not under test: it draws the recap's menu entry and line.
vi.mock("./ActionBar", () => ({
  default: ({ onCatchUp, catchUpLine }: ActionBarProps) => (
    <div>
      {onCatchUp && (
        <button type="button" onClick={onCatchUp}>
          Catch Me Up
        </button>
      )}
      {catchUpLine && <p>{catchUpLine}</p>}
    </div>
  ),
}));
vi.mock("./useDetailWatchedActions", () => ({ useDetailWatchedActions: () => ({}) }));
vi.mock("@/hooks/queries/favorites", () => ({ useToggleFavorite: () => ({ mutate: vi.fn() }) }));
vi.mock("@/hooks/queries/ratings", () => ({
  useSetRating: () => ({ mutate: vi.fn() }),
  useDeleteRating: () => ({ mutate: vi.fn() }),
}));
vi.mock("@/hooks/queries/watchlist", () => ({ useToggleWatchlist: () => ({ mutate: vi.fn() }) }));
vi.mock("@/hooks/queries/notInterested", () => ({
  canMarkNotInterested: () => false,
  useToggleNotInterested: () => ({ mutate: vi.fn() }),
}));
vi.mock("@/hooks/queries/titleAllowances", () => ({
  hasAllowableProfile: () => false,
  useCanManageTitleAllowances: () => false,
  useTitleAllowanceProfiles: () => ({ data: undefined }),
}));
vi.mock("@/components/profiles/AllowTitleDialog", () => ({ default: () => null }));

const CAPABILITY = "GET /api/v2/capabilities/watch-companion";
const READ = "GET /api/v2/watch/{id}/companion";
const EARLIER = "GET /api/v2/watch/{id}/companion/earlier";
const POST = "POST /api/v2/watch/{id}/companion/recaps";

const SERIES = "series:harbor-lights";
const EPISODE = "episode:harbor-lights-s12e10";
const FILE = 48213;
const BUTTON = { name: "Catch Me Up" };
/** The version a viewer picked on the page, and the picks that go with it. */
const PICKED_FILE = 777;
const SUBTITLE = { source: "embedded", language: "fr", track_index: 2 } as const;
/** What the harness shows once the read has been answered and drawn. */
const ANSWERED = "recap read answered";
const CAPABILITY_ANSWERED = "capability answered";
const FAILED = "Couldn’t write a recap. Try again later.";

const bullet = (text: string, number: number) => ({
  text,
  episode: { id: `episode:s12e${number}`, season: 12, number },
  line: { text: `A line of E${number}.`, start_seconds: 2077 },
});
const previouslyReady = {
  state: "ready",
  language: "en",
  bullets: [bullet("The south crew won the anniversary race.", 8)],
};
const soFarReady = {
  state: "ready",
  language: "en",
  exact: true,
  up_to_seconds: 1200,
  events: [
    {
      text: "Marlow left the harbor in the middle of the night watch.",
      line: { text: "Tie it off.", start_seconds: 962 },
    },
  ],
};
const nothing = { state: "empty", reason: "not_a_premiere" };
const target = (resume: number) => ({
  content_id: EPISODE,
  file_id: String(FILE),
  resume_seconds: resume,
});

/** The read of a title page, mid-season and not started unless the test says otherwise. */
const titleRead = (overrides: Record<string, unknown> = {}) => ({
  chip_hidden: false,
  earlier_available: false,
  previously: { state: "not_started" },
  last_season: nothing,
  target: target(0),
  ...overrides,
});

interface Server {
  read?: (query: Record<string, unknown>) => unknown;
  recap?: (body: Record<string, unknown>) => unknown;
  recaps?: boolean;
  /** The episodes the recap covers, newest first. */
  recapped?: unknown[];
}

/** What the server answers, per operation. */
function serve({ read = () => titleRead(), recap, recaps = true, recapped = [] }: Server = {}) {
  mocks.v2.mockImplementation(async (operation, args) => {
    switch (operation) {
      case CAPABILITY:
        return { state: "available", allowed: true, just_said: true, recaps, revision: "r1" };
      case READ:
        return read(args.query ?? {});
      case EARLIER:
        return { items: recapped, page: { has_more: false } };
      case POST:
        return recap ? recap(args.body ?? {}) : { state: "preparing" };
      default:
        throw new Error(`unexpected request ${operation}`);
    }
  });
}

function calls(operation: string) {
  return mocks.v2.mock.calls.filter(([called]) => called === operation);
}

const posts = () => calls(POST);

const refused = (status: number) =>
  new V2ProblemError(POST, {
    type: `https://siloserver.org/docs/api/v2/problems/status_${status}`,
    title: "Refused",
    status,
    detail: "Refused.",
  } as never);

/** Says when the title page's read is answered and drawn, so an absent button is not one still to come. */
function ReadDrawn({ contentId }: { contentId: string }) {
  const capability = useWatchCompanionCapability(true);
  const read = useWatchCompanionRead({
    contentId,
    openLastSeason: false,
    enabled: capability.data?.recaps === true,
  });
  return <output>{read.data ? ANSWERED : ""}</output>;
}

/** Says when the capability is answered and drawn. */
function CapabilityDrawn() {
  const capability = useWatchCompanionCapability(true);
  return <output>{capability.data ? CAPABILITY_ANSWERED : ""}</output>;
}

function renderBars(
  items: ItemDetail[],
  extra: ReactNode = null,
  barProps: Partial<ComponentProps<typeof MediaUserActionBar>> = {},
) {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  const view = render(
    <QueryClientProvider client={client}>
      <MemoryRouter>
        {items.map((item) => (
          <MediaUserActionBar key={item.content_id} {...barProps} item={item} />
        ))}
        {extra}
      </MemoryRouter>
    </QueryClientProvider>,
  );
  return { ...view, client };
}

const series = () => makeItemDetail("series", { content_id: SERIES });

/** A season's first episode: nothing earlier in its season, and last season to open. */
const premiereRead = (query: Record<string, unknown>) =>
  titleRead({
    previously: { state: "empty", reason: "nothing_earlier" },
    last_season: {
      state: "ready",
      language: "en",
      range: { season: 11, first_episode: 8, last_episode: 10 },
      ...(query.open === "last_season"
        ? {
            bullets: [
              {
                text: "The ship left port.",
                episode: { id: "episode:s11e10", season: 11, number: 10 },
              },
            ],
          }
        : {}),
    },
  });

/** A premiere whose last season the server has not started writing. */
const lastSeasonUnwritten = () =>
  titleRead({
    previously: { state: "empty", reason: "nothing_earlier" },
    last_season: {
      state: "not_started",
      range: { season: 11, first_episode: 8, last_episode: 10 },
    },
  });

// The page loads the dialog on the first tap. Loaded here, a slow machine does not spend the first
// test's wait on it.
beforeAll(async () => {
  await import("./CatchMeUpDialog");
});

beforeEach(() => {
  mocks.v2.mockReset();
  mocks.startPlayback.mockReset();
  mocks.episodes = {
    [EPISODE]: { title: "Night Watch", season_number: 12, episode_number: 10 },
  };
});

describe("Catch me up while something is still being written", () => {
  it("says so under the events of an earlier point, and says when it failed", async () => {
    let state = "preparing";
    serve({
      read: () =>
        titleRead({
          previously: previouslyReady,
          so_far: { ...soFarReady, state, exact: false, up_to_seconds: 600 },
          target: target(1215),
        }),
    });
    const user = userEvent.setup();
    const { client } = renderBars([series()]);
    await user.click(await screen.findByRole("button", BUTTON));

    expect(await screen.findByText(soFarReady.events[0]!.text)).toBeInTheDocument();
    expect(screen.getByText("Writing up to 20:00…")).toBeInTheDocument();

    state = "failed";
    await act(() => client.invalidateQueries());
    await waitFor(() => expect(screen.queryByText("Writing up to 20:00…")).toBeNull());
    expect(screen.getByText(FAILED)).toBeInTheDocument();
  });

  it("says So far is being translated beside a recap that is translated", async () => {
    serve({
      read: () =>
        titleRead({
          previously: { ...previouslyReady, translation: { state: "ready", language: "es" } },
          so_far: { ...soFarReady, translation: { state: "preparing", language: "es" } },
          target: target(1215),
        }),
    });
    const user = userEvent.setup();
    renderBars([series()]);
    await user.click(await screen.findByRole("button", BUTTON));

    expect(await screen.findByText("Translating recap…")).toBeInTheDocument();
    expect(screen.getByRole("button", { name: "Show original" })).toBeInTheDocument();
  });
});

describe("Catch me up on a title page", () => {
  it("asks for nothing when the page loads, and for one recap when the button is tapped, naming no file, attempt or point", async () => {
    serve();
    const user = userEvent.setup();
    renderBars([series()]);

    const button = await screen.findByRole("button", BUTTON);
    expect(posts(), "requests sent while the page loaded").toHaveLength(0);
    // buildUrl (api/v2/request.ts) drops an undefined query value, so none is sent.
    expect(calls(READ)[0]?.[1].query?.file_id, "the file the read names").toBeUndefined();

    await user.click(button);

    await waitFor(() => expect(posts(), "requests sent after one tap").toHaveLength(1));
    const body = posts()[0]?.[1].body;
    expect(body, "the recap the request asks for").toMatchObject({ kind: "previously" });
    expect(body, "the file the request names").not.toHaveProperty("file_id");
    expect(body, "the attempt the request names").not.toHaveProperty("playback_attempt_id");
    expect(body, "the point the request names").not.toHaveProperty("at_seconds");
  });

  // The page's version (a director's cut, say) is known only to the browser, so the page names it.
  it("asks for the recaps of the version the page will play, on the read, the request and last season", async () => {
    serve({
      read: () =>
        titleRead({
          previously: { state: "not_started" },
          so_far: { state: "not_started" },
          last_season: {
            state: "not_started",
            range: { season: 11, first_episode: 8, last_episode: 10 },
          },
          target: target(1213.4),
        }),
    });
    const user = userEvent.setup();
    renderBars([series()], null, { selectedVersion: { file_id: PICKED_FILE } as FileVersion });

    const button = await screen.findByRole("button", BUTTON);
    expect(calls(READ)[0]?.[1].query, "the read the page sends").toMatchObject({
      file_id: String(PICKED_FILE),
      title_page: true,
    });

    await user.click(button);

    await waitFor(() => expect(posts(), "requests sent after one tap").toHaveLength(3));
    for (const [, args] of posts()) {
      expect(args.body, "the request's version").toMatchObject({ file_id: String(PICKED_FILE) });
      expect(args.body, "the attempt the request names").not.toHaveProperty("playback_attempt_id");
      expect(args.body, "the point the request names").not.toHaveProperty("at_seconds");
    }
    await user.click(await screen.findByRole("button", { name: /^Season 11/ }));
    await waitFor(() =>
      expect(
        calls(READ).filter(([, args]) => args.query?.open === "last_season")[0]?.[1].query,
        "the last season read",
      ).toMatchObject({ file_id: String(PICKED_FILE), title_page: true }),
    );
  });

  it("asks for So far at the resume point without naming the point", async () => {
    serve({
      read: () =>
        titleRead({
          previously: previouslyReady,
          so_far: { state: "not_started" },
          target: target(1213.4),
        }),
    });
    const user = userEvent.setup();
    renderBars([series()]);

    await user.click(await screen.findByRole("button", BUTTON));

    await waitFor(() => expect(posts(), "requests sent after one tap").toHaveLength(1));
    const body = posts()[0]?.[1].body;
    expect(body, "the recap the request asks for").toMatchObject({ kind: "so_far" });
    expect(body, "the file the request names").not.toHaveProperty("file_id");
    expect(body, "the point the request names").not.toHaveProperty("at_seconds");
  });

  it("asks for no recap the server holds or is writing", async () => {
    serve({
      read: () =>
        titleRead({
          previously: previouslyReady,
          so_far: { state: "preparing" },
          target: target(1213.4),
        }),
    });
    const user = userEvent.setup();
    renderBars([series()]);

    await user.click(await screen.findByRole("button", BUTTON));

    expect(await screen.findByText("The south crew won the anniversary race.")).toBeInTheDocument();
    expect(posts(), "requests sent for recaps already stored or being written").toHaveLength(0);
  });

  // The English pictures it meant to read cannot be read, so the server names the Spanish text.
  it("asks again when the server turns to another language, and only for a recap that was asked for", async () => {
    let previously: unknown = { state: "not_started", language: "en" };
    let last_season: unknown = nothing;
    serve({ read: () => titleRead({ previously, last_season }) });
    const user = userEvent.setup();
    const { client } = renderBars([series()]);
    await user.click(await screen.findByRole("button", BUTTON));
    await waitFor(() => expect(posts()).toHaveLength(1));

    previously = { state: "not_started", language: "es" };
    last_season = { state: "not_started", language: "es" };
    await client.invalidateQueries();
    await waitFor(() => expect(posts(), "requests after the change").toHaveLength(2));

    // Two servers that disagree about the language must not make the page ask for ever.
    for (const language of ["en", "es", "en"]) {
      previously = { state: "not_started", language };
      await act(() => client.invalidateQueries());
    }
    expect(posts(), "requests once both languages were asked for").toHaveLength(2);

    previously = { ...previouslyReady, language: "es" };
    await client.invalidateQueries();
    expect(await screen.findByText(/The south crew won/)).toBeInTheDocument();
    expect(posts().map(([, args]) => args.body?.kind)).toEqual(["previously", "previously"]);
  });

  it("asks in the new language once the request already out is refused, and drops that refusal", async () => {
    let previously: unknown = { state: "not_started", language: "en" };
    let refuse: (error: Error) => void = () => {};
    serve({
      read: () => titleRead({ previously }),
      recap: () => new Promise((_, reject) => (refuse = reject)),
    });
    const user = userEvent.setup();
    const { client } = renderBars([series()]);
    await user.click(await screen.findByRole("button", BUTTON));
    await waitFor(() => expect(posts()).toHaveLength(1));

    previously = { state: "not_started", language: "es" };
    await act(() => client.invalidateQueries());
    expect(posts(), "requests while the first is out").toHaveLength(1);

    await act(async () => refuse(refused(403)));
    await waitFor(() => expect(posts(), "requests once it is refused").toHaveLength(2));
    expect(screen.queryByText(FAILED), "the first refusal, on the second request").toBeNull();

    await act(async () => refuse(refused(403)));
    expect(await screen.findByText(FAILED)).toBeInTheDocument();
    expect(posts(), "requests once both are refused").toHaveLength(2);
  });

  it("says the recap could not be written when the server refuses the request", async () => {
    serve({
      recap: () => {
        throw refused(403);
      },
    });
    const user = userEvent.setup();
    renderBars([series()]);

    await user.click(await screen.findByRole("button", BUTTON));

    expect(await screen.findByText("Couldn’t write a recap. Try again later.")).toBeInTheDocument();
  });
});

describe("the button on a title page", () => {
  it.each(["series", "movie"] as const)("shows on a %s page", async (type) => {
    serve();
    renderBars([makeItemDetail(type, { content_id: `${type}:one` })]);

    expect(await screen.findByRole("button", BUTTON)).toBeInTheDocument();
  });

  it("comes with a line that names the episode only for a viewer who has been away", async () => {
    let away = false;
    serve({ read: () => titleRead({ target: { ...target(0), catch_up_suggested: away } }) });
    const first = renderBars([series()]);
    await screen.findByRole("button", BUTTON);
    expect(screen.queryByText(/S12E10/), "the line for a viewer who watched lately").toBeNull();
    first.unmount();

    away = true;
    renderBars([series()]);

    expect(await screen.findByText(/S12E10/)).toBeInTheDocument();
  });

  it("is left out when no recap can be shown", async () => {
    serve({
      read: () => titleRead({ previously: { state: "empty", reason: "nothing_earlier" } }),
    });
    renderBars([series()], <ReadDrawn contentId={SERIES} />);
    await screen.findByText(ANSWERED);

    expect(
      screen.queryByRole("button", BUTTON),
      "the button when nothing can be recapped",
    ).toBeNull();
  });

  it("reads nothing and is left out when the server writes no recaps", async () => {
    serve({ recaps: false });
    renderBars([series()], <CapabilityDrawn />);
    await screen.findByText(CAPABILITY_ANSWERED);

    expect(calls(READ), "reads for a server that writes no recaps").toHaveLength(0);
    expect(
      screen.queryByRole("button", BUTTON),
      "the button for a server that writes no recaps",
    ).toBeNull();
  });

  it("reads nothing and is left out on a season's page", async () => {
    serve();
    renderBars([series(), makeItemDetail("season", { content_id: "season:other" })]);
    await screen.findByRole("button", BUTTON);

    expect(
      calls(READ).filter(([, args]) => args.path?.id === "season:other"),
      "reads for the season page",
    ).toHaveLength(0);
    expect(screen.getAllByRole("button", BUTTON), "the buttons on both pages").toHaveLength(1);
  });

  it("offers the line on the page of an episode the viewer has not started", async () => {
    serve({ read: () => titleRead({ target: { ...target(0), catch_up_suggested: true } }) });
    renderBars([], <WatchedActionBar item={makeItemDetail("episode", { content_id: EPISODE })} />);

    expect(await screen.findByText(/S12E10/)).toBeInTheDocument();
  });
});

describe("the dialog of a title page", () => {
  it("names the episode Play starts, from where the profile stopped", async () => {
    serve({
      read: () =>
        titleRead({ previously: previouslyReady, so_far: soFarReady, target: target(1213.4) }),
    });
    const user = userEvent.setup();
    renderBars([series()]);

    await user.click(await screen.findByRole("button", BUTTON));

    expect(await screen.findByRole("button", { name: "Resume S12E10" })).toBeInTheDocument();
    expect(screen.getByText("Before you resume S12E10 at 20:13")).toBeInTheDocument();
  });

  it("tells the season in order and opens an episode into its sentences and their lines", async () => {
    const detail = (number: number, title: string, text: string) => ({
      episode: { id: `episode:s12e${number}`, season: 12, number, title },
      events: [{ text, line: { text: `Said in E${number}.`, start_seconds: 125 } }],
    });
    serve({
      read: () =>
        titleRead({ previously: previouslyReady, so_far: soFarReady, target: target(1213.4) }),
      recapped: [
        detail(8, "The Race", "The north crew cheated at the start."),
        detail(7, "Episode 7", "The harbor flooded overnight."),
      ],
    });
    const user = userEvent.setup();
    renderBars([series()]);
    await user.click(await screen.findByRole("button", BUTTON));
    const race = await screen.findByRole("button", { name: /^Episode 8: The Race/ });

    expect(
      screen.getAllByRole("listitem").map((stop) => stop.textContent?.match(/^Episode \d+/)?.[0]),
      "the stops of the timeline",
    ).toEqual(["Episode 7", "Episode 8", "Episode 10"]);

    expect(screen.queryByText("Episode 7: Episode 7"), "an untitled episode").toBeNull();

    await user.click(race);
    await user.click(screen.getByRole("button", { name: "The north crew cheated at the start." }));

    expect(screen.getByText("Said in E8.")).toBeInTheDocument();
  });

  it("asks once to translate an episode the viewer opens", async () => {
    serve({
      read: () => titleRead({ previously: previouslyReady, target: target(0) }),
      recapped: [
        {
          episode: { id: "episode:s12e8", season: 12, number: 8, title: "The Race" },
          events: [{ text: "Die Crew hat betrogen.", line: { text: "Los!", start_seconds: 9 } }],
          translation: { state: "not_started", language: "en" },
        },
      ],
    });
    const user = userEvent.setup();
    renderBars([series()]);
    await user.click(await screen.findByRole("button", BUTTON));
    const race = await screen.findByRole("button", { name: /^Episode 8: The Race/ });
    const asks = () => posts().filter(([, args]) => args.body?.kind === "episode");
    expect(asks(), "requests before an episode is opened").toHaveLength(0);

    await user.click(race);
    await user.click(race);
    await user.click(race);

    expect(asks(), "requests after opening it twice").toHaveLength(1);
    expect(asks()[0]?.[1].body).toMatchObject({
      episode_id: "episode:s12e8",
      file_id: String(FILE),
    });
  });

  it("says Play, with the episode's title, for an episode not started", async () => {
    mocks.episodes[EPISODE] = { title: "Eight Crews Sail", season_number: 12, episode_number: 1 };
    serve({ read: premiereRead });
    const user = userEvent.setup();
    renderBars([series()]);

    await user.click(await screen.findByRole("button", BUTTON));

    expect(await screen.findByRole("button", { name: "Play S12E01" })).toBeInTheDocument();
    expect(screen.getByText("Before S12E01 · Eight Crews Sail")).toBeInTheDocument();
    expect(screen.getByText("This is the first episode of Season 12.")).toBeInTheDocument();
  });

  it("plays the episode and the file Play starts when its button is tapped", async () => {
    serve({
      read: () =>
        titleRead({ previously: previouslyReady, so_far: soFarReady, target: target(1213.4) }),
    });
    const user = userEvent.setup();
    renderBars([series()]);
    await user.click(await screen.findByRole("button", BUTTON));

    await user.click(await screen.findByRole("button", { name: "Resume S12E10" }));

    expect(mocks.startPlayback.mock.calls, "playbacks started by the button").toHaveLength(1);
    expect(mocks.startPlayback.mock.calls[0], "what the button starts").toMatchObject([
      { contentId: EPISODE, fileId: FILE },
      "viewer",
    ]);
  });

  // A watched mark and saved progress move what Play starts while the page stays open.
  it("plays what Play starts now, after a watched mark on the open page", async () => {
    const next = "episode:harbor-lights-s12e11";
    mocks.episodes[next] = { title: "Finale", season_number: 12, episode_number: 11 };
    let playing = target(0);
    serve({ read: () => titleRead({ previously: previouslyReady, target: playing }) });
    const user = userEvent.setup();
    // Beside the page, a read as the player makes it: it names what plays, so it is left alone.
    const { client } = renderBars([series()], <ReadDrawn contentId={EPISODE} />);
    await screen.findByRole("button", BUTTON);
    await screen.findByText(ANSWERED);
    const playerReads = () => calls(READ).filter(([, args]) => !args.query?.title_page).length;
    const before = playerReads();

    playing = { content_id: next, file_id: "48214", resume_seconds: 0 };
    await act(() => invalidateMediaSurfaceQueries(client, { itemId: SERIES }));
    await user.click(screen.getByRole("button", BUTTON));

    await waitFor(() =>
      expect(
        screen.queryByRole("button", { name: "Play S12E11" }),
        "Catch Me Up's Play after a watched mark",
      ).not.toBeNull(),
    );
    expect(playerReads(), "player reads after the mark").toBe(before);
  });

  it("reads last season only once its group is opened, naming no file", async () => {
    serve({ read: premiereRead });
    const user = userEvent.setup();
    renderBars([series()]);
    await user.click(await screen.findByRole("button", BUTTON));
    const group = await screen.findByRole("button", { name: /^Season 11/ });
    const lastSeasonReads = () =>
      calls(READ).filter(([, args]) => args.query?.open === "last_season");
    expect(lastSeasonReads(), "reads of last season while its group is closed").toHaveLength(0);

    await user.click(group);

    expect(await screen.findByText("The ship left port.")).toBeInTheDocument();
    expect(
      lastSeasonReads()[0]?.[1].query?.file_id,
      "the file the last season read names",
    ).toBeUndefined();
  });

  it("says last season is being written while its request is out", async () => {
    serve({ read: lastSeasonUnwritten, recap: () => new Promise(() => {}) });
    const user = userEvent.setup();
    renderBars([series()]);
    await user.click(await screen.findByRole("button", BUTTON));

    await user.click(await screen.findByRole("button", { name: /^Season 11/ }));

    expect(await screen.findByText("Writing last season’s recap…")).toBeInTheDocument();
  });

  it("says last season could not be written when its request is refused", async () => {
    serve({
      read: lastSeasonUnwritten,
      recap: () => {
        throw refused(403);
      },
    });
    const user = userEvent.setup();
    renderBars([series()]);
    await user.click(await screen.findByRole("button", BUTTON));

    await user.click(await screen.findByRole("button", { name: /^Season 11/ }));

    expect(await screen.findByText("Couldn’t write a recap. Try again later.")).toBeInTheDocument();
  });

  it.each(["request", "Show original"])(
    "explains when a movie loses its text subtitles during %s",
    async (action) => {
      const movie = makeItemDetail("movie", { content_id: "movie:one" });
      const empty = { state: "empty", reason: "not_an_episode" };
      const initial =
        action === "request"
          ? { state: "not_started" }
          : { ...soFarReady, translation: { state: "ready", language: "fr" } };
      serve({
        read: (query) =>
          titleRead({
            previously: empty,
            last_season: empty,
            so_far:
              query.original || posts().length
                ? { state: "empty", reason: "no_subtitles" }
                : initial,
            target: { content_id: movie.content_id, file_id: String(FILE), resume_seconds: 1213.4 },
          }),
      });
      const user = userEvent.setup();
      renderBars([movie]);

      await user.click(await screen.findByRole("button", BUTTON));
      if (action === "Show original") {
        await user.click(await screen.findByRole("button", { name: action }));
      }

      expect(await screen.findByText("No text subtitles for this video.")).toBeInTheDocument();
    },
  );

  it("shows when recaps turn off while reading the original of an earlier episode", async () => {
    const off = { state: "off" };
    serve({
      read: (query) =>
        titleRead({
          target: target(1213.4),
          previously: query.original
            ? off
            : { ...previouslyReady, translation: { state: "ready", language: "fr" } },
          last_season: query.original ? off : nothing,
          so_far: query.original ? off : { state: "empty", reason: "no_subtitles" },
        }),
    });
    const user = userEvent.setup();
    renderBars([series()]);

    await user.click(await screen.findByRole("button", BUTTON));
    await user.click(await screen.findByRole("button", { name: "Show original" }));

    expect(
      await screen.findByText("Recaps aren’t available for this library."),
    ).toBeInTheDocument();
  });

  it("starts the playback with the file and the picks the page's Play would", async () => {
    const movie = makeItemDetail("movie", { content_id: "movie:one" });
    serve({
      read: () =>
        titleRead({
          previously: previouslyReady,
          so_far: soFarReady,
          target: { content_id: movie.content_id, file_id: String(FILE), resume_seconds: 1213.4 },
        }),
    });
    const user = userEvent.setup();
    renderBars([movie], null, {
      selectedVersion: { file_id: PICKED_FILE } as FileVersion,
      versionPicked: true,
      audioSelectionMode: "explicit",
      explicitAudioTrackIndex: 3,
      prePlaySubtitleMode: "explicit",
      explicitSubtitleSelection: SUBTITLE,
    });
    await user.click(await screen.findByRole("button", BUTTON));

    await user.click(await screen.findByRole("button", { name: "Resume" }));

    const started = mocks.startPlayback.mock.calls[0]?.[0];
    expect(started?.fileId, "the file the button starts for a version the page picked").toBe(
      PICKED_FILE,
    );
    expect(started, "the picks the button starts with").toMatchObject({
      audioTrackIndex: 3,
      prePlaySubtitleMode: "explicit",
      prePlaySubtitleSelection: SUBTITLE,
      versionPicked: true,
    });
  });
});
