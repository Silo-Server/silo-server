// @vitest-environment jsdom

import { act, useEffect } from "react";
import type { ReactNode } from "react";
import { createRoot, type Root } from "react-dom/client";
import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { waitFor } from "@testing-library/react";
import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

import Home from "./Home";
import type { HomeSectionItemsResponse } from "@/api/types";
import {
  CATALOG_INVALIDATION_WINDOW_MS,
  createCatalogInvalidationScheduler,
} from "@/components/realtimeCatalogInvalidation";
import { bumpHomeRefreshSignal, CATALOG_SECTION_REFRESH_GAP_MS } from "./homeSurfaceRefresh";

(
  globalThis as typeof globalThis & { IS_REACT_ACT_ENVIRONMENT?: boolean }
).IS_REACT_ACT_ENVIRONMENT = true;

const mockUseHomeLayout = vi.fn();
const mockFetchHomeSectionItems = vi.fn();
const mockFetchRecipeCatalog = vi.fn();

vi.mock("@/hooks/queries/sections", () => ({
  useHomeLayout: (...args: unknown[]) => mockUseHomeLayout(...args),
  fetchHomeSectionItems: (...args: unknown[]) => mockFetchHomeSectionItems(...args),
  HOME_SECTION_STALE_TIME: 10 * 60 * 1000,
  HOME_SECTION_GC_TIME: 60 * 60 * 1000,
}));

vi.mock("@/lib/recipes", () => ({
  fetchRecipeCatalog: () => mockFetchRecipeCatalog(),
}));

vi.mock("@/hooks/useDocumentTitle", () => ({
  useDocumentTitle: vi.fn(),
}));

vi.mock("react-router", () => ({
  Link: ({ children, to }: { children: ReactNode; to: string }) => <a href={to}>{children}</a>,
}));

vi.mock("@/components/HeroBanner", () => ({
  default: () => <div data-kind="hero" />,
}));

vi.mock("@/components/SectionRow", () => ({
  default: function SectionRow({
    section,
    priority,
    onNearEnd,
  }: {
    section: { id: string; items: Array<{ title: string }> };
    priority?: boolean;
    onNearEnd?: (sectionId: string) => void;
  }) {
    // A carousel scrolled to its end, which reports it once per set of cards.
    useEffect(() => onNearEnd?.(section.id), [onNearEnd, section]);
    return (
      <div
        data-kind="section-row"
        data-section-id={section.id}
        data-first-item={section.items[0]?.title}
        data-priority={String(Boolean(priority))}
      />
    );
  },
}));

describe("Home rows", () => {
  let container: HTMLDivElement;
  let root: Root;

  beforeEach(() => {
    container = document.createElement("div");
    document.body.appendChild(container);
    root = createRoot(container);

    showLayout([]);
    mockFetchHomeSectionItems.mockReset();
    mockFetchRecipeCatalog.mockReset();
    mockFetchRecipeCatalog.mockResolvedValue({ categories: {} });
  });

  afterEach(async () => {
    await act(async () => {
      root.unmount();
    });
    container.remove();
    delete document.documentElement.dataset.sidebarVisualCollapsed;
    vi.useRealTimers();
    vi.unstubAllGlobals();
    vi.restoreAllMocks();
  });

  it("drops what an earlier row shows from avoid-duplicates rows, whatever order rows load in", async () => {
    avoidDuplicatesFor("recommended_for_you", "taste_match");
    const layout = [
      { ...homeLayout("for-you"), section_type: "recommended_for_you" },
      { ...homeLayout("top-picks"), section_type: "taste_match" },
      homeLayout("recent"),
    ];
    const rows: Record<string, string[]> = {
      "for-you": ["Shared", "For You Only"],
      "top-picks": ["Shared", "Top Pick Only"],
      recent: ["Shared"],
    };
    showLayout(layout);
    const requests = deferSectionRequests();
    const respond = (sectionId: string) => {
      const request = requests.find((candidate) => candidate.sectionId === sectionId)!;
      const entry = layout.find((candidate) => candidate.id === sectionId)!;
      request.respond(sectionWith(entry, rows[sectionId]!));
    };

    await renderHome(new QueryClient());
    await waitForRequestCount(requests, 3);

    // The later rows answer first and show the shared title.
    respond("top-picks");
    respond("recent");
    await waitForRenderedFirstItems({ "top-picks": "Shared", recent: "Shared" });

    // Once the first row loads, the later avoid-duplicates row gives it up;
    // the plain row keeps it.
    respond("for-you");
    await waitForRenderedFirstItems({
      "for-you": "Shared",
      "top-picks": "Top Pick Only",
      recent: "Shared",
    });
  });

  it("finishes loading during a stream of catalog events, then reads its rows once more", async () => {
    vi.useFakeTimers();
    // One row more than Home reads at a time.
    showLayout(Array.from({ length: 6 }, (_, index) => homeLayout(`row-${index}`)));
    const requests = deferSectionRequests();
    const queryClient = new QueryClient();
    const events = createCatalogInvalidationScheduler(queryClient);
    const advance = (ms: number) => act(async () => void (await vi.advanceTimersByTimeAsync(ms)));
    const catalogEvent = async () => {
      events.schedule({ libraryId: 1, allowDashboardRefetch: false });
      await advance(CATALOG_INVALIDATION_WINDOW_MS);
    };
    const answer = async (label: string, from: number, to: number) => {
      requests.slice(from, to).forEach((request) => request.resolve(label));
      // The answers, the refresh they release and its requests each take a turn.
      for (let turn = 0; turn < 3; turn += 1) await advance(10);
    };

    await renderHome(queryClient);
    for (let event = 0; event < 3; event += 1) await catalogEvent();
    expect(requests).toHaveLength(5);
    expect(requests.some(({ signal }) => signal.aborted)).toBe(false);

    await answer("before", 0, 5);
    expect(requests.map(({ sectionId }) => sectionId).slice(5)).toEqual(["row-5"]);

    // The events share one refresh. It rereads the rows whose first read
    // began before them.
    await answer("before", 5, 6);
    expect(requests).toHaveLength(11);
    await answer("after", 6, 11);
    await answer("after", 11, 12);
    await advance(CATALOG_SECTION_REFRESH_GAP_MS);
    expect(requests).toHaveLength(12);
    expect(new Set(Object.values(renderedFirstItems()))).toEqual(
      new Set(Array.from({ length: 6 }, (_, index) => `row-${index} after`)),
    );

    // With Home idle, a lone event refreshes it at once and the next one
    // waits out the gap.
    await catalogEvent();
    expect(requests).toHaveLength(17);
    await answer("later", 12, 17);
    await answer("later", 17, 18);
    await catalogEvent();
    expect(requests).toHaveLength(18);
    await advance(CATALOG_SECTION_REFRESH_GAP_MS);
    expect(requests).toHaveLength(23);
  });

  it("asks again for the rest of a row when a refresh that spares the row cancels it", async () => {
    const layout = [homeLayout("recent")];
    showLayout(layout);
    const requests = deferSectionRequests();
    const queryClient = new QueryClient();
    await renderHome(queryClient);
    await waitForRequestCount(requests, 1);
    requests[0]!.respond({ ...sectionWith(layout[0]!, ["First"]), partial: true });
    await waitForRequestCount(requests, 2);

    // Nothing marked the row stale: the change was to a title it lacks.
    await act(async () => bumpHomeRefreshSignal(queryClient));
    await waitForRequestCount(requests, 3);
    expect(requests[1]!.signal.aborted).toBe(true);
    requests[2]!.respond({ ...sectionWith(layout[0]!, ["First"]), partial: true });
    await waitForRequestCount(requests, 4);
  });

  async function renderHome(queryClient: QueryClient) {
    await act(async () => {
      root.render(
        <QueryClientProvider client={queryClient}>
          <Home />
        </QueryClientProvider>,
      );
    });
  }

  function renderedFirstItems() {
    return Object.fromEntries(
      Array.from(container.querySelectorAll('[data-kind="section-row"]')).map((row) => [
        row.getAttribute("data-section-id"),
        row.getAttribute("data-first-item"),
      ]),
    );
  }

  async function waitForRenderedFirstItems(expected: Record<string, string>) {
    await waitFor(() => expect(renderedFirstItems()).toEqual(expected));
  }
});

interface DeferredSectionRequest {
  sectionId: string;
  signal: AbortSignal;
  resolve: (label: string) => void;
  respond: (response: unknown) => void;
  reject: (error: Error) => void;
}

// Holds every section request open until the test settles it, so a refresh
// bump can land while the first generation is still in flight.
function deferSectionRequests(): DeferredSectionRequest[] {
  const requests: DeferredSectionRequest[] = [];
  mockFetchHomeSectionItems.mockImplementation(
    (sectionId: string, options: { signal: AbortSignal }) =>
      new Promise((resolve, reject) => {
        requests.push({
          sectionId,
          signal: options.signal,
          resolve: (label) => resolve(homeSection(sectionId, label)),
          respond: resolve,
          reject,
        });
      }),
  );
  return requests;
}

async function waitForRequestCount(requests: DeferredSectionRequest[], count: number) {
  await waitFor(() => expect(requests).toHaveLength(count));
}

function showLayout(sections: unknown[]) {
  mockUseHomeLayout.mockReturnValue({
    data: { sections },
    isLoading: false,
    isError: false,
    refetch: vi.fn(),
  });
}

function avoidDuplicatesFor(...types: string[]) {
  mockFetchRecipeCatalog.mockResolvedValue({
    categories: {
      personalized: types.map((type) => ({
        type,
        category: "personalized",
        presets: [],
        avoid_duplicates: true,
        supports_rotation: false,
        admin_only: false,
      })),
    },
  });
}

// A row answering one card per title, each title its content id.
function sectionWith(
  entry: ReturnType<typeof homeLayout>,
  titles: string[],
): HomeSectionItemsResponse {
  return {
    section: {
      ...entry,
      total_count: titles.length,
      items: titles.map((title) => ({
        ...homeSection(entry.id).section.items[0]!,
        content_id: title,
        title,
      })),
    },
  };
}

function homeLayout(id: string) {
  return {
    id,
    section_type: "recently_added",
    title: id,
    featured: false,
    item_limit: 18,
    is_custom: false,
    customized: false,
  };
}

function homeSection(id: string, label = "item"): HomeSectionItemsResponse {
  return {
    section: {
      ...homeLayout(id),
      total_count: 1,
      items: [
        {
          content_id: `${id}-item`,
          type: "movie",
          title: `${id} ${label}`,
          year: 2026,
          genres: [],
          status: "matched",
          rating_imdb: null,
          overview: "",
          poster_url: "",
          poster_thumbhash: "",
          backdrop_url: "",
          backdrop_thumbhash: "",
          logo_url: "",
        },
      ],
    },
  };
}
