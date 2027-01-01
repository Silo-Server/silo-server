import { act, fireEvent, screen, waitFor, within } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import { v2Problem } from "@/api/v2/problems.test-support";
import {
  card,
  cleanupLiveTVHarness,
  lineup,
  renderLiveTV,
  resetLiveTVHarness,
  server,
} from "@/pages/tv/LiveTV.test-support";

import { HomeOnNowRow } from "./HomeOnNowRow";

vi.mock("sonner", async () => (await import("@/pages/tv/LiveTV.test-support")).sonnerMock());
vi.mock("@/api/v2/tv", async (importOriginal) =>
  (await import("@/pages/tv/LiveTV.test-support")).tvApiMock(importOriginal),
);
vi.mock("@/hooks/useCurrentProfile", async () =>
  (await import("@/pages/tv/LiveTV.test-support")).currentProfileMock(),
);
vi.mock("@/hooks/useTVTimeZone", async () =>
  (await import("@/pages/tv/LiveTV.test-support")).tvTimeZoneMock(),
);
// The real refresh, with what each render asked of it kept to read back.
const refreshAsks = vi.hoisted(() => [] as { enabled?: boolean }[]);
vi.mock("@/hooks/useRefreshAt", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@/hooks/useRefreshAt")>();
  return {
    ...actual,
    useRefreshAt: (...args: Parameters<typeof actual.useRefreshAt>) => {
      refreshAsks.push(args[2] ?? {});
      return actual.useRefreshAt(...args);
    },
  };
});

/**
 * An IntersectionObserver as a browser has one: it reports an element only
 * once it is observed, and again when it comes on or goes off screen. jsdom
 * has none, which a hook reads as "near" from the first render, hiding an
 * element that is never observed.
 */
let onScreen = true;
const observers = new Set<BrowserLikeObserver>();
class BrowserLikeObserver {
  private readonly targets = new Set<Element>();
  constructor(private readonly report: IntersectionObserverCallback) {
    observers.add(this);
  }
  observe(target: Element) {
    this.targets.add(target);
    setTimeout(() => this.tell());
  }
  tell() {
    this.report(
      [...this.targets].map(
        (target) => ({ target, isIntersecting: onScreen }) as IntersectionObserverEntry,
      ),
      this as unknown as IntersectionObserver,
    );
  }
  unobserve(target: Element) {
    this.targets.delete(target);
  }
  disconnect() {
    this.targets.clear();
    observers.delete(this);
  }
  takeRecords() {
    return [];
  }
}

/** Scrolls every observed element on or off screen. */
function scrollRowTo(shown: boolean) {
  onScreen = shown;
  act(() => observers.forEach((observer) => observer.tell()));
}

beforeEach(() => {
  resetLiveTVHarness();
  onScreen = true;
  observers.clear();
  refreshAsks.length = 0;
  vi.stubGlobal("IntersectionObserver", BrowserLikeObserver);
});
afterEach(() => {
  cleanupLiveTVHarness();
  vi.unstubAllGlobals();
});

const row = () => screen.queryByTestId("home-on-now-row");
/** The default lineup with each channel changed so. */
const lineupWith = (change: Record<string, unknown>) =>
  lineup().map((item) => ({ ...item, channel: { ...item.channel, ...change } }));

/** The data of every cached query whose key ends in `tail`. */
function queriesEndingIn(tail: string): unknown[] {
  return server
    .queryClient!.getQueryCache()
    .getAll()
    .filter((query) => query.queryKey.at(-1) === tail)
    .map((query) => query.state.data);
}

/** The cached queries that settled on an error. */
function failedQueries() {
  return server
    .queryClient!.getQueryCache()
    .getAll()
    .filter((query) => query.state.status === "error");
}

describe("an On Now row on Home", () => {
  it("shows what the favorites have on, a card tunes, and See all opens Live on them", async () => {
    server.onNow = [lineupWith({ favorite: true })];
    renderLiveTV(
      <HomeOnNowRow limit={8} title="My channels now" source={{ source: "favorites" }} />,
      "/",
    );
    const first = await card("The Glass Horizon");
    expect(within(row()!).getByRole("heading", { name: "My channels now" })).toBeInTheDocument();
    expect(server.onNowQueries.at(-1)).toMatchObject({ favorites_only: true });
    // The card's picture is the way in: it watches the channel.
    expect(within(first).getAllByRole("link")[0]!.getAttribute("href")).toMatch(/^\/live\/watch\//);
    expect(within(row()!).getByRole("link", { name: /^See all/ })).toHaveAttribute(
      "href",
      "/live?view=on-now&show=favorites",
    );
  });

  it("reads a group's channels and opens Live on that group", async () => {
    server.onNow = [lineupWith({ group: "News & Weather" })];
    renderLiveTV(
      <HomeOnNowRow
        limit={8}
        title="News now"
        source={{ source: "group", group: "News & Weather" }}
      />,
      "/",
    );
    await card("The Glass Horizon");
    expect(server.onNowQueries.at(-1)).toMatchObject({ group: "News & Weather" });
    expect(within(row()!).getByRole("link", { name: /^See all/ })).toHaveAttribute(
      "href",
      "/live?view=on-now&group=News+%26+Weather",
    );
  });

  it("is not drawn for a profile that may not watch live TV, and reads nothing", async () => {
    server.allowed = false;
    renderLiveTV(<HomeOnNowRow limit={8} title="On now" source={{ source: "favorites" }} />, "/");
    await waitFor(() =>
      expect(queriesEndingIn("capabilities")).toMatchObject([{ allowed: false }]),
    );
    expect(row()).toBeNull();
    expect(server.onNowQueries).toHaveLength(0);
  });

  it("is not drawn, and says nothing, for a collection the profile is not shown", async () => {
    renderLiveTV(
      <HomeOnNowRow
        limit={8}
        title="Not mine"
        source={{ source: "collection", collection_id: "col-unshown" }}
      />,
      "/",
    );
    await waitFor(() => expect(server.onNowQueries.length).toBeGreaterThan(0));
    // The fake answers 404 as the server does; wait until the row has had it.
    await waitFor(() => expect(failedQueries()).not.toHaveLength(0));
    expect(row()).toBeNull();
    expect(screen.queryByRole("alert")).toBeNull();
  });

  it("takes no room until it has cards where none stood last time, and says once it has read them", async () => {
    server.onNow = [lineupWith({ favorite: true })];
    let answer = () => {};
    server.onNowGate = new Promise<void>((resolve) => (answer = resolve));
    const onRead = vi.fn();
    renderLiveTV(
      <HomeOnNowRow
        limit={8}
        title="On now"
        source={{ source: "favorites" }}
        held={false}
        onRead={onRead}
      />,
      "/",
    );
    await waitFor(() => expect(server.onNowQueries.length).toBeGreaterThan(0));
    expect(row()).toBeNull();
    expect(onRead).not.toHaveBeenCalled();
    answer();
    await card("The Glass Horizon");
    expect(onRead).toHaveBeenCalledExactlyOnceWith(true);
  });

  it("is not drawn when its channels come to none", async () => {
    server.onNow = [];
    renderLiveTV(
      <HomeOnNowRow
        limit={8}
        title="On now"
        source={{ source: "collection", collection_id: "col-1" }}
      />,
      "/",
    );
    await waitFor(() => expect(server.onNowQueries.length).toBeGreaterThan(0));
    await waitFor(() => expect(row()).toBeNull());
  });
  it("reads nothing while it is off screen, and its channels once it comes near", async () => {
    server.onNow = [lineupWith({ favorite: true })];
    onScreen = false;
    renderLiveTV(<HomeOnNowRow limit={8} title="On now" source={{ source: "favorites" }} />, "/");
    await waitFor(() => expect(queriesEndingIn("capabilities")).toMatchObject([{ allowed: true }]));
    await waitFor(() => expect(row()).not.toBeNull());
    expect(server.onNowQueries).toHaveLength(0);
    scrollRowTo(true);
    await card("The Glass Horizon");
    expect(server.onNowQueries.length).toBeGreaterThan(0);
  });

  it("says a read failed, and Retry reads it again", async () => {
    server.onNow = [lineupWith({ favorite: true })];
    server.onNowError = v2Problem(500, "internal_error", "Synthetic failure.");
    renderLiveTV(<HomeOnNowRow limit={8} title="On now" source={{ source: "favorites" }} />, "/");
    // A failed read is tried twice more (retryTVRead) before the row says so.
    const alert = await screen.findByRole("alert", {}, { timeout: 10_000 });
    server.onNowError = null;
    fireEvent.click(within(alert).getByRole("button"));
    await card("The Glass Horizon");
    expect(screen.queryByRole("alert")).toBeNull();
  }, 15_000);

  it("asks for no refresh while it has no cards or is off screen", async () => {
    server.onNow = [];
    const { unmount } = renderLiveTV(
      <HomeOnNowRow limit={8} title="On now" source={{ source: "favorites" }} />,
      "/",
    );
    await waitFor(() => expect(server.onNowQueries.length).toBeGreaterThan(0));
    await waitFor(() => expect(row()).toBeNull());
    expect(refreshAsks.at(-1)?.enabled).toBe(false);
    unmount();

    resetLiveTVHarness();
    refreshAsks.length = 0;
    server.onNow = [lineupWith({ favorite: true })];
    renderLiveTV(<HomeOnNowRow limit={8} title="On now" source={{ source: "favorites" }} />, "/");
    await card("The Glass Horizon");
    expect(refreshAsks.at(-1)?.enabled).toBe(true);
    scrollRowTo(false);
    await waitFor(() => expect(refreshAsks.at(-1)?.enabled).toBe(false));
  });

  it("reads as many channels as its limit, at most 50", async () => {
    server.onNow = [lineupWith({ favorite: true })];
    const { unmount } = renderLiveTV(
      <HomeOnNowRow limit={12} title="On now" source={{ source: "favorites" }} />,
      "/",
    );
    await card("The Glass Horizon");
    expect(server.onNowQueries.at(-1)).toMatchObject({ limit: 12 });
    unmount();
    resetLiveTVHarness();
    server.onNow = [lineupWith({ favorite: true })];
    renderLiveTV(<HomeOnNowRow limit={100} title="On now" source={{ source: "favorites" }} />, "/");
    await card("The Glass Horizon");
    expect(server.onNowQueries.at(-1)).toMatchObject({ limit: 50 });
  });
});
