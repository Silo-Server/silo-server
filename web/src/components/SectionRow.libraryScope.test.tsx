// @vitest-environment jsdom

import type { ReactNode } from "react";
import { cleanup, render, screen } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";

import SectionRow from "./SectionRow";
import type { ResolvedSection, SectionItem } from "@/api/types";

vi.mock("@/components/MediaCarousel", () => ({
  default: ({ children, headerActions }: { children: ReactNode; headerActions?: ReactNode }) => (
    <div>
      <div data-testid="header-actions">{headerActions}</div>
      {children}
    </div>
  ),
}));
vi.mock("@/components/SectionItemCard", () => ({
  default: ({ item, libraryId }: { item: SectionItem; libraryId?: number }) => (
    <span data-testid="card" data-content-id={item.content_id} data-library-id={libraryId ?? ""} />
  ),
}));
vi.mock("@/components/ContinueWatchingCard", () => ({
  ContinueWatchingRowCard: ({ libraryId }: { libraryId?: number }) => (
    <span data-testid="card" data-library-id={libraryId ?? ""} />
  ),
}));
vi.mock("@/components/CollectionsRow", () => ({ CollectionsRow: () => null }));
vi.mock("@/hooks/queries/sidebarPins", () => ({
  useToggleSidebarPin: () => ({ togglePin: vi.fn(), isPinned: () => false, canToggle: true }),
}));
vi.mock("@/hooks/useOverlayPrefs", () => ({
  useOverlayPrefs: () => ({ prefs: {}, quickActionMode: "none" }),
}));
vi.mock("@/hooks/useUICustomization", () => ({
  useUICustomization: () => ({ cardPresentation: { poster_size: "medium" } }),
}));
vi.mock("@/hooks/useEpisodeSpoilerPrefs", () => ({
  useEpisodeSpoilerPrefs: () => ({ hideImages: false, hideOverviews: false }),
}));
vi.mock("@/lib/sectionTitle", () => ({
  useSectionTitle: () => (section: { title: string }) => section.title,
}));

function section(overrides: Partial<ResolvedSection>): ResolvedSection {
  return {
    id: "row-1",
    section_type: "recently_added",
    title: "Recently Added in Movies 4K",
    featured: false,
    item_limit: 20,
    total_count: 1,
    is_custom: false,
    customized: false,
    items: [{ content_id: "movie-1", type: "movie", title: "A Film" } as SectionItem],
    ...overrides,
  };
}

afterEach(cleanup);

describe("SectionRow library scope", () => {
  it("opens a Home row's cards in the one library its filter names, without a pin", () => {
    render(<SectionRow section={section({ library_id: 7 })} />);

    expect(screen.getByTestId("card").dataset.libraryId).toBe("7");
    expect(screen.getByTestId("header-actions").childElementCount).toBe(0);
  });
});
