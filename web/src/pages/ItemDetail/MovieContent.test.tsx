import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen } from "@testing-library/react";
import { MemoryRouter } from "react-router";
import { afterEach, expect, it, vi } from "vitest";
import MovieContent from "./MovieContent";
import { makeItemDetail } from "./itemDetail.test-support";

// The translate request is accepted; its result arrives with a later detail read.
vi.mock("@/api/v2/request", () => ({ v2: () => Promise.resolve({}) }));
vi.mock("@/hooks/queries/metadataAI", () => ({
  useMetadataAIStatus: () => ({ data: { enabled: true, on_view: "button" } }),
}));

vi.mock("@/hooks/useAuth", () => ({
  useAuth: () => ({ user: null }),
  useOptionalAuth: () => ({ user: null }),
}));
vi.mock("@/hooks/useCurrentProfile", () => ({
  useCurrentProfile: () => ({ profile: null }),
}));
vi.mock("@/hooks/useTitleArt", () => ({
  useTitleLogo: () => ({ titleLogoUrl: undefined, holdTitle: false }),
}));
vi.mock("@/hooks/queries/qualityPreference", () => ({
  useQualityPreferenceState: () => ({ preference: null, settled: true }),
}));
vi.mock("@/hooks/queries/admin/markers", () => ({
  useAdminMarkerCapabilities: () => ({ data: undefined }),
}));
vi.mock("@/hooks/queries/admin/libraries", () => ({
  useLibraryCapabilities: () => ({ data: undefined }),
}));
vi.mock("@/hooks/queries/recommendations", () => ({
  useSimilarItems: () => ({ data: undefined, isLoading: false }),
}));
vi.mock("@/pages/watchtogether/DetailWatchTogether", () => ({
  useDetailWatchTogether: () => ({ menu: undefined, sheet: null }),
}));
vi.mock("@/components/PageBack", () => ({ default: () => null }));
vi.mock("@/components/boxsets/MovieBoxSetRow", () => ({ default: () => null }));
vi.mock("@/components/collections/ItemCollectionsRow", () => ({ default: () => null }));
vi.mock("./components/MediaUserActionBar", () => ({ default: () => null }));

afterEach(cleanup);

// The page stays mounted from one movie to the next, so a translation left
// running on the first must not be announced as finished on the second.
it("announces a finished translation only on the movie it ran for", () => {
  const pending = makeItemDetail("movie", {
    overview: "Original",
    pending_translation_language: "de",
  });
  const translated = { overview: "Übersetzt", machine_translated_fields: ["overview"] };
  const client = new QueryClient();
  const page = (item: typeof pending) => (
    <QueryClientProvider client={client}>
      <MemoryRouter>
        <MovieContent item={item} />
      </MemoryRouter>
    </QueryClientProvider>
  );
  const { rerender } = render(page(pending));

  fireEvent.click(screen.getByRole("button", { name: "Translate" }));
  expect(screen.getByRole("status").textContent).toContain("Translating");
  rerender(page(makeItemDetail("movie", { content_id: "movie-2", ...translated })));
  expect(screen.getByText("Translated by AI")).toBeTruthy();
  expect(screen.getByRole("status").textContent).toBe("");

  rerender(page(pending));
  fireEvent.click(screen.getByRole("button", { name: "Translate" }));
  const status = screen.getByRole("status");
  rerender(page(makeItemDetail("movie", translated)));
  expect(screen.getByRole("status")).toBe(status);
  expect(status.textContent).toContain("Translated by AI");
});
