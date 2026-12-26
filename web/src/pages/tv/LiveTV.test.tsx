import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";
import { v2Problem } from "@/api/v2/problems.test-support";
import {
  card,
  channel,
  cleanupLiveTVHarness,
  inUse,
  lineup,
  iso,
  MINUTE,
  renderLiveTV,
  resetLiveTVHarness,
  server,
  slot,
} from "./LiveTV.test-support";
import { rememberOnNowLayout } from "@/lib/tv/guideView";
import LiveTV from "./LiveTV";

// The harness is in LiveTV.test-support.tsx; the mocks are declared here
// because vi.mock applies to the file that calls it.
vi.mock("sonner", async () => (await import("./LiveTV.test-support")).sonnerMock());
vi.mock("@/api/v2/tv", async (importOriginal) =>
  (await import("./LiveTV.test-support")).tvApiMock(importOriginal),
);
vi.mock("@/hooks/queries/settingValues", async () =>
  (await import("./LiveTV.test-support")).settingValuesMock(),
);
vi.mock("@/hooks/useCurrentProfile", async () =>
  (await import("./LiveTV.test-support")).currentProfileMock(),
);
vi.mock("@/hooks/useTVTimeZone", async () =>
  (await import("./LiveTV.test-support")).tvTimeZoneMock(),
);
vi.mock("@/components/tv/CollectionsDialog", async () =>
  (await import("./LiveTV.test-support")).collectionsDialogMock(),
);
vi.mock("@/components/tv/TimeZoneDialog", async () =>
  (await import("./LiveTV.test-support")).timeZoneDialogMock(),
);
vi.mock("@tanstack/react-virtual", async () =>
  (await import("./LiveTV.test-support")).virtualMock(),
);

const renderPage = (entry?: string) => renderLiveTV(<LiveTV />, entry);

beforeEach(resetLiveTVHarness);
afterEach(cleanupLiveTVHarness);

describe("On Now", () => {
  it("draws each channel's card from what it shows now", async () => {
    renderPage();

    const film = within(await card("The Glass Horizon"));
    expect(film.getByText("Cinema One")).toBeInTheDocument();
    expect(film.getByText("Science Fiction · Thriller · PG-13")).toBeInTheDocument();
    expect(film.getByText("1h 20m left")).toBeInTheDocument();
    expect(film.getByText("Velvet Meridian")).toBeInTheDocument();
    // 45 of 125 minutes in.
    const progress = film.getByRole("progressbar", { name: "Progress of The Glass Horizon" });
    expect(progress).toHaveAttribute("aria-valuenow", "36");
    expect(progress).toHaveAttribute("aria-valuetext", "1h 20m left");
    // The picture is the one way in to the channel; nothing else on the card watches it.
    expect(film.getAllByRole("link")).toHaveLength(1);
    expect(film.getByRole("link", { name: "Watch 1 Cinema One" })).toHaveAttribute(
      "href",
      "/live/watch/ch-1",
    );
    // Its program has no picture: the channel's color and initials stand in.
    expect(film.getByTestId("artwork-channel-fallback")).toHaveTextContent("CO");
    expect(film.getByTestId("artwork-channel-fallback")).toHaveAttribute(
      "data-channel-color",
      "indigo",
    );

    // An episode is headed by its series; its own number and title tell it apart.
    const episode = within(await card("Harbor of Salt"));
    expect(episode.getByText("S2:E6 · The Lighthouse")).toBeInTheDocument();
    expect(episode.getByText("Nothing scheduled next")).toBeInTheDocument();
  });

  it("keeps a channel with nothing to play in its place, and says so", async () => {
    renderPage();

    const idle = within(await card("Nothing is on right now"));
    expect(idle.getByText("Quiet Signal")).toBeInTheDocument();
    expect(idle.getByText("Off air")).toBeInTheDocument();
    expect(idle.queryByRole("progressbar")).toBeNull();
    // It still opens: the channel starts by itself when something comes on.
    expect(idle.getByRole("link", { name: "Watch 3 Quiet Signal" })).toHaveAttribute(
      "href",
      "/live/watch/ch-3",
    );
    // There is nothing to say more about.
    expect(idle.queryByRole("button", { name: /^Details/ })).toBeNull();
  });

  it("shows that it is loading, then what failed with a way to ask again", async () => {
    let answer = () => {};
    server.onNowGate = new Promise<void>((resolve) => (answer = resolve));
    server.onNowError = new Error("the server is away");
    renderPage();
    expect(await screen.findByRole("status", { name: "Loading what’s on…" })).toBeInTheDocument();

    // The read is tried again twice before it gives up.
    answer();
    const failure = within(await screen.findByRole("alert", {}, { timeout: 8000 }));
    expect(screen.queryByRole("status", { name: "Loading what’s on…" })).toBeNull();

    server.onNowError = null;
    fireEvent.click(failure.getByRole("button", { name: "Try again" }));
    await card("The Glass Horizon");
    expect(screen.queryByRole("alert")).toBeNull();
  }, 15_000);

  it("says what it could not load, not the server's words, when every try is refused for its cursor", async () => {
    // A block's page cut short goes on by its cursor; here the lineup keeps
    // changing under the read, and every try is refused.
    server.onNowError = v2Problem(
      400,
      "invalid_cursor",
      "The cursor is older than a read of what is on now may be continued; start again from the first page.",
    );
    renderPage();

    const failure = within(await screen.findByRole("alert", {}, { timeout: 8000 }));
    // Not the server's sentence about cursors, which means nothing to a viewer.
    expect(failure.getByText("Couldn’t load what’s on.")).toBeInTheDocument();
    expect(failure.queryByText(/cursor/i)).toBeNull();
    expect(failure.getByRole("button", { name: "Try again" })).toBeInTheDocument();
  }, 15_000);

  it("gives a program inside one minute its seconds where a line shows its times", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const now = Date.parse("2026-01-02T18:10:20.000Z");
    vi.setSystemTime(now);
    rememberOnNowLayout("profile-1", "list");
    server.onNow = [
      [
        {
          channel: channel("ch-6", "Short Cuts", "6"),
          now: slot("Paper Lanterns", now - 15_000, now + 25_000),
        },
      ],
    ];
    renderPage();

    const row = within(await card("Paper Lanterns"));
    // 6:10:05 PM to 6:10:45 PM: never the same time twice.
    expect(row.getByText("6:10:05 PM – 6:10:45 PM")).toBeInTheDocument();
    expect(row.queryByText("6:10 PM – 6:10 PM")).toBeNull();
    expect(row.getAllByText("1m left").length).toBeGreaterThan(0);
  });

  it("says so when the profile has no channels", async () => {
    // A restricted profile is listed only the channels it may watch: here, none.
    server.onNow = [[]];
    server.collections = [];
    renderPage();

    expect(await screen.findByText("No channels yet")).toBeInTheDocument();
    expect(screen.queryByRole("article")).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("is unavailable to a profile that may not watch TV channels", async () => {
    server.allowed = false;
    renderPage();

    expect(await screen.findByText("Live isn’t available")).toBeInTheDocument();
    expect(server.onNowQueries).toHaveLength(0);
  });

  it("lists the channels as cards, shelves or a list, and remembers the choice", async () => {
    const first = renderPage();
    await card("The Glass Horizon");
    const layout = () => within(screen.getByRole("group", { name: "Layout" }));
    // A short lineup opens as cards.
    expect(layout().getByRole("button", { name: "Cards" })).toHaveAttribute("aria-pressed", "true");

    fireEvent.click(layout().getByRole("button", { name: "List" }));
    const row = within(await card("The Glass Horizon"));
    expect(screen.getAllByRole("article")).toHaveLength(3);
    // A line has room for the times a card leaves out.
    expect(row.getByText(/ – /)).toBeInTheDocument();
    expect(row.getByRole("link", { name: "Watch 1 Cinema One" })).toBeInTheDocument();
    expect(row.getByRole("button", { name: "Details of The Glass Horizon" })).toBeInTheDocument();

    // Shelves: one row of cards per collection, then the channels in none.
    fireEvent.click(layout().getByRole("button", { name: "Shelves" }));
    const movies = within(await screen.findByRole("region", { name: "Movies" }));
    // A shelf reads its first cards by itself.
    expect(await movies.findAllByRole("article")).toHaveLength(1);
    expect(movies.getByRole("article", { name: "The Glass Horizon" })).toBeInTheDocument();
    const rest = within(screen.getByRole("region", { name: "Other channels" }));
    expect(rest.getAllByRole("article")).toHaveLength(2);
    expect(screen.queryByRole("region", { name: "Favorites" })).toBeNull();

    first.unmount();
    renderPage();
    await card("The Glass Horizon");
    expect(layout().getByRole("button", { name: "Shelves" })).toHaveAttribute(
      "aria-pressed",
      "true",
    );
  });

  it("opens a long lineup in shelves, favorites first, and narrows to a shelf from See all", async () => {
    const many = Array.from({ length: 44 }, (_, index) => ({
      channel: channel(`m-${index}`, `Movie Channel ${index}`, String(200 + index), {
        favorite: index < 2,
      }),
      now: slot(`Feature ${index}`, Date.now() - 10 * MINUTE, Date.now() + 50 * MINUTE),
    }));
    server.onNow = [many];
    server.collections = [
      {
        id: "col-m",
        name: "Movies",
        channel_ids: many.map((item) => item.channel.id),
        hidden: false,
      },
    ];
    renderPage();
    await screen.findAllByRole("article", { name: "Feature 0" });

    expect(
      within(screen.getByRole("group", { name: "Layout" })).getByRole("button", {
        name: "Shelves",
      }),
    ).toHaveAttribute("aria-pressed", "true");
    const shelves = screen.getAllByTestId("on-now-shelf");
    expect(shelves.map((shelf) => shelf.getAttribute("aria-label"))).toEqual([
      "Favorites",
      "Movies",
    ]);
    // A shelf draws its first eight channels; See all has the rest.
    expect(within(shelves[0]!).getAllByRole("article")).toHaveLength(2);
    expect(within(shelves[1]!).getAllByRole("article")).toHaveLength(8);
    expect(within(shelves[0]!).queryByRole("button", { name: /^See/ })).toBeNull();

    const seeAll = within(shelves[1]!).getByRole("button", {
      name: "See all 44 channels in Movies",
    });
    expect(seeAll).toHaveTextContent("See all 44");
    fireEvent.click(seeAll);

    // The collection's filter is on, and a filtered lineup is not shelved.
    await waitFor(() =>
      expect(server.onNowQueries.at(-1)).toMatchObject({ collection_id: "col-m" }),
    );
    expect(inUse()).toBe("Movies");
    await waitFor(() => expect(screen.queryAllByTestId("on-now-shelf")).toHaveLength(0));
    expect(screen.getAllByRole("article")).toHaveLength(24);
  });

  it("draws every channel that is in no collection, a screenful at a time, under the shelves", async () => {
    const at = Date.now();
    const item = (id: string, title: string, number: number) => ({
      channel: channel(id, `Channel ${id}`, String(number)),
      now: slot(title, at - 10 * MINUTE, at + 50 * MINUTE),
    });
    const movies = Array.from({ length: 12 }, (_, index) =>
      item(`m-${index}`, `Feature ${index}`, 200 + index),
    );
    const loose = Array.from({ length: 30 }, (_, index) =>
      item(`o-${index}`, `Loose ${index}`, 300 + index),
    );
    server.onNow = [[...movies, ...loose]];
    server.collections = [
      {
        id: "col-m",
        name: "Movies",
        channel_ids: movies.map((entry) => entry.channel.id),
        hidden: false,
      },
    ];
    renderPage();
    await screen.findByRole("article", { name: "Feature 0" });
    const shelf = (name: string) => within(screen.getByRole("region", { name }));

    // 42 channels open in shelves. A collection has See all for its rest.
    expect(shelf("Movies").getAllByRole("article")).toHaveLength(8);
    expect(
      shelf("Movies").getByRole("button", { name: "See all 12 channels in Movies" }),
    ).toBeInTheDocument();
    // The channels in none have no filter to go to: they are all drawn here.
    expect(shelf("Other channels").getAllByRole("article")).toHaveLength(24);
    expect(shelf("Other channels").queryByRole("article", { name: "Loose 29" })).toBeNull();

    fireEvent.click(screen.getByRole("button", { name: "Show more channels" }));

    expect(shelf("Other channels").getAllByRole("article")).toHaveLength(30);
    expect(shelf("Other channels").getByRole("article", { name: "Loose 29" })).toBeInTheDocument();
    expect(screen.queryByRole("button", { name: "Show more channels" })).toBeNull();
    // Every shelf with more than it shows had a way to its rest.
    expect(shelf("Movies").getAllByRole("article")).toHaveLength(8);
  });

  it("shows no time left, and no live details, for a program that has just ended", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const at = Date.parse("2026-01-02T18:10:00.000Z");
    vi.setSystemTime(at);
    // The read answered just before the program's end, and the next one hangs.
    server.onNow = [
      [
        {
          channel: channel("ch-1", "Cinema One", "1"),
          now: slot("The Glass Horizon", at - 60 * MINUTE, at + 5_000, { overview: "A film." }),
        },
      ],
    ];
    renderPage();
    const film = await card("The Glass Horizon");
    expect(within(film).getByText("1m left")).toBeInTheDocument();
    server.onNowGate = new Promise<void>(() => {});

    await act(() => vi.advanceTimersByTimeAsync(40_000));

    // No chip at all, not an empty one; no bar holding at full.
    expect(within(film).queryByText(/left$/)).toBeNull();
    expect(
      [...film.querySelectorAll("span")].filter(
        (chip) => chip.className.includes("bg-black/70") && chip.textContent === "",
      ),
    ).toHaveLength(0);
    expect(within(film).queryByRole("progressbar")).toBeNull();

    fireEvent.click(within(film).getByRole("button", { name: "Details of The Glass Horizon" }));
    const details = within(await screen.findByRole("dialog", { name: "Program details" }));
    expect(details.getByRole("heading", { name: "The Glass Horizon" })).toBeInTheDocument();
    expect(details.queryByText("On now")).toBeNull();
    expect(details.queryByRole("progressbar")).toBeNull();
  });

  it("keeps the star on every line of the list at every width", async () => {
    rememberOnNowLayout("profile-1", "list");
    renderPage();

    // A channel with nothing on has no details: the star is its only action but Watch.
    const idle = within(await card("Nothing is on right now"));
    const star = idle.getByRole("button", { name: "Add 3 Quiet Signal to favorites" });
    expect(star.className).not.toMatch(/hidden/);
    expect(idle.queryByRole("button", { name: /^Details/ })).toBeNull();
    const film = within(await card("The Glass Horizon"));
    expect(
      film.getByRole("button", { name: "Add 1 Cinema One to favorites" }).className,
    ).not.toMatch(/hidden/);
  });

  it("offers the way back to the channel this device watched last, except while searching", async () => {
    server.lastChannel = "ch-2";
    renderPage();
    await card("The Glass Horizon");

    const stage = within(screen.getByText("Continue watching").closest("section")!);
    expect(stage.getByRole("heading", { level: 2 })).toHaveTextContent("Harbor of Salt");
    expect(stage.getByText("S2:E6 · The Lighthouse")).toBeInTheDocument();
    expect(stage.getByRole("progressbar")).toHaveAttribute("aria-valuenow", "50");
    const resume = stage.getByRole("link", { name: "Resume 2 Prestige Drama" });
    expect(resume).toHaveTextContent("Resume");
    expect(resume).toHaveAttribute("href", "/live/watch/ch-2");

    fireEvent.click(stage.getByRole("button", { name: "Details of Harbor of Salt" }));
    expect(await screen.findByRole("dialog", { name: "Program details" })).toBeInTheDocument();
    fireEvent.keyDown(screen.getByRole("dialog"), { key: "Escape" });
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());

    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "glass" } });
    await waitFor(() => expect(screen.queryByText("Continue watching")).toBeNull());
  });

  it("turns the star at once and writes the favorite", async () => {
    // The write has not answered yet: the star does not wait for it.
    server.setFavorite.mockReturnValue(new Promise<void>(() => {}));
    renderPage();
    const drama = within(await card("Harbor of Salt"));

    fireEvent.click(drama.getByRole("button", { name: "Add 2 Prestige Drama to favorites" }));

    expect(
      await drama.findByRole("button", { name: "Remove 2 Prestige Drama from favorites" }),
    ).toHaveAttribute("aria-pressed", "true");
    expect(server.setFavorite).toHaveBeenCalledExactlyOnceWith("ch-2", true);
  });

  it("reads a block for the first screenful, and draws a long lineup a screenful at a time", async () => {
    const [film, drama] = lineup();
    const more = Array.from({ length: 30 }, (_, index) => ({
      channel: channel(`x-${index}`, `Extra ${index}`, String(100 + index)),
      reason: "no_program" as const,
    }));
    server.onNow = [
      [film!, ...more.slice(0, 20)],
      [...more.slice(20), drama!],
    ];
    renderPage();
    await card("The Glass Horizon");

    // One read opened at the list's start holds the first screenful, and more.
    await waitFor(() => expect(server.onNowQueries).toHaveLength(1));
    expect(server.onNowQueries[0]).toMatchObject({ limit: 50 });
    expect(server.onNowQueries[0]).not.toHaveProperty("cursor");
    // 32 channels; the first 24 are drawn.
    expect(screen.getAllByRole("article")).toHaveLength(24);
    expect(screen.queryByRole("article", { name: "Harbor of Salt" })).toBeNull();

    fireEvent.click(await screen.findByRole("button", { name: "Show more channels" }));

    await card("Harbor of Salt");
    expect(screen.getAllByRole("article")).toHaveLength(32);
    expect(screen.queryByRole("button", { name: "Show more channels" })).toBeNull();
    expect(server.onNowQueries).toHaveLength(1);
  });

  it("searches the whole lineup, by channel or by what is on now or later", async () => {
    const [film, drama, idle] = lineup();
    server.onNow = [[film!, idle!], [drama!]];
    renderPage();
    await card("The Glass Horizon");

    server.found.set(drama!.channel.id, {
      by: "upcoming",
      program_id: "p-1",
      program_title: "The Lighthouse",
      program_start_at: iso(Date.now() + 5 * MINUTE),
      program_end_at: iso(Date.now() + 65 * MINUTE),
    });
    fireEvent.change(screen.getByRole("searchbox", { name: "Search channels and shows" }), {
      target: { value: "lighthouse" },
    });

    // The card shows what is on, and why it is listed: the later program, which leads to the guide.
    const found = within(await card("Harbor of Salt"));
    expect(screen.queryByRole("article", { name: "The Glass Horizon" })).toBeNull();
    const link = found.getByRole("link", { name: /^Show The Lighthouse in the guide/ });
    expect(new URL(link.getAttribute("href")!, "http://x").searchParams.get("channel")).toBe(
      drama!.channel.id,
    );

    fireEvent.change(screen.getByRole("searchbox"), { target: { value: "no such show" } });
    expect(await screen.findByText("No channels match your search")).toBeInTheDocument();
  });

  it("names a channel without listings once, and says nothing of what is on or next", async () => {
    const [film] = lineup();
    const later = slot("Harbour Tonight", Date.now() + 50 * MINUTE, Date.now() + 90 * MINUTE);
    server.onNow = [
      [
        {
          ...film!,
          // The server's title for such time is the channel's own name.
          now: {
            program: {
              ...slot(film!.channel.name, Date.now() - 50 * MINUTE, Date.now() + 50 * MINUTE)
                .program,
              listing: "none",
            },
          },
          next: later,
        },
      ],
    ];
    renderPage();
    const quiet = within(await card("No listings"));
    expect(quiet.getAllByText(film!.channel.name)).toHaveLength(1);
    expect(quiet.queryByText("Up next")).toBeNull();
    expect(quiet.queryByText(/left$/)).toBeNull();
    // The channel plays like any other.
    expect(quiet.getByRole("link", { name: /^Watch / })).toBeInTheDocument();
  });

  it("reads again when the first program on screen ends, and keeps the cards until the answer", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    const start = Date.now();
    renderPage();
    await card("Harbor of Salt");
    expect(server.onNowQueries).toHaveLength(1);

    // Short of the drama's end in 30 minutes, nothing is asked.
    await act(() => vi.advanceTimersByTimeAsync(29 * MINUTE));
    expect(server.onNowQueries).toHaveLength(1);

    // At its end the channel has moved on; the answer takes a while to come.
    let answer = () => {};
    server.onNowGate = new Promise<void>((resolve) => (answer = resolve));
    const [film, , idle] = lineup(start);
    server.onNow = [
      [
        film!,
        {
          channel: channel("ch-2", "Prestige Drama", "2"),
          now: slot("Low Tide", start + 30 * MINUTE, start + 90 * MINUTE),
        },
        idle!,
      ],
    ];
    await act(() => vi.advanceTimersByTimeAsync(2 * MINUTE));
    expect(server.onNowQueries).toHaveLength(2);
    expect(screen.getByRole("article", { name: "Harbor of Salt" })).toBeInTheDocument();

    answer();
    await card("Low Tide");
    expect(screen.queryByRole("article", { name: "Harbor of Salt" })).toBeNull();
  });

  it("opens more about a program from its card", async () => {
    renderPage();
    const film = within(await card("The Glass Horizon"));
    const opener = film.getByRole("button", { name: "Details of The Glass Horizon" });
    act(() => opener.focus());

    fireEvent.click(opener);

    const panel = within(await screen.findByRole("dialog", { name: "Program details" }));
    expect(panel.getByRole("heading", { name: "The Glass Horizon" })).toBeInTheDocument();
    expect(panel.getByText("On now")).toBeInTheDocument();
    expect(
      panel.getByText("An orbital weather array records echoes from the future."),
    ).toBeInTheDocument();
    expect(panel.getByRole("link", { name: "Open in library" })).toHaveAttribute(
      "href",
      "/item/item-The%20Glass%20Horizon",
    );
    // What On Now says follows, while the channel's own row has not answered.
    expect(panel.getByText("Up next on 1 Cinema One")).toBeInTheDocument();
    expect(panel.getByText("Velvet Meridian")).toBeInTheDocument();
    // The close button sits on the picture: it carries its own dark backing.
    const close = panel.getByRole("button", { name: "Close" });
    expect(close.className).toContain("bg-black/70");
    expect(close.className).toContain("text-white");

    fireEvent.click(close);
    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    expect(opener).toHaveFocus();
  });

  it("keeps focus in the view when the details close and nothing they came from is left", async () => {
    renderPage();
    const film = within(await card("The Glass Horizon"));
    const opener = film.getByRole("button", { name: "Details of The Glass Horizon" });
    act(() => opener.focus());
    fireEvent.click(opener);
    const sheet = within(await screen.findByRole("dialog", { name: "Program details" }));

    // The lineup empties under the open sheet, as when the last favorite is turned off.
    server.onNow = [[]];
    fireEvent.change(screen.getByRole("searchbox", { hidden: true }), {
      target: { value: "no such show" },
    });
    await waitFor(() => expect(screen.queryByRole("article", { hidden: true })).toBeNull());
    fireEvent.click(sheet.getByRole("button", { name: "Close" }));

    await waitFor(() => expect(screen.queryByRole("dialog")).toBeNull());
    // No card and no link is left: the view itself takes focus, not the page.
    // It says nothing matches once the server has answered the search.
    const empty = await screen.findByText("No channels match your search");
    expect(document.activeElement).not.toBe(document.body);
    expect(document.activeElement).toContainElement(empty);
  });

  it("lists what follows from the channel's own read once it answers", async () => {
    const now = Date.now();
    const channels = lineup(now);
    const [film] = channels;
    server.onNow = [channels];
    server.channelOnNow.set("ch-1", () => ({
      ...film!,
      upcoming: [
        film!.next!,
        slot("Paper Cities", now + 185 * MINUTE, now + 240 * MINUTE),
        slot("Salt Roads", now + 240 * MINUTE, now + 300 * MINUTE),
        slot("Further On", now + 300 * MINUTE, now + 360 * MINUTE),
      ],
    }));
    renderPage();
    const filmCard = within(await card("The Glass Horizon"));

    fireEvent.click(filmCard.getByRole("button", { name: "Details of The Glass Horizon" }));

    const panel = within(await screen.findByRole("dialog", { name: "Program details" }));
    expect(await panel.findByText("Paper Cities")).toBeInTheDocument();
    expect(panel.getByText("Velvet Meridian")).toBeInTheDocument();
    expect(panel.getByText("Salt Roads")).toBeInTheDocument();
    // Three are listed.
    expect(panel.queryByText("Further On")).toBeNull();
    // One read, for that channel only, and not of the guide.
    expect(server.channelQueries).toHaveLength(1);
    expect(server.channelQueries[0]).toMatchObject({ channel_id: "ch-1", upcoming: 5 });
    expect(server.guideQueries).toHaveLength(0);
  });
});

describe("the Live page", () => {
  type MutateResult = Promise<void>;

  it("says which day and time zone its times are in", async () => {
    vi.useFakeTimers({ shouldAdvanceTime: true });
    vi.setSystemTime(Date.parse("2026-01-02T18:10:00.000Z"));
    renderPage();
    await card("The Glass Horizon");

    expect(screen.getByText("Friday, January 2 · 6:10 PM")).toBeInTheDocument();
    expect(
      screen.getByRole("button", { name: "Times in Coordinated Universal Time" }),
    ).toBeInTheDocument();
  });

  it("hides a collection with an Undo that says where to go afterwards", async () => {
    renderPage("/live?collection=col-1");
    fireEvent.click(await screen.findByRole("button", { name: "Hide collection" }));

    await waitFor(() => expect(server.toastSuccess).toHaveBeenCalled());
    expect(server.setHidden).toHaveBeenCalledWith("col-1", true);
    const [message, options] = server.toastSuccess.mock.calls[0]!;
    expect(message).toBe("Movies is hidden from your guide.");
    expect(options.description).toBe("Collections can show it again later.");
    // Long enough to read and reach.
    expect(options.duration).toBeGreaterThanOrEqual(10_000);

    options.action.onClick();
    await waitFor(() => expect(server.setHidden).toHaveBeenLastCalledWith("col-1", false));
  });

  it("drops the hidden collection's filter at once, and puts it back if the write fails", async () => {
    let fail = (_error: Error) => {};
    server.setHidden.mockReturnValue(
      new Promise<void>((_resolve, reject) => (fail = reject)) as MutateResult,
    );
    renderPage("/live?collection=col-1");
    await waitFor(() => expect(inUse()).toBe("Movies"));
    expect(server.onNowQueries.at(-1)).toMatchObject({ collection_id: "col-1" });

    fireEvent.click(screen.getByRole("button", { name: "Hide collection" }));
    // No read is made for a collection that is being hidden.
    expect(inUse()).toBeNull();

    await act(async () => fail(new Error("offline")));
    await waitFor(() => expect(inUse()).toBe("Movies"));
    expect(server.toastError).toHaveBeenCalledOnce();
  });

  it("says so when Undo fails, and names the way back", async () => {
    renderPage("/live?collection=col-1");
    fireEvent.click(await screen.findByRole("button", { name: "Hide collection" }));
    await waitFor(() => expect(server.toastSuccess).toHaveBeenCalled());
    server.setHidden.mockRejectedValue(new Error("offline"));

    server.toastSuccess.mock.calls[0]![1].action.onClick();

    await waitFor(() =>
      expect(server.toastError).toHaveBeenCalledExactlyOnceWith(
        "Couldn’t show Movies again. Turn it back on in Collections.",
      ),
    );
  });
});
