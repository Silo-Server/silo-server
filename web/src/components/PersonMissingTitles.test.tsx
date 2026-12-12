// @vitest-environment jsdom
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider, notifyManager } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, onTestFinished, vi } from "vitest";
import type { PersonMissingTitle } from "@/api/v2/people";
import { V2ProblemError } from "@/api/v2/request";
import { requestKeys } from "@/hooks/queries/keys";
import PersonMissingTitles from "./PersonMissingTitles";

const load = vi.hoisted(() => vi.fn());
const submit = vi.hoisted(() => vi.fn());
const featureStatus = vi.hoisted(() => ({
  data: { requests_enabled: true } as { requests_enabled: boolean } | undefined,
}));
vi.mock("@/hooks/queries/useRequests", () => ({
  useRequestFeatureStatus: () => featureStatus,
}));
vi.mock("@/api/v2/people", async () => ({
  ...(await vi.importActual<typeof import("@/api/v2/people")>("@/api/v2/people")),
  getPersonMissingTitles: load,
}));
vi.mock("@/hooks/useSubmitMediaRequest", () => ({
  useSubmitMediaRequest: () => ({ submit, isSubmitting: () => false }),
}));
const watchlist = vi.hoisted(() => ({ enabled: false }));
vi.mock("@/hooks/useWatchlistTitleToggle", () => ({
  useWatchlistTitleToggle: () => ({
    enabled: watchlist.enabled,
    toggle: vi.fn(),
    isPending: () => false,
  }),
}));

function title(reason?: string, status?: string, tmdbID = 949, name = "Heat"): PersonMissingTitle {
  return {
    media_type: "movie",
    tmdb_id: tmdbID,
    title: name,
    year: 1995,
    availability: "missing",
    request: { requestable: !reason, reason, status },
    roles: ["Vincent Hanna", "Producer"],
  } as PersonMissingTitle;
}

function newClient() {
  return new QueryClient({ defaultOptions: { queries: { retry: false } } });
}

function mount(client = newClient(), mediaType: "movie" | "series" | undefined = undefined) {
  const view = (type: typeof mediaType) => (
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <PersonMissingTitles personId="7" mediaType={type} />
      </QueryClientProvider>
    </MemoryRouter>
  );
  const result = render(view(mediaType));
  return { ...result, show: (type: typeof mediaType) => result.rerender(view(type)) };
}

/** A cached one-page list, fresh unless updatedAt says otherwise. */
function cache(
  client: QueryClient,
  mediaType: "movie" | "series" | undefined,
  page: object,
  updatedAt = Date.now(),
) {
  client.setQueryData(
    requestKeys.personMissing("7", mediaType),
    { pages: [{ tmdb_linked: true, ...page }], pageParams: [undefined] },
    { updatedAt },
  );
}

function stubIntersecting() {
  vi.stubGlobal(
    "IntersectionObserver",
    class {
      constructor(private readonly callback: IntersectionObserverCallback) {}
      observe() {
        this.callback(
          [{ isIntersecting: true } as IntersectionObserverEntry],
          this as unknown as IntersectionObserver,
        );
      }
      disconnect() {}
    },
  );
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
  featureStatus.data = { requests_enabled: true };
  watchlist.enabled = false;
});

it("requests a missing title from its card", async () => {
  load.mockResolvedValue({ tmdb_linked: true, items: [title()] });
  mount();

  await userEvent.click(await screen.findByRole("button", { name: /Heat/ }));

  expect(submit).toHaveBeenCalledWith(expect.objectContaining({ tmdb_id: 949 }));
  expect(screen.getByText("Vincent Hanna, Producer")).toBeTruthy();
  expect(screen.getAllByRole("link").length).toBeGreaterThan(0);
});

it("lists titles without request actions or links when requests are off", async () => {
  // The title page answers 409 with requests off, so the card leads nowhere.
  load.mockResolvedValue({ tmdb_linked: true, items: [title("requests_disabled")] });
  mount();

  expect(await screen.findByText("Heat")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /Heat/ })).toBeNull();
  expect(screen.queryAllByRole("link")).toHaveLength(0);
});

it("keeps already-requested titles from linking when requests are off", async () => {
  // A title requested before requests were turned off reads already_requested,
  // not requests_disabled, but its page is refused all the same.
  featureStatus.data = { requests_enabled: false };
  load.mockResolvedValue({
    tmdb_linked: true,
    items: [title("already_requested", "pending")],
  });
  mount();

  expect(await screen.findByText("Heat")).toBeTruthy();
  expect(screen.queryAllByRole("link")).toHaveLength(0);
  expect(screen.getByText(/Requests are turned off/)).toBeTruthy();
});

it.each([
  ["requests are off", { requests_enabled: false }],
  ["the request status has not loaded", undefined],
])("offers no request action or link while %s", async (_case, status) => {
  // A list cached from before requests were turned off still reads requestable.
  featureStatus.data = status;
  load.mockResolvedValue({ tmdb_linked: true, items: [title()] });
  mount();

  expect(await screen.findByText("Heat")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /Heat/ })).toBeNull();
  expect(screen.queryAllByRole("link")).toHaveLength(0);
});

it("reloads a list cached while requests were off once requests are on", async () => {
  load
    .mockResolvedValueOnce({ tmdb_linked: true, items: [title("requests_disabled")] })
    .mockResolvedValue({ tmdb_linked: true, items: [title()] });
  mount();

  expect(await screen.findByRole("button", { name: /Heat/ })).toBeTruthy();
  expect(load).toHaveBeenCalledTimes(2);
});

it("reads the next page when the end of the grid comes into view", async () => {
  vi.stubGlobal(
    "IntersectionObserver",
    class {
      constructor(private readonly callback: IntersectionObserverCallback) {}
      observe() {
        this.callback(
          [{ isIntersecting: true } as IntersectionObserverEntry],
          this as unknown as IntersectionObserver,
        );
      }
      disconnect() {}
    },
  );
  load
    .mockResolvedValueOnce({
      tmdb_linked: true,
      items: [title()],
      page: { has_more: true, next_cursor: "c1" },
    })
    .mockResolvedValue({
      tmdb_linked: true,
      items: [title(undefined, undefined, 500, "Ronin")],
      page: { has_more: false },
    });
  mount();

  expect(await screen.findByText("Ronin")).toBeTruthy();
  expect(screen.getByText("Heat")).toBeTruthy();
  expect(load).toHaveBeenLastCalledWith("7", undefined, "c1", expect.anything());
});

it("reloads every cached filter that was loaded while requests were off", async () => {
  const client = newClient();
  cache(client, undefined, { items: [title("requests_disabled")] });
  cache(client, "movie", { items: [title("requests_disabled")] });
  load.mockResolvedValue({ tmdb_linked: true, items: [title()], page: { has_more: false } });
  const view = mount(client);

  expect(await screen.findByRole("button", { name: /Heat/ })).toBeTruthy();
  view.show("movie");
  expect(await screen.findByRole("button", { name: /Heat/ })).toBeTruthy();
  expect(load).toHaveBeenCalledWith("7", "movie", undefined, expect.anything());
});

it("does not read the next page while the list is refreshing", async () => {
  // Reading the next page would cancel the refresh and mix old and new pages.
  stubIntersecting();
  const client = newClient();
  cache(client, undefined, { items: [title()], page: { has_more: true, next_cursor: "c1" } }, 0);
  let finishRefresh: (page: object) => void = () => {};
  load
    .mockReturnValueOnce(new Promise((resolve) => (finishRefresh = resolve)))
    .mockResolvedValue({ tmdb_linked: true, items: [], page: { has_more: false } });
  mount(client);

  await waitFor(() => expect(load).toHaveBeenCalledTimes(1));
  expect(load).toHaveBeenLastCalledWith("7", undefined, undefined, expect.anything());
  finishRefresh({
    tmdb_linked: true,
    items: [title()],
    page: { has_more: true, next_cursor: "c2" },
  });
  // Paging resumes from the refreshed page's cursor.
  await waitFor(() =>
    expect(load).toHaveBeenLastCalledWith("7", undefined, "c2", expect.anything()),
  );
  expect(load).not.toHaveBeenCalledWith("7", undefined, "c1", expect.anything());
});

it("refreshes a list a scan marked stale before reading its next page", async () => {
  // Reading the next page would mark the whole list fresh and keep a title
  // the scan added to the library on the earlier page.
  const sentinels: IntersectionObserverCallback[] = [];
  vi.stubGlobal(
    "IntersectionObserver",
    class {
      constructor(callback: IntersectionObserverCallback) {
        sentinels.push(callback);
      }
      observe() {}
      disconnect() {}
    },
  );
  // Deliver the scan's stale mark at once rather than on the next timer tick.
  notifyManager.setScheduler((notify) => notify());
  onTestFinished(() => notifyManager.setScheduler((notify) => setTimeout(notify, 0)));
  const client = newClient();
  cache(client, undefined, { items: [title()], page: { has_more: true, next_cursor: "c1" } });
  load.mockResolvedValue({ tmdb_linked: true, items: [], page: { has_more: false } });
  mount(client);
  await screen.findByText("Heat");
  await act(() =>
    client.invalidateQueries({ queryKey: requestKeys.personMissingAll(), refetchType: "none" }),
  );

  act(() =>
    sentinels.at(-1)?.(
      [{ isIntersecting: true } as IntersectionObserverEntry],
      {} as IntersectionObserver,
    ),
  );

  await waitFor(() => expect(load).toHaveBeenCalled());
  expect(load.mock.calls[0]?.[2]).toBeUndefined();
});

it.each([
  ["with more to load", [title()], { has_more: true, next_cursor: "c1" }],
  ["at its last page", [title()], { has_more: false }],
  ["with nothing missing", [], { has_more: false }],
])("stops at a retry when refreshing a stale list %s fails", async (_case, items, page) => {
  // The grid's end stays in view, so a failed refresh that left the list
  // stale would start the next refresh at once, without end; and a list with
  // no next page has no footer to offer the retry.
  let inView = false;
  vi.stubGlobal(
    "IntersectionObserver",
    class {
      constructor(private readonly callback: IntersectionObserverCallback) {}
      observe() {
        if (inView) {
          this.callback(
            [{ isIntersecting: true } as IntersectionObserverEntry],
            this as unknown as IntersectionObserver,
          );
        }
      }
      disconnect() {}
    },
  );
  const client = newClient();
  cache(client, undefined, { items, page });
  load.mockRejectedValue(new Error("offline"));
  mount(client);
  await screen.findByText(items.length > 0 ? "Heat" : "No titles to show outside the library.");
  await act(() =>
    client.invalidateQueries({ queryKey: requestKeys.personMissingAll(), refetchType: "none" }),
  );
  // The refresh starts with the end of the grid in view.
  inView = true;
  await act(() => client.invalidateQueries({ queryKey: requestKeys.personMissingAll() }));

  expect(await screen.findByText("Can't load the titles outside the library.")).toBeTruthy();
  expect(screen.getAllByRole("button", { name: /retry|try again/i })).toHaveLength(1);
  expect(load).toHaveBeenCalledTimes(1);
});

it("retries only the page that failed", async () => {
  // A failed read marks the list stale; Retry still reads just that page.
  stubIntersecting();
  load
    .mockResolvedValueOnce({
      tmdb_linked: true,
      items: [title()],
      page: { has_more: true, next_cursor: "c1" },
    })
    .mockRejectedValueOnce(new Error("offline"))
    .mockResolvedValue({ tmdb_linked: true, items: [], page: { has_more: false } });
  mount();

  await userEvent.click(await screen.findByRole("button", { name: /retry|try again/i }));

  await waitFor(() => expect(load).toHaveBeenCalledTimes(3));
  expect(load.mock.calls.map((call) => call[2])).toEqual([undefined, "c1", "c1"]);
});

it("starts over from scratch when the first page fails after a refused cursor", async () => {
  stubIntersecting();
  const refused = new V2ProblemError("op", {
    type: "https://siloserver.org/docs/api/v2/problems/invalid_cursor",
    title: "Invalid cursor",
    status: 400,
  } as never);
  load
    .mockResolvedValueOnce({
      tmdb_linked: true,
      items: [title()],
      page: { has_more: true, next_cursor: "c1" },
    })
    .mockRejectedValueOnce(refused)
    .mockRejectedValue(new Error("offline"));
  mount();

  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(load.mock.calls.filter((call) => call[2] === "c1")).toHaveLength(1);
});

it("offers the watchlist bookmark only while requests are on", async () => {
  // The watchlist of missing titles is refused while requests are off.
  watchlist.enabled = true;
  load.mockResolvedValue({ tmdb_linked: true, items: [title("requests_disabled")] });
  mount();

  expect(await screen.findByText("Heat")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /watchlist/i })).toBeNull();
});

it("starts again from the first page when the server refuses the cursor", async () => {
  stubIntersecting();
  load
    .mockResolvedValueOnce({
      tmdb_linked: true,
      items: [title()],
      page: { has_more: true, next_cursor: "c1" },
    })
    .mockRejectedValueOnce(
      new V2ProblemError("op", {
        type: "https://siloserver.org/docs/api/v2/problems/invalid_cursor",
        title: "Invalid cursor",
        status: 400,
      } as never),
    )
    .mockResolvedValue({
      tmdb_linked: true,
      items: [title(undefined, undefined, 500, "Ronin")],
      page: { has_more: false },
    });
  mount();

  expect(await screen.findByText("Ronin")).toBeTruthy();
  expect(load.mock.calls.map((call) => call[2])).toEqual([undefined, "c1", undefined]);
});
