// @vitest-environment jsdom
import type { ReactNode } from "react";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { render, screen } from "@testing-library/react";
import { beforeEach, describe, expect, it, vi } from "vitest";

import { homeOnNowHint } from "@/utils/storage";
import Home from "./Home";

const state = vi.hoisted(() => ({
  pending: false,
  homeRows: true,
  rows: [] as Array<{ id: string; title: string; source: string; item_limit: number; after: null }>,
  asked: [] as Array<{ enabled?: boolean }>,
}));

vi.mock("@/hooks/queries/sections", () => ({
  useHomeLayout: () => ({
    data: { sections: [] },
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

  it("make a Home of no sections not empty", async () => {
    state.rows = [
      { id: "r1", title: "Studio now", source: "favorites", item_limit: 10, after: null },
    ];
    renderHome();
    expect(await screen.findByRole("region", { name: "Studio now" })).toBeInTheDocument();
    expect(screen.queryByText(/customize/i)).toBeNull();
  });

  it("leave an empty Home empty when there are none", () => {
    renderHome();
    expect(screen.getAllByText(/customize/i).length).toBeGreaterThan(0);
  });
});
