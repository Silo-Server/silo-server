// @vitest-environment jsdom
import { cleanup, render, screen } from "@testing-library/react";
import userEvent from "@testing-library/user-event";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import type { PersonMissingTitle } from "@/api/v2/people";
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
vi.mock("@/hooks/useWatchlistTitleToggle", () => ({
  useWatchlistTitleToggle: () => ({ enabled: false, toggle: vi.fn(), isPending: () => false }),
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

function mount() {
  return render(
    <MemoryRouter>
      <QueryClientProvider client={new QueryClient()}>
        <PersonMissingTitles personId="7" mediaType={undefined} />
      </QueryClientProvider>
    </MemoryRouter>,
  );
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.clearAllMocks();
  featureStatus.data = { requests_enabled: true };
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
