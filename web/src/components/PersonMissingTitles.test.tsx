// @vitest-environment jsdom
import { act, cleanup, render, screen, waitFor } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import type { PersonMissingTitle } from "@/api/v2/people";
import { V2ProblemError } from "@/api/v2/request";
import { personKeys, requestKeys } from "@/hooks/queries/keys";
import PersonMissingTitles from "./PersonMissingTitles";

const load = vi.hoisted(() => vi.fn());
const submit = vi.hoisted(() => vi.fn());
const featureStatus = vi.hoisted(() => ({
  data: { requests_enabled: true } as { requests_enabled: boolean } | undefined,
  isError: false,
  refetch: vi.fn(),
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
  featureStatus.isError = false;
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
  ["requests are off", { requests_enabled: false }, false],
  ["the request status has not loaded", undefined, false],
  // A failed re-read after an access change keeps the answer from before it.
  ["the latest request status read failed", { requests_enabled: true }, true],
])("offers no request action or link while %s", async (_case, status, failed) => {
  // A list cached from before requests were turned off still reads requestable.
  featureStatus.data = status;
  featureStatus.isError = failed;
  load.mockResolvedValue({ tmdb_linked: true, items: [title()] });
  mount();

  expect(await screen.findByText("Heat")).toBeTruthy();
  expect(screen.queryByRole("button", { name: /Heat/ })).toBeNull();
  expect(screen.queryAllByRole("link")).toHaveLength(0);
});

it.each([
  ["", undefined],
  // A list cached while requests were off says so, but they may be on now.
  [" over a list read while requests were off", "requests_disabled"],
] as const)(
  "says the request status failed%s and reads it again on retry",
  async (_case, reason) => {
    // The inert cards are explained, and the viewer can read the status again.
    featureStatus.isError = true;
    load.mockResolvedValue({ tmdb_linked: true, items: [title(reason)] });
    mount();

    expect(await screen.findByText("Heat")).toBeTruthy();
    expect(screen.getByText(/Can't check whether requests are on/)).toBeTruthy();
    expect(screen.queryByText(/Can't load the titles/)).toBeNull();
    await userEvent.click(screen.getByRole("button", { name: /retry|try again/i }));
    expect(featureStatus.refetch).toHaveBeenCalled();
    expect(load).toHaveBeenCalledTimes(1);
  },
);

it("reloads a list cached while requests were off once requests are on", async () => {
  load
    .mockResolvedValueOnce({ tmdb_linked: true, items: [title("requests_disabled")] })
    .mockResolvedValue({ tmdb_linked: true, items: [title()] });
  mount();

  expect(await screen.findByRole("button", { name: /Heat/ })).toBeTruthy();
  expect(load).toHaveBeenCalledTimes(2);
});

it("reads the next page when the end of the grid comes into view", async () => {
  stubIntersecting();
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

it.each([
  ["with more to load", [title()], { has_more: true, next_cursor: "c1" }],
  ["at its last page", [title()], { has_more: false }],
  ["with nothing missing", [], { has_more: false }],
])("offers a retry when refreshing a list %s fails", async (_case, items, page) => {
  // The list keeps what it had; a list with no next page has no footer to
  // offer the retry, so it sits above the list. With the end of the grid in
  // view, no next page is read on top of the pages that failed to refresh.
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
  // The end of the grid steps aside while the refresh runs.
  let fail = (_error: Error) => {};
  load.mockImplementation(
    () =>
      new Promise((_resolve, reject) => {
        fail = reject;
      }),
  );
  mount(client);
  await screen.findByText(items.length > 0 ? "Heat" : "No titles to show outside the library.");
  inView = true;

  act(() => {
    void client.invalidateQueries({ queryKey: requestKeys.personMissingAll() });
  });
  await waitFor(() => expect(load).toHaveBeenCalledTimes(1));
  await act(async () => fail(new Error("offline")));

  expect(await screen.findByText("Can't load the titles outside the library.")).toBeTruthy();
  expect(load.mock.calls.map((call) => call[2])).toEqual([undefined]);
});

const refused = (problem: string, status: number) =>
  new V2ProblemError("op", {
    type: `https://siloserver.org/docs/api/v2/problems/${problem}`,
    title: problem,
    status,
  } as never);
const invalidCursor = () => refused("invalid_cursor", 400);

it.each([
  ["its next page", "permission_denied", 403, { has_more: true, next_cursor: "c1" }, false],
  ["a refresh", "permission_denied", 403, { has_more: false }, true],
  ["its next page", "not_found", 404, { has_more: true, next_cursor: "c1" }, false],
])(
  "drops the titles when the server refuses %s with %s",
  async (_case, problem, status, page, refresh) => {
    // A request block, or a person the profile can no longer see, that no
    // event reported: the titles read so far go for good, even if a retry
    // then fails another way, and what decides the view is read again.
    stubIntersecting();
    const client = newClient();
    client.setQueryData(requestKeys.personMissingCapability(), { allowed: true });
    client.setQueryData(personKeys.detail("7"), { id: 7 });
    // Another person's list, cached earlier, goes too: a lowered rating
    // limit can hide this person and still change what the other one shows.
    const sibling = requestKeys.personMissing("8", undefined);
    client.setQueryData(sibling, {
      pages: [{ tmdb_linked: true, items: [] }],
      pageParams: [undefined],
    });
    load
      .mockResolvedValueOnce({ tmdb_linked: true, items: [title()], page })
      .mockRejectedValueOnce(refused(problem, status))
      .mockRejectedValue(new Error("offline"));
    mount(client);
    await screen.findByText("Heat");
    if (refresh) {
      await act(() => client.invalidateQueries({ queryKey: requestKeys.personMissingAll() }));
    }

    await waitFor(() => expect(screen.queryByText("Heat")).toBeNull());
    const reread = status === 403 ? requestKeys.personMissingCapability() : personKeys.detail("7");
    expect(client.getQueryState(reread)?.isInvalidated).toBe(true);
    expect(client.getQueryData(sibling)).toBeUndefined();
    // The refused list waits behind the retry instead of being read again.
    await act(async () => {});
    expect(load).toHaveBeenCalledTimes(2);
    await userEvent.click(await screen.findByRole("button", { name: /retry|try again/i }));
    await waitFor(() => expect(load.mock.calls.length).toBeGreaterThan(2));
    expect(screen.queryByText("Heat")).toBeNull();
  },
);

it("loads a new list when the person's TMDB link changes", async () => {
  // A list cached for the person's old TMDB match is not theirs any more.
  load.mockResolvedValue({ tmdb_linked: true, items: [title()], page: { has_more: false } });
  const client = newClient();
  const view = (tmdbId: string) => (
    <MemoryRouter>
      <QueryClientProvider client={client}>
        <PersonMissingTitles personId="7" tmdbId={tmdbId} mediaType={undefined} />
      </QueryClientProvider>
    </MemoryRouter>
  );
  const { rerender } = render(view("100"));
  await screen.findByText("Heat");

  rerender(view("200"));

  await waitFor(() => expect(load).toHaveBeenCalledTimes(2));
});

it("shows a title once when it moves into a later page", async () => {
  // The list pages live: a title whose release date changed between pages
  // can come back on the next one.
  stubIntersecting();
  load
    .mockResolvedValueOnce({
      tmdb_linked: true,
      items: [title()],
      page: { has_more: true, next_cursor: "c1" },
    })
    .mockResolvedValue({
      tmdb_linked: true,
      items: [title(), title(undefined, undefined, 2, "Ronin")],
      page: { has_more: false },
    });
  mount();

  expect(await screen.findByText("Ronin")).toBeTruthy();
  expect(screen.getAllByText("Heat")).toHaveLength(1);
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
  load
    .mockResolvedValueOnce({
      tmdb_linked: true,
      items: [title()],
      page: { has_more: true, next_cursor: "c1" },
    })
    .mockRejectedValueOnce(invalidCursor())
    .mockRejectedValue(new Error("offline"));
  mount();

  expect(await screen.findByRole("alert")).toBeTruthy();
  expect(load.mock.calls.filter((call) => call[2] === "c1")).toHaveLength(1);
});

it("drops a list whose refresh meets a refused cursor", async () => {
  // The access changed between the refresh's first and second page.
  const client = newClient();
  client.setQueryData(requestKeys.personMissing("7", undefined), {
    pages: [
      { tmdb_linked: true, items: [title()], page: { has_more: true, next_cursor: "c1" } },
      {
        tmdb_linked: true,
        items: [title(undefined, undefined, 2, "Ronin")],
        page: { has_more: false },
      },
    ],
    pageParams: [undefined, "c1"],
  });
  const sibling = requestKeys.personMissing("7", "series");
  client.setQueryData(sibling, {
    pages: [{ tmdb_linked: true, items: [] }],
    pageParams: [undefined],
  });
  load
    .mockResolvedValueOnce({
      tmdb_linked: true,
      items: [title()],
      page: { has_more: true, next_cursor: "c2" },
    })
    .mockRejectedValueOnce(invalidCursor())
    .mockResolvedValue({
      tmdb_linked: true,
      items: [title(undefined, undefined, 3, "Thief")],
      page: { has_more: false },
    });
  mount(client);
  await screen.findByText("Ronin");

  await act(() => client.invalidateQueries({ queryKey: requestKeys.personMissingAll() }));

  expect(await screen.findByText("Thief")).toBeTruthy();
  expect(screen.queryByText("Ronin")).toBeNull();
  expect(client.getQueryData(sibling)).toBeUndefined();
});

it("keeps a list refused a second time empty until it starts over", async () => {
  // The automatic restart runs once; a second refusal drops the pages too,
  // so a later cache update cannot bring them back.
  stubIntersecting();
  const page1 = (name: string, id: number) => ({
    tmdb_linked: true,
    items: [title(undefined, undefined, id, name)],
    page: { has_more: true, next_cursor: "c1" },
  });
  load
    .mockResolvedValueOnce(page1("Heat", 1))
    .mockRejectedValueOnce(invalidCursor())
    .mockResolvedValueOnce(page1("Ronin", 2))
    .mockRejectedValueOnce(invalidCursor())
    .mockResolvedValue({
      tmdb_linked: true,
      items: [title(undefined, undefined, 3, "Thief")],
      page: { has_more: false },
    });
  const client = newClient();
  mount(client);
  await waitFor(() => expect(load).toHaveBeenCalledTimes(4));
  await waitFor(() => expect(screen.queryByText("Ronin")).toBeNull());

  await act(async () => {
    // A watchlist toggle elsewhere patches every cached missing list.
    client.setQueriesData({ queryKey: requestKeys.personMissingAll() }, (data) =>
      data ? { ...(data as object) } : data,
    );
  });
  await waitFor(() =>
    expect(client.getQueryState(requestKeys.personMissing("7", undefined))?.status).toBe("success"),
  );
  await act(async () => {});
  expect(screen.queryByText("Ronin")).toBeNull();

  await userEvent.click(screen.getByRole("button", { name: /retry|try again/i }));
  expect(await screen.findByText("Thief")).toBeTruthy();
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
    .mockRejectedValueOnce(invalidCursor())
    .mockResolvedValue({
      tmdb_linked: true,
      items: [title(undefined, undefined, 500, "Ronin")],
      page: { has_more: false },
    });
  // The refusal says the viewer's access changed, so another filter cached
  // under the old access goes too. Under the app's retry-once policy the
  // refused cursor is not retried: a retry that then failed another way
  // would hide the refusal.
  const client = new QueryClient({ defaultOptions: { queries: { retry: 1, retryDelay: 0 } } });
  const sibling = requestKeys.personMissing("7", "series");
  client.setQueryData(sibling, {
    pages: [{ tmdb_linked: true, items: [] }],
    pageParams: [undefined],
  });
  mount(client);

  expect(await screen.findByText("Ronin")).toBeTruthy();
  expect(load.mock.calls.map((call) => call[2])).toEqual([undefined, "c1", undefined]);
  expect(client.getQueryData(sibling)).toBeUndefined();
});
