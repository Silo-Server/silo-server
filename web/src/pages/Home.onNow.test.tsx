// @vitest-environment jsdom
import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, renderHook, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { sectionKeys } from "@/hooks/queries/keys";
import { ROUTE_CHUNK_IDLE_TIMEOUT_MS } from "@/lib/routeChunkPrefetch";
import { beginHomeLoad, useCriticalContentLoaded } from "@/lib/startupPriority";
import { homeOnNowHint } from "@/utils/storage";
import Home from "./Home";

const state = vi.hoisted(() => ({
  pending: false,
  sections: [] as Array<{ id: string; title: string; section_type: string }>,
  homeRows: true,
  rows: [] as Array<{ id: string; title: string; source: string; item_limit: number; after: null }>,
  asked: [] as Array<{ enabled?: boolean }>,
}));

vi.mock("@/hooks/queries/sections", () => ({
  useHomeLayout: () => ({
    data: { sections: state.sections },
    isLoading: false,
    isError: false,
    refetch: vi.fn(),
  }),
  fetchHomeSectionItems: vi.fn(),
  HOME_SECTION_STALE_TIME: 10 * 60 * 1000,
  HOME_SECTION_GC_TIME: 60 * 60 * 1000,
}));
vi.mock("@/lib/recipes", () => ({ fetchRecipeCatalog: async () => ({ categories: {} }) }));
vi.mock("@/hooks/useDocumentTitle", () => ({ useDocumentTitle: vi.fn() }));
vi.mock("react-router", () => ({
  Link: ({ children, to }: { children: ReactNode; to: string }) => <a href={to}>{children}</a>,
}));
vi.mock("@/components/TasteSeedBanner", () => ({ default: () => null }));
vi.mock("@/hooks/queries/tv", () => ({
  useTVProfileId: () => "p1",
  useLiveTVAvailable: () => ({
    available: !state.pending,
    homeRows: !state.pending && state.homeRows,
    isPending: state.pending,
    isError: false,
  }),
}));
vi.mock("@/hooks/queries/tvHomeRows", () => ({
  useTVHomeRows: (options: { enabled?: boolean }) => {
    state.asked.push(options);
    return {
      data: options.enabled ? { items: state.rows, etag: '"1"' } : undefined,
      isPending: !options.enabled,
    };
  },
}));
vi.mock("@/components/tv/HomeOnNowRow", () => ({
  HomeOnNowRow: ({ title }: { title: string }) => <section aria-label={title} />,
}));

function renderHome() {
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={client}>
      <Home />
    </QueryClientProvider>,
  );
}

beforeEach(() => {
  localStorage.clear();
  state.pending = false;
  state.sections = [];
  state.homeRows = true;
  state.rows = [];
  state.asked = [];
});

describe("On Now rows on Home", () => {
  it("are not read for a profile the capabilities say has none", () => {
    state.homeRows = false;
    renderHome();
    expect(state.asked.every((options) => options.enabled === false)).toBe(true);
  });

  it("have their places held where rows with cards stood last time, until it is known what there is", () => {
    state.pending = true;
    const frame = () => screen.queryByTestId("home-on-now-row");
    const first = renderHome();
    expect(frame()).toBeNull();
    first.unmount();

    homeOnNowHint.set("p1", [{ id: "r1", after: null }]);
    const second = renderHome();
    expect(frame()).toBeInTheDocument();
    second.unmount();

    // The profile has none any more: nothing is held, now or next time.
    state.pending = false;
    renderHome();
    expect(frame()).toBeNull();
    expect(homeOnNowHint.get("p1")).toEqual([]);
  });

  it("display without ordinary sections and hold admin downloads until the deadline", async () => {
    state.rows = [
      { id: "r1", title: "Studio now", source: "favorites", item_limit: 10, after: null },
    ];
    // Discovery can finish before the lazy row knows whether to read its cards.
    vi.useFakeTimers();
    try {
      beginHomeLoad();
      const { result } = renderHook(() => useCriticalContentLoaded("rows-settled"));
      renderHome();
      expect(result.current).toBe(false);
      await act(() => vi.advanceTimersByTimeAsync(1500));
      expect(result.current).toBe(true);
    } finally {
      vi.useRealTimers();
    }
    expect(await screen.findByRole("region", { name: "Studio now" })).toBeInTheDocument();
    expect(screen.queryByText(/customize/i)).toBeNull();
  });

  it("holds route downloads until the deadline and behind reads when On Now has rows", async () => {
    vi.useFakeTimers();
    try {
      beginHomeLoad();
      const client = new QueryClient();
      const section = { id: "recent", title: "Recent", section_type: "recently_added" };
      state.sections = [section];
      client.setQueryData(sectionKeys.homeItems(section.id), {
        section: { ...section, items: [] },
      });
      // A lazy On Now row that reads its cards as the deadline passes.
      let finishRow = () => {};
      const readRow = () =>
        void client.fetchQuery({
          queryKey: ["on-now-row"],
          queryFn: () => new Promise((resolve) => (finishRow = () => resolve(null))),
        });
      const preload = vi.fn(async () => {});
      const routes = [preload];
      state.rows = [
        { id: "live", title: "Live", source: "favorites", item_limit: 10, after: null },
      ];
      render(
        <QueryClientProvider client={client}>
          <Home routesToPrefetch={routes} />
        </QueryClientProvider>,
      );
      await act(() => vi.advanceTimersByTimeAsync(1400));
      readRow();
      await act(() => vi.advanceTimersByTimeAsync(100 + 2 * ROUTE_CHUNK_IDLE_TIMEOUT_MS));
      expect(preload).not.toHaveBeenCalled();

      finishRow();
      await act(() => vi.advanceTimersByTimeAsync(ROUTE_CHUNK_IDLE_TIMEOUT_MS));
      expect(preload).toHaveBeenCalledOnce();
    } finally {
      vi.useRealTimers();
    }
  });

  it("leave an empty Home empty when there are none", () => {
    renderHome();
    expect(screen.getAllByText(/customize/i).length).toBeGreaterThan(0);
  });
});
