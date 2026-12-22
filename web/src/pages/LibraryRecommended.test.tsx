import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { act, render, screen, waitFor } from "@testing-library/react";
import { expect, it, vi } from "vitest";
import { sectionKeys } from "@/hooks/queries/keys";
import LibraryRecommended from "./LibraryRecommended";

const mocks = vi.hoisted(() => ({ items: vi.fn() }));
vi.mock("@/hooks/queries/sections", () => {
  const layout = {
    data: { sections: [{ id: "a", section_type: "random", title: "Alpha", item_limit: 20 }] },
  };
  return { useLibraryLayout: () => layout, fetchLibrarySectionItems: mocks.items };
});
vi.mock("@/hooks/queries/catalog", () => ({ useLibraryHasItems: () => ({ data: true }) }));
vi.mock("@/hooks/queries/sidebarPins", () => ({ useSidebarPins: () => ({ pins: {} }) }));
vi.mock("@/hooks/useIsActingAdmin", () => ({ useIsActingAdmin: () => false }));
vi.mock("@/hooks/useOverlayPrefs", () => ({ useOverlayPrefs: () => ({}) }));
vi.mock("@/hooks/useUICustomization", () => ({
  useUICustomization: () => ({ cardPresentation: { poster_size: "standard" } }),
}));
vi.mock("@/hooks/queries/pinLabels", () => ({ usePinLabel: () => () => "" }));
vi.mock("@/components/MediaCarousel", () => ({ default: () => <p>loading</p> }));
vi.mock("@/components/SectionRow", () => ({
  default: ({ section }: { section: { title: string } }) => <p>{section.title} loaded</p>,
}));

// Saving a row change cancels the reads under way before it refreshes the page.
it("loads a row again when its read is cancelled, without showing it as failed", async () => {
  const answers: Array<(value: unknown) => void> = [];
  mocks.items.mockImplementation(() => new Promise((resolve) => answers.push(resolve)));
  const client = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  render(
    <QueryClientProvider client={client}>
      <LibraryRecommended libraryId={1} />
    </QueryClientProvider>,
  );
  await waitFor(() => expect(answers).toHaveLength(1));

  await act(() => client.cancelQueries({ queryKey: sectionKeys.all }));
  await waitFor(() => expect(answers).toHaveLength(2));
  expect(screen.queryByRole("button")).toBeNull();

  await act(async () => answers[1]!({ section: { id: "a", title: "Alpha", items: [{}] } }));
  expect(await screen.findByText("Alpha loaded")).toBeInTheDocument();
});
